package llm

import (
	"context"
	"fmt"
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

// MinContext is the smallest maxcontext that fits polly's floor, one message and one tool page.
func MinContext(cfg *config.Configuration, registry *tools.ToolRegistry) int {
	return MinContextFor(cfg, registry, nil)
}

// AgentRegistryForTrial adapts an agent-registry lookup so staged/trial tool loads
// evaluate YAML agents against candidate (the preview registry) instead of live,
// while preserving each agent's private tools overlaid on top of candidate.
func AgentRegistryForTrial(live, candidate *tools.ToolRegistry, lookup func(string) *tools.ToolRegistry) func(string) *tools.ToolRegistry {
	if candidate == live || live == nil || lookup == nil {
		return lookup
	}
	return func(name string) *tools.ToolRegistry {
		r := lookup(name)
		if r == nil || r == live {
			return candidate
		}
		private := r.OwnTools()
		if len(private) == 0 {
			return candidate
		}
		merged := candidate.Derive()
		for _, tool := range private {
			merged.Register(tool)
		}
		return merged
	}
}

// MinContextFor computes MinContext using agentRegistry (when non-nil) to look up each
// YAML agent's visible tool registry.
func MinContextFor(cfg *config.Configuration, registry *tools.ToolRegistry, agentRegistry func(string) *tools.ToolRegistry) int {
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
	floor := contextFloorForRegistry(registry, mainPrompt, true, false, mainModel)
	if subagentsEnabled {
		floor = max(floor, contextFloorForRegistry(registry, fmt.Sprintf(childPrompt, nick), true, false, childModel))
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
		view, release := derivedExactView(reg, agentTools)
		floor = max(floor, contextFloorForRegistry(view, prompt, false, len(agentTools) == 0, agentModel))
		release()
	}
	return floor + messageFloorTokens + llm.MinToolPageTokens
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

// derivedExactView returns a derived registry exposing only the exact tools in
// list (inheriting reg's sandbox policy/context when reg is non-nil).
func derivedExactView(reg *tools.ToolRegistry, list []tools.Tool) (*tools.ToolRegistry, func()) {
	if reg == nil {
		if len(list) == 0 {
			return nil, func() {}
		}
		tmp := tools.NewToolRegistry(list)
		return tmp, func() { _ = tmp.Close() }
	}
	names := make([]string, 0, len(list))
	var extra []tools.Tool
	for _, t := range list {
		if t == nil {
			continue
		}
		name := t.GetName()
		names = append(names, name)
		if _, ok := reg.Get(name); !ok {
			extra = append(extra, t)
		}
	}
	opts := []tools.DeriveOption{tools.ExcludeBuiltins()}
	if len(names) == 0 {
		opts = append(opts, tools.AllowNone())
	} else {
		opts = append(opts, tools.AllowExact(names...))
	}
	derived := reg.Derive(opts...)
	for _, t := range extra {
		derived.Register(t)
	}
	return derived, func() { _ = derived.Close() }
}

// contextFloorForRegistry asks polly's EstimateContextFloor for the exact fixed token
// overhead of prompt, model context, sandbox context, offered tools, and read-only built-ins.
func contextFloorForRegistry(registry *tools.ToolRegistry, prompt string, includeBuiltins, disableTools bool, model string) int {
	builtins := []string{}
	if includeBuiltins && !disableTools {
		builtins = llm.ReadOnlyBuiltinNames()
	}
	floor, err := llm.EstimateContextFloor(llm.ContextFloorOptions{
		Registry:      registry,
		Builtins:      builtins,
		WithArtifacts: includeBuiltins && !disableTools,
		DisableTools:  disableTools,
		Model:         model,
		SystemPrompt:  prompt,
	})
	if err != nil {
		return 0
	}
	return floor
}

// messageShare: half the room above floor, leaving a page, clamped to [messageFloorTokens, DefaultInlineToolResultTokens].
func messageShare(budget, floor int) int {
	if budget <= 0 {
		return llm.DefaultInlineToolResultTokens
	}
	room := budget - floor
	return min(llm.DefaultInlineToolResultTokens, max(messageFloorTokens, min(room/2, room-llm.MinToolPageTokens)))
}

// boundMessage replaces a message over share with head, tail and an artifact receipt.
func boundMessage(ctx context.Context, store artifacts.Store, msg messages.ChatMessage, share int) (messages.ChatMessage, error) {
	return llm.BoundMessage(ctx, store, msg, share, true)
}

func truncatePreview(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + "..."
}
