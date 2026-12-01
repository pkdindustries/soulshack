package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"

	"pkdindustries/soulshack/internal/config"
)

// messageFloorTokens is what an incoming message may always take whole: a couple of IRC lines.
const messageFloorTokens = 256

// pageFloorTokens is polly's smallest tool page: two previews.
const pageFloorTokens = 1_000

// inlineCeilingTokens matches polly's threshold for storing tool output as an artifact.
const inlineCeilingTokens = 10_000

// errFloorProbe vetoes the provider call in contextFloor after polly computes ProjectionStats.
var errFloorProbe = errors.New("context floor probe")

// noopArtifactStore is a safe no-op artifacts.Store used solely to trigger polly's
// built-in artifact reader schemas during contextFloor probing without a nil-embed hazard.
type noopArtifactStore struct{}

func (noopArtifactStore) Put(context.Context, artifacts.Blob) (artifacts.Ref, error) {
	return artifacts.Ref{}, errors.New("artifact store disabled")
}

func (noopArtifactStore) Open(context.Context, string) (io.ReadCloser, error) {
	return nil, errors.New("artifact store disabled")
}

func (noopArtifactStore) RemoveAll(context.Context) error { return nil }

// MinContext is the smallest maxcontext that fits polly's floor, one message and one tool page.
func MinContext(cfg *config.Configuration, registry *tools.ToolRegistry) int {
	return MinContextFor(cfg, registry, nil)
}

// AgentRegistryForTrial adapts an agent-registry lookup so trial tool loads evaluate
// YAML agents against candidate (the trial registry) instead of live, while preserving
// each agent's private tools overlaid on top of candidate.
func AgentRegistryForTrial(live, candidate *tools.ToolRegistry, lookup func(string) *tools.ToolRegistry) func(string) *tools.ToolRegistry {
	if candidate == live || live == nil || lookup == nil {
		return lookup
	}
	return func(name string) *tools.ToolRegistry {
		r := lookup(name)
		if r == nil || r == live {
			return candidate
		}
		merged := tools.NewToolRegistry(nil)
		if candidate != nil {
			for _, tool := range candidate.All() {
				if tool != nil {
					merged.Register(tool)
				}
			}
		}
		for _, tool := range r.All() {
			if tool == nil {
				continue
			}
			liveTool, ok := live.Get(tool.GetName())
			if !ok || !sameToolValue(tool, liveTool) {
				merged.Register(tool)
			}
		}
		return merged
	}
}

func sameToolValue(a, b tools.Tool) bool {
	if a == nil || b == nil {
		return a == b
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb {
		return false
	}
	if ta.Comparable() {
		return a == b
	}
	return false
}

// MinContextFor computes MinContext using agentRegistry (when non-nil) to look up each
// YAML agent's visible tool registry.
func MinContextFor(cfg *config.Configuration, registry *tools.ToolRegistry, agentRegistry func(string) *tools.ToolRegistry) int {
	var offered []tools.Tool
	if registry != nil {
		offered = registry.All()
	}
	// A main turn runs on the live registry, so its request carries that registry's
	// sandbox context; children and agents run on standalone snapshots, which have none.
	mainModel, childModel := "", ""
	if cfg.Model != nil {
		mainModel = cfg.Model.Model
		childModel = mainModel
	}
	mainPrompt := ""
	subagentsEnabled := false
	if cfg.Bot != nil {
		mainPrompt = cfg.Bot.Prompt
		subagentsEnabled = cfg.Bot.Subagents
		if cfg.Bot.SubagentModel != "" {
			childModel = cfg.Bot.SubagentModel
		}
	}
	nick := ""
	if cfg.Server != nil {
		nick = cfg.Server.Nick
	}
	floor := contextFloorWith(mainPrompt, offered, true, mainModel, sandboxContextOf(registry))
	if subagentsEnabled {
		floor = max(floor, contextFloorWith(fmt.Sprintf(childPrompt, nick), offered, true, childModel, ""))
	}
	for _, agent := range cfg.Agents {
		prompt := strings.TrimSpace(agent.Prompt)
		if prompt == "" {
			prompt = fmt.Sprintf(childPrompt, nick)
		}
		reg := registry
		if agentRegistry != nil {
			if r := agentRegistry(agent.Name); r != nil {
				reg = r
			}
		}
		agentTools := filterAllowedTools(reg, agent.Tools)
		agentModel := childModel
		if model := strings.TrimSpace(agent.Model); model != "" {
			agentModel = model
		}
		floor = max(floor, contextFloorWith(prompt, agentTools, false, agentModel, ""))
	}
	return floor + messageFloorTokens + pageFloorTokens
}

// CheckContextBudget refuses a maxcontext below MinContext. Zero means unlimited.
func CheckContextBudget(cfg *config.Configuration, registry *tools.ToolRegistry) error {
	return CheckContextBudgetFor(cfg, registry, nil)
}

// CheckContextBudgetFor refuses a maxcontext below MinContextFor. Zero means unlimited.
func CheckContextBudgetFor(cfg *config.Configuration, registry *tools.ToolRegistry, agentRegistry func(string) *tools.ToolRegistry) error {
	budget := cfg.Session.MaxContext
	if budget <= 0 {
		return nil
	}
	if least := MinContextFor(cfg, registry, agentRegistry); budget < least {
		return fmt.Errorf("maxcontext %d is below %d, the least a turn always fits in with this prompt and these tools", budget, least)
	}
	return nil
}

// contextFloor asks polly's own Agent projection for the exact token overhead of
// prompt plus offered and built-in tool schemas, vetoing before any provider call.
func contextFloor(prompt string, offered []tools.Tool) int {
	return contextFloorFor(prompt, offered, true)
}

// contextFloorFor computes the token overhead of prompt plus only the actually offered
// tools and (when includeBuiltins is true) polly's private built-in tool schemas.
func contextFloorFor(prompt string, offered []tools.Tool, includeBuiltins bool) int {
	return contextFloorWith(prompt, offered, includeBuiltins, "", "")
}

// sandboxContextOf is the sandbox description polly adds to every request an agent over
// registry sends, or "" when it adds none.
func sandboxContextOf(registry *tools.ToolRegistry) string {
	if registry == nil {
		return ""
	}
	text, err := registry.SandboxContext()
	if err != nil {
		return ""
	}
	return text
}

// contextFloorWith is contextFloorFor for a request that also carries what polly adds to
// a real turn: the model context block for model (when set) and sandboxContext, the
// source registry's sandbox description (when non-empty). Leaving them out undercounts
// the floor by a few hundred tokens.
func contextFloorWith(prompt string, offered []tools.Tool, includeBuiltins bool, model, sandboxContext string) int {
	reg := tools.NewToolRegistry(offered)
	defer reg.Close()

	agentCfg := llm.AgentConfig{}
	if includeBuiltins {
		agentCfg.ArtifactStore = noopArtifactStore{}
		agentCfg.Builtins = readOnlyBuiltins()
	} else {
		agentCfg.Builtins = []string{}
		if len(offered) == 0 {
			agentCfg.DisableTools = true
		}
	}

	agent := llm.NewAgent(nil, reg, agentCfg)
	defer agent.Close()

	probe := messages.ChatMessage{Role: messages.MessageRoleUser, Content: "x"}
	msgs := make([]messages.ChatMessage, 0, 2)
	// The probe registry is standalone and adds no sandbox block of its own, so the
	// source registry's text stands in for it on the system message.
	system := strings.TrimSpace(prompt)
	if sandboxContext = strings.TrimSpace(sandboxContext); sandboxContext != "" {
		if system != "" {
			system += "\n\n"
		}
		system += sandboxContext
	}
	if system != "" {
		msgs = append(msgs, messages.ChatMessage{Role: messages.MessageRoleSystem, Content: system})
	}
	msgs = append(msgs, probe)

	var floor int
	_, _ = agent.Run(context.Background(), &llm.CompletionRequest{Model: model, Messages: msgs}, &llm.AgentCallbacks{
		BeforeFirstRequest: func(stats llm.ProjectionStats) error {
			floor = max(0, stats.RequestEstimatedTokens-llm.EstimateMessageTokens(probe))
			return errFloorProbe
		},
	})
	return floor
}

// messageShare: half the room above floor, leaving a page, clamped to [messageFloorTokens, inlineCeilingTokens].
func messageShare(budget, floor int) int {
	if budget <= 0 {
		return inlineCeilingTokens
	}
	room := budget - floor
	return min(inlineCeilingTokens, max(messageFloorTokens, min(room/2, room-pageFloorTokens)))
}

// boundMessage replaces a message over share with head, tail and an artifact receipt.
func boundMessage(ctx context.Context, store artifacts.Store, msg messages.ChatMessage, share int) (messages.ChatMessage, error) {
	return boundMessageFor(ctx, store, msg, share, true)
}

// boundMessageFor is boundMessage for a turn that may not offer read_artifact: the
// receipt only points at the tool when readable is true. The artifact is stored either
// way, so a later turn with the tool can still read the message in full.
func boundMessageFor(ctx context.Context, store artifacts.Store, msg messages.ChatMessage, share int, readable bool) (messages.ChatMessage, error) {
	if store == nil || llm.EstimateMessageTokens(msg) <= share {
		return msg, nil
	}
	ref, err := store.Put(ctx, artifacts.Blob{Kind: artifacts.KindText, MIMEType: "text/plain", Name: "message", Data: []byte(msg.Content)})
	if err != nil {
		return msg, fmt.Errorf("store long message: %w", err)
	}
	receipt := fmt.Sprintf("[message stored as artifact %s; %d bytes; %d lines. Use read_artifact to read it in full.]", ref.ID, ref.Bytes, ref.Lines)
	if !readable {
		receipt = fmt.Sprintf("[message stored as artifact %s; %d bytes; %d lines. Only the start and end are shown here.]", ref.ID, ref.Bytes, ref.Lines)
	}
	const gap = "\n[...]\n"
	// Polly's 4 bytes/token, less envelope slack.
	room := max(0, share*4-len(receipt)-len(gap)-64)
	head := prefix(msg.Content, room*2/3)
	tail := suffix(msg.Content, room-len(head))

	bounded := msg
	bounded.Content = head + gap + tail + "\n" + receipt
	bounded.Parts = append(append([]messages.ContentPart(nil), msg.Parts...), messages.ContentPart{Type: "artifact", Artifact: &ref})
	return bounded, nil
}

// truncatePreview returns s unchanged if len(s) <= maxBytes, otherwise a
// UTF-8-valid prefix of at most maxBytes bytes followed by "...".
func truncatePreview(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return "..."
	}
	return prefix(s, maxBytes) + "..."
}

// prefix is at most the first n bytes of s, cut at a rune boundary.
func prefix(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if n >= len(s) {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// suffix is at most the last n bytes of s, cut at a rune boundary.
func suffix(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if n >= len(s) {
		return s
	}
	i := len(s) - n
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return s[i:]
}
