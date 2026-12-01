package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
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

// MinContextFor computes MinContext using agentRegistry (when non-nil) to look up each
// YAML agent's visible tool registry.
func MinContextFor(cfg *config.Configuration, registry *tools.ToolRegistry, agentRegistry func(string) *tools.ToolRegistry) int {
	var offered []tools.Tool
	if registry != nil {
		offered = registry.All()
	}
	floor := contextFloorFor(cfg.Bot.Prompt, offered, true)
	if cfg.Bot.Subagents {
		floor = max(floor, contextFloorFor(fmt.Sprintf(childPrompt, cfg.Server.Nick), offered, true))
	}
	for _, agent := range cfg.Agents {
		prompt := strings.TrimSpace(agent.Prompt)
		if prompt == "" {
			prompt = fmt.Sprintf(childPrompt, cfg.Server.Nick)
		}
		reg := registry
		if agentRegistry != nil {
			if r := agentRegistry(agent.Name); r != nil {
				reg = r
			}
		}
		agentTools := filterAllowedTools(reg, agent.Tools)
		floor = max(floor, contextFloorFor(prompt, agentTools, false))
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
	reg := tools.NewToolRegistry(offered)
	defer reg.Close()

	agentCfg := llm.AgentConfig{}
	if includeBuiltins {
		agentCfg.ArtifactStore = noopArtifactStore{}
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
	if prompt = strings.TrimSpace(prompt); prompt != "" {
		msgs = append(msgs, messages.ChatMessage{Role: messages.MessageRoleSystem, Content: prompt})
	}
	msgs = append(msgs, probe)

	var floor int
	_, _ = agent.Run(context.Background(), &llm.CompletionRequest{Messages: msgs}, &llm.AgentCallbacks{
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
	if store == nil || llm.EstimateMessageTokens(msg) <= share {
		return msg, nil
	}
	ref, err := store.Put(ctx, artifacts.Blob{Kind: artifacts.KindText, MIMEType: "text/plain", Name: "message", Data: []byte(msg.Content)})
	if err != nil {
		return msg, fmt.Errorf("store long message: %w", err)
	}
	receipt := fmt.Sprintf("[message stored as artifact %s; %d bytes; %d lines. Use read_artifact to read it in full.]", ref.ID, ref.Bytes, ref.Lines)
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
