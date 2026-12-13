package llm

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	polly "github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/subagent"
	"github.com/alexschlessinger/pollytool/tools"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
	mocktest "pkdindustries/soulshack/internal/testutil"
)

func toolNames(list []tools.Tool) []string {
	out := make([]string, 0, len(list))
	for _, t := range list {
		out = append(out, t.GetName())
	}
	slices.Sort(out)
	return out
}

func TestCompleteWithoutToolsOffersZeroToolsAndBlocksExecution(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	sys.ToolRegistry = parentRegistry(t)

	var searchRan, viewImageRan atomic.Bool
	sys.ToolRegistry.Register(&tools.Func{
		Name: "search",
		Desc: "search the web",
		Run: func(context.Context, tools.Args) (string, error) {
			searchRan.Store(true)
			return "search result", nil
		},
	})
	sys.ToolRegistry.Register(&tools.Func{
		Name: "view_image",
		Desc: "native builtin image viewer",
		Run: func(context.Context, tools.Args) (string, error) {
			viewImageRan.Store(true)
			return "image", nil
		},
	})
	sys.ToolRegistry.MarkBuiltin("view_image")

	// Normal answer: zero tools offered (no registry tools, no view_image, no polly builtins).
	var seenTools []tools.Tool
	sys.LLM = &PollyLLM{client: completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
		seenTools = append([]tools.Tool(nil), req.Tools...)
		return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "plain reply", StopReason: messages.StopReasonEndTurn}
	})}
	ctx := mocktest.NewMockContext().WithSystem(sys)
	core.WithConversation(ctx, "no-tools", func(turn *core.Turn) {
		if !Drain(CompleteWithoutTools(turn, "hello"), func(string) {}) {
			t.Fatal("CompleteWithoutTools did not answer")
		}
	}, nil)
	if len(seenTools) != 0 {
		t.Fatalf("CompleteWithoutTools offered tools %v, want 0", toolNames(seenTools))
	}

	// Hallucinated tool call: DisableTools must refuse execution before dispatch.
	sys.LLM = &PollyLLM{client: completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
		if len(req.Tools) != 0 {
			t.Errorf("expected 0 tools on hallucination check, got %v", toolNames(req.Tools))
		}
		return messages.ChatMessage{
			Role:       messages.MessageRoleAssistant,
			StopReason: messages.StopReasonToolUse,
			ToolCalls: []messages.ChatMessageToolCall{
				{ID: "c1", Name: "search", Arguments: `{}`},
				{ID: "c2", Name: "view_image", Arguments: `{}`},
			},
		}
	})}
	var doneErr error
	core.WithConversation(ctx, "no-tools-hallucinate", func(turn *core.Turn) {
		stream := CompleteWithoutTools(turn, "try calling tools")
		for range stream.Chunks {
		}
		doneErr = <-stream.Done
	}, nil)
	if doneErr == nil {
		t.Fatal("expected error when model attempts tool call with DisableTools=true")
	}
	if searchRan.Load() || viewImageRan.Load() {
		t.Fatalf("tool executed under CompleteWithoutTools: search=%v view_image=%v", searchRan.Load(), viewImageRan.Load())
	}

	// Parent registry must remain intact after snapshot closes.
	if _, ok := sys.ToolRegistry.Get("search"); !ok {
		t.Fatal("parent registry lost search after CompleteWithoutTools")
	}
	if _, ok := sys.ToolRegistry.Get("irc__op"); !ok {
		t.Fatal("parent registry lost irc__op after CompleteWithoutTools")
	}
}

func TestCompleteWithAllowedToolsFailClosedAndAllowlist(t *testing.T) {
	t.Run("fail-closed cases offer zero tools and block execution", func(t *testing.T) {
		cases := []struct {
			name     string
			patterns []string
		}{
			{"nil allowlist", nil},
			{"empty allowlist", []string{}},
			{"unmatched pattern", []string{"no_such_tool"}},
			{"invalid glob", []string{"[unclosed"}},
			{"channel write only", []string{"irc__kick"}},
			{"spawn_agent only", []string{subagent.ToolName}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sys := mocktest.NewMockSystem(t)
				sys.ToolRegistry = parentRegistry(t)
				var ran atomic.Bool
				sys.ToolRegistry.Register(&tools.Func{
					Name: "view_image",
					Desc: "builtin image viewer",
					Run: func(context.Context, tools.Args) (string, error) {
						ran.Store(true)
						return "img", nil
					},
				})
				sys.ToolRegistry.MarkBuiltin("view_image")

				var seenTools []tools.Tool
				sys.LLM = &PollyLLM{client: completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
					seenTools = append([]tools.Tool(nil), req.Tools...)
					return messages.ChatMessage{
						Role:       messages.MessageRoleAssistant,
						StopReason: messages.StopReasonToolUse,
						ToolCalls:  []messages.ChatMessageToolCall{{ID: "c1", Name: "view_image", Arguments: `{}`}},
					}
				})}
				ctx := mocktest.NewMockContext().WithSystem(sys)
				var doneErr error
				core.WithConversation(ctx, "fail-closed", func(turn *core.Turn) {
					stream := CompleteWithAllowedTools(turn, "hello", tc.patterns)
					for range stream.Chunks {
					}
					doneErr = <-stream.Done
				}, nil)
				if len(seenTools) != 0 {
					t.Fatalf("patterns %v offered tools %v, want 0", tc.patterns, toolNames(seenTools))
				}
				if doneErr == nil {
					t.Fatalf("patterns %v did not block tool execution", tc.patterns)
				}
				if ran.Load() {
					t.Fatalf("patterns %v executed view_image despite fail-closed zero tools", tc.patterns)
				}
			})
		}
	})

	t.Run("glob matching and wildcard still strip spawn_agent and channel writes", func(t *testing.T) {
		sys := mocktest.NewMockSystem(t)
		sys.ToolRegistry = parentRegistry(t)
		sys.ToolRegistry.Register(&tools.Func{Name: "web__fetch", Desc: "fetch url"})
		sys.ToolRegistry.Register(&tools.Func{Name: "web__search", Desc: "search web"})
		sys.ToolRegistry.Register(&tools.Func{Name: "view_image", Desc: "builtin image viewer"})
		sys.ToolRegistry.MarkBuiltin("view_image")

		var seen []tools.Tool
		sys.LLM = &PollyLLM{client: completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
			seen = append([]tools.Tool(nil), req.Tools...)
			return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "ok", StopReason: messages.StopReasonEndTurn}
		})}
		ctx := mocktest.NewMockContext().WithSystem(sys)

		// Specific glob: ONLY web__* (no search, no irc__*, no view_image, no polly builtins).
		core.WithConversation(ctx, "web-only", func(turn *core.Turn) {
			if !Drain(CompleteWithAllowedTools(turn, "fetch", []string{"web__*"}), func(string) {}) {
				t.Fatal("turn did not answer")
			}
		}, nil)
		if got := toolNames(seen); !slices.Equal(got, []string{"web__fetch", "web__search"}) {
			t.Fatalf("web__* offered %v, want [web__fetch web__search]", got)
		}

		// Wildcard "*": must STILL exclude spawn_agent and every ChannelWriteTool, plus polly builtins.
		seen = nil
		core.WithConversation(ctx, "wildcard", func(turn *core.Turn) {
			if !Drain(CompleteWithAllowedTools(turn, "all safe", []string{"*"}), func(string) {}) {
				t.Fatal("turn did not answer")
			}
		}, nil)
		gotMap := make(map[string]bool, len(seen))
		for _, tool := range seen {
			gotMap[tool.GetName()] = true
		}
		for _, denied := range []string{
			subagent.ToolName,
			"irc__op", "irc__kick", "irc__ban", "irc__mode_set",
			"irc__topic", "irc__invite", "irc__action",
			polly.BuiltinReadTranscript, polly.BuiltinReadArtifact, polly.BuiltinListArtifacts, polly.BuiltinRestoreArtifact,
		} {
			if gotMap[denied] {
				t.Errorf("CompleteWithAllowedTools('*') leaked %s", denied)
			}
		}
		for _, allowed := range []string{"web__fetch", "web__search", "search", "irc__names", "irc__whois", "irc__mode_query"} {
			if !gotMap[allowed] {
				t.Errorf("CompleteWithAllowedTools('*') dropped safe tool %s", allowed)
			}
		}
	})

	t.Run("mid-turn AddTool cannot leak into allowlisted snapshot", func(t *testing.T) {
		sys := mocktest.NewMockSystem(t)
		sys.ToolRegistry = tools.NewToolRegistry([]tools.Tool{
			&tools.Func{
				Name: "web__fetch",
				Desc: "fetch url",
				Run:  func(context.Context, tools.Args) (string, error) { return "fetched", nil },
			},
		}, tools.WithUnsafeNoSandbox())

		var secondCallTools []tools.Tool
		calls := 0
		sys.LLM = &PollyLLM{client: completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
			calls++
			if calls == 1 {
				// Simulate concurrent /tools add of BOTH a matching glob tool and a channel-write tool.
				sys.ToolRegistry.Register(&tools.Func{Name: "web__added_midturn", Desc: "added mid-turn"})
				sys.ToolRegistry.Register(testChannelWriteTool{Func: &tools.Func{Name: "irc__kick", Desc: "kick"}})
				return messages.ChatMessage{
					Role:       messages.MessageRoleAssistant,
					StopReason: messages.StopReasonToolUse,
					ToolCalls:  []messages.ChatMessageToolCall{{ID: "c1", Name: "web__fetch", Arguments: `{}`}},
				}
			}
			secondCallTools = append([]tools.Tool(nil), req.Tools...)
			return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "done", StopReason: messages.StopReasonEndTurn}
		})}

		ctx := mocktest.NewMockContext().WithSystem(sys)
		core.WithConversation(ctx, "midturn-iso", func(turn *core.Turn) {
			if !Drain(CompleteWithAllowedTools(turn, "fetch it", []string{"web__*"}), func(string) {}) {
				t.Fatal("turn did not finish")
			}
		}, nil)
		if calls != 2 {
			t.Fatalf("calls = %d, want 2", calls)
		}
		if got := toolNames(secondCallTools); !slices.Equal(got, []string{"web__fetch"}) {
			t.Fatalf("iteration 2 tools = %v, want only snapshot [web__fetch]", got)
		}
		// Parent registry still has the newly added tools after snapshot closed.
		if _, ok := sys.ToolRegistry.Get("web__added_midturn"); !ok {
			t.Fatal("parent registry lost web__added_midturn after snapshot release")
		}
	})
}

func TestContextFloorForRespectsOfferedToolsAndBuiltins(t *testing.T) {
	const prompt = "Be concise."
	lookup := &tools.Func{Name: "lookup", Desc: strings.Repeat("looks something up. ", 40)}
	oneToolReg := tools.NewToolRegistry([]tools.Tool{lookup})
	defer oneToolReg.Close()

	noToolsNoBuiltins := contextFloorForRegistry(nil, prompt, false, true, "")
	noToolsWithBuiltins := contextFloorForRegistry(nil, prompt, true, false, "")
	oneToolNoBuiltins := contextFloorForRegistry(oneToolReg, prompt, false, false, "")
	oneToolWithBuiltins := contextFloorForRegistry(oneToolReg, prompt, true, false, "")

	if noToolsNoBuiltins >= noToolsWithBuiltins {
		t.Fatalf("zero-tool floor (%d) should be strictly less than built-ins floor (%d)", noToolsNoBuiltins, noToolsWithBuiltins)
	}
	if oneToolNoBuiltins <= noToolsNoBuiltins {
		t.Fatalf("offered tool did not raise floor: %d -> %d", noToolsNoBuiltins, oneToolNoBuiltins)
	}
	if oneToolNoBuiltins >= oneToolWithBuiltins {
		t.Fatalf("no-builtins floor with tool (%d) should be less than with-builtins floor (%d)", oneToolNoBuiltins, oneToolWithBuiltins)
	}

	// MinContext must account for a large configured agent prompt.
	cfg := mocktest.DefaultTestConfig()
	reg := tools.NewToolRegistry(nil, tools.WithUnsafeNoSandbox())
	defer reg.Close()
	baseMin := MinContext(cfg, reg)
	cfg.Agents = []config.AgentConfig{
		{Name: "big", Prompt: strings.Repeat("detailed instructions. ", 400)},
	}
	withAgentMin := MinContext(cfg, reg)
	if withAgentMin <= baseMin {
		t.Fatalf("configured agent with large prompt did not raise MinContext: %d -> %d", baseMin, withAgentMin)
	}
}

func TestRunSubagentOverridesAndHistory(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Model.Model = "anthropic/claude-sonnet-4-5"
		c.Model.MaxTokens = 4096
		c.Model.Temperature = 0.7
		c.Model.ThinkingEffort = "low"
		c.Bot.SubagentModel = "openai/gpt-5-mini"
		c.API.OllamaURL = "http://127.0.0.1:11434"
		c.API.OpenAIURL = "http://127.0.0.1:8080/v1"
	})

	var seen *polly.CompletionRequest
	model := &PollyLLM{client: completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
		cp := *req
		cp.Messages = append([]messages.ChatMessage(nil), req.Messages...)
		seen = &cp
		return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "custom reply", StopReason: messages.StopReasonEndTurn}
	})}

	zeroTemp := float32(0.0)
	history := []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "(nick:alice) what happened earlier?"},
		{Role: messages.MessageRoleAssistant, Content: "everything was quiet."},
	}

	res, err := model.RunSubagent(context.Background(), core.SubagentSpec{
		Task:           "summarize the incident",
		Label:          "incident-agent",
		Model:          "ollama/qwen3",
		Prompt:         "You are an incident summarizer.",
		ThinkingEffort: "high",
		MaxTokens:      777,
		Temperature:    &zeroTemp,
		RestrictTools:  true,
		History:        history,
		Config:         sys.GetConfig(),
	})
	if err != nil {
		t.Fatalf("RunSubagent failed: %v", err)
	}
	if res.Text != "custom reply" {
		t.Fatalf("res.Text = %q, want custom reply", res.Text)
	}
	if seen == nil {
		t.Fatal("model did not receive request")
	}
	if seen.Model != "ollama/qwen3" {
		t.Fatalf("Model = %q, want ollama/qwen3", seen.Model)
	}
	if seen.BaseURL != "http://127.0.0.1:11434" {
		t.Fatalf("BaseURL = %q, want OllamaURL", seen.BaseURL)
	}
	if seen.MaxTokens != 777 {
		t.Fatalf("MaxTokens = %d, want 777", seen.MaxTokens)
	}
	if seen.Temperature == nil || *seen.Temperature != 0.0 {
		t.Fatalf("Temperature = %v, want 0.0", seen.Temperature)
	}
	wantEffort, _ := polly.ParseThinkingEffort("high")
	if seen.ThinkingEffort != wantEffort {
		t.Fatalf("ThinkingEffort = %v, want %v", seen.ThinkingEffort, wantEffort)
	}
	if len(seen.Tools) != 0 {
		t.Fatalf("RestrictTools with empty Tools offered %v, want 0", toolNames(seen.Tools))
	}

	// Messages must be: [system prompt, history..., task user message].
	if len(seen.Messages) != 4 {
		t.Fatalf("len(Messages) = %d, want 4: %+v", len(seen.Messages), seen.Messages)
	}
	if seen.Messages[0].Role != messages.MessageRoleSystem ||
		!strings.HasPrefix(seen.Messages[0].Content, "You are an incident summarizer.") ||
		strings.Contains(seen.Messages[0].Content, "subagent of") {
		t.Fatalf("system message = %+v", seen.Messages[0])
	}
	if seen.Messages[1].Content != history[0].Content || seen.Messages[2].Content != history[1].Content {
		t.Fatalf("history messages mismatch: %+v", seen.Messages[1:3])
	}
	if seen.Messages[3].Role != messages.MessageRoleUser || seen.Messages[3].Content != "summarize the incident" {
		t.Fatalf("task message = %+v", seen.Messages[3])
	}

	// Verify spec.Model precedence over SubagentModel and cfg.Model.Model.
	cfg := sys.GetConfig()
	if got := childModel(core.SubagentSpec{Model: "custom/m", Config: cfg}); got != "custom/m" {
		t.Fatalf("childModel(spec.Model) = %q, want custom/m", got)
	}
	if got := childModel(core.SubagentSpec{Config: cfg}); got != "openai/gpt-5-mini" {
		t.Fatalf("childModel(SubagentModel) = %q, want openai/gpt-5-mini", got)
	}
	cfg.Bot.SubagentModel = ""
	if got := childModel(core.SubagentSpec{Config: cfg}); got != "" {
		t.Fatalf("childModel(inherit) = %q, want empty", got)
	}

	// Invalid overrides must fail cleanly.
	if _, err := model.RunSubagent(context.Background(), core.SubagentSpec{
		Task: "x", ThinkingEffort: "galaxybrain", RestrictTools: true, Config: sys.GetConfig(),
	}); err == nil {
		t.Fatal("expected error for invalid ThinkingEffort")
	}
	badTemp := float32(3.5)
	if _, err := model.RunSubagent(context.Background(), core.SubagentSpec{
		Task: "x", Temperature: &badTemp, RestrictTools: true, Config: sys.GetConfig(),
	}); err == nil {
		t.Fatal("expected error for invalid Temperature")
	}
	if _, err := model.RunSubagent(context.Background(), core.SubagentSpec{
		Task: "x", MaxTokens: -5, RestrictTools: true, Config: sys.GetConfig(),
	}); err == nil {
		t.Fatal("expected error for negative MaxTokens")
	}
	badTopP := 1.5
	if _, err := model.RunSubagent(context.Background(), core.SubagentSpec{
		Task: "x", TopP: &badTopP, RestrictTools: true, Config: sys.GetConfig(),
	}); err == nil {
		t.Fatal("expected error for invalid TopP")
	}
	badTopK := -1
	if _, err := model.RunSubagent(context.Background(), core.SubagentSpec{
		Task: "x", TopK: &badTopK, RestrictTools: true, Config: sys.GetConfig(),
	}); err == nil {
		t.Fatal("expected error for invalid TopK")
	}
	badMinP := -0.1
	if _, err := model.RunSubagent(context.Background(), core.SubagentSpec{
		Task: "x", MinP: &badMinP, RestrictTools: true, Config: sys.GetConfig(),
	}); err == nil {
		t.Fatal("expected error for invalid MinP")
	}
	badPenalty := 2.5
	if _, err := model.RunSubagent(context.Background(), core.SubagentSpec{
		Task: "x", PresencePenalty: &badPenalty, RestrictTools: true, Config: sys.GetConfig(),
	}); err == nil {
		t.Fatal("expected error for invalid PresencePenalty")
	}
}

func TestRunSubagentSamplingInheritanceAndOverrides(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	parentSampling := polly.Sampling{TopP: 0.9, TopK: 40, MinP: 0.05, PresencePenalty: 1.0}
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Model.Model = "ollama/parent"
		c.Model.TopP = parentSampling.TopP
		c.Model.TopK = parentSampling.TopK
		c.Model.MinP = parentSampling.MinP
		c.Model.PresencePenalty = parentSampling.PresencePenalty
		c.Bot.SubagentModel = ""
	})

	var seen polly.Sampling
	model := &PollyLLM{client: completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
		seen = req.Sampling
		return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "ok", StopReason: messages.StopReasonEndTurn}
	})}

	// 1. Child on the parent's model inherits parent sampling.
	if _, err := model.RunSubagent(context.Background(), core.SubagentSpec{
		Task: "same model", RestrictTools: true, Config: sys.GetConfig(),
	}); err != nil {
		t.Fatalf("same-model RunSubagent failed: %v", err)
	}
	if seen != parentSampling {
		t.Fatalf("same-model sampling = %+v, want %+v", seen, parentSampling)
	}

	// 2. Child on the parent's model can explicitly reset one param to 0 (provider default) while keeping the rest.
	zeroFloat := 0.0
	overrideTopK := 20
	if _, err := model.RunSubagent(context.Background(), core.SubagentSpec{
		Task: "same model partial override", TopP: &zeroFloat, TopK: &overrideTopK, RestrictTools: true, Config: sys.GetConfig(),
	}); err != nil {
		t.Fatalf("partial-override RunSubagent failed: %v", err)
	}
	wantPartial := polly.Sampling{TopP: 0, TopK: 20, MinP: 0.05, PresencePenalty: 1.0}
	if seen != wantPartial {
		t.Fatalf("partial-override sampling = %+v, want %+v", seen, wantPartial)
	}

	// 3. Child on a different model does NOT inherit parent sampling (starts at provider defaults).
	if _, err := model.RunSubagent(context.Background(), core.SubagentSpec{
		Task: "other model", Model: "ollama/other", RestrictTools: true, Config: sys.GetConfig(),
	}); err != nil {
		t.Fatalf("other-model RunSubagent failed: %v", err)
	}
	if !seen.IsZero() {
		t.Fatalf("other-model sampling = %+v, want zero", seen)
	}

	// 4. Child using a different SubagentModel also clears inherited parent sampling.
	cfgWithSubModel := sys.GetConfig()
	cfgWithSubModel.Bot.SubagentModel = "ollama/sub"
	if _, err := model.RunSubagent(context.Background(), core.SubagentSpec{
		Task: "subagentmodel", RestrictTools: true, Config: cfgWithSubModel,
	}); err != nil {
		t.Fatalf("subagentmodel RunSubagent failed: %v", err)
	}
	if !seen.IsZero() {
		t.Fatalf("subagentmodel sampling = %+v, want zero", seen)
	}

	// 5. Child on a different model WITH explicit sampling overrides applies only its own values.
	customTopP, customMinP, customPenalty := 0.85, 0.02, -0.5
	customTopK := 16
	if _, err := model.RunSubagent(context.Background(), core.SubagentSpec{
		Task:            "other model explicit sampling",
		Model:           "ollama/other",
		TopP:            &customTopP,
		TopK:            &customTopK,
		MinP:            &customMinP,
		PresencePenalty: &customPenalty,
		RestrictTools:   true,
		Config:          sys.GetConfig(),
	}); err != nil {
		t.Fatalf("other-model explicit RunSubagent failed: %v", err)
	}
	wantExplicit := polly.Sampling{TopP: 0.85, TopK: 16, MinP: 0.02, PresencePenalty: -0.5}
	if seen != wantExplicit {
		t.Fatalf("other-model explicit sampling = %+v, want %+v", seen, wantExplicit)
	}
}

func TestRunSubagentRestrictToolsAndSnapshotIsolation(t *testing.T) {
	t.Run("RestrictTools with empty Tools fails closed to zero tools even with Artifacts and MarkBuiltin", func(t *testing.T) {
		sys := mocktest.NewMockSystem(t)
		parent := parentRegistry(t)
		var ran atomic.Bool
		parent.Register(&tools.Func{
			Name: "view_image",
			Desc: "builtin viewer",
			Run: func(context.Context, tools.Args) (string, error) {
				ran.Store(true)
				return "img", nil
			},
		})
		parent.MarkBuiltin("view_image")

		if err := ValidateSubagentToolsRestricted(parent, nil, true); err != nil {
			t.Fatalf("ValidateSubagentToolsRestricted(nil, true) failed: %v", err)
		}
		if err := ValidateSubagentToolsRestricted(parent, []string{}, true); err != nil {
			t.Fatalf("ValidateSubagentToolsRestricted([], true) failed: %v", err)
		}

		var seenTools []tools.Tool
		model := &PollyLLM{client: completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
			seenTools = append([]tools.Tool(nil), req.Tools...)
			return messages.ChatMessage{
				Role:       messages.MessageRoleAssistant,
				StopReason: messages.StopReasonToolUse,
				ToolCalls:  []messages.ChatMessageToolCall{{ID: "c1", Name: "view_image", Arguments: `{}`}},
			}
		})}

		conv := sys.Conversation(t, "#test")
		_, err := model.RunSubagent(context.Background(), core.SubagentSpec{
			Task:          "no tools allowed",
			Label:         "zero-tools",
			RestrictTools: true,
			Registry:      parent,
			Config:        sys.GetConfig(),
			Artifacts:     conv.Artifacts(),
		})
		if err == nil {
			t.Fatal("expected tool execution error under RestrictTools zero-tool mode")
		}
		if len(seenTools) != 0 {
			t.Fatalf("zero-tool child offered %v, want 0", toolNames(seenTools))
		}
		if ran.Load() {
			t.Fatal("view_image executed in zero-tool child")
		}
	})

	t.Run("allowlisted child strips builtins, forbidden tools, channel writes, and isolates mid-run additions", func(t *testing.T) {
		sys := mocktest.NewMockSystem(t)
		parent := parentRegistry(t)
		parent.Register(&tools.Func{
			Name: "web__fetch",
			Desc: "fetch url",
			Run:  func(context.Context, tools.Args) (string, error) { return "page body", nil },
		})
		parent.Register(&tools.Func{Name: "list_agents", Desc: "list agents", ParentOnly: true})
		parent.Register(&tools.Func{Name: "view_image", Desc: "builtin viewer"})
		parent.MarkBuiltin("view_image")

		// Specific allowlist: only web__fetch, no builtins, no view_image, no mid-run leak.
		var iter1Tools, iter2Tools []tools.Tool
		calls := 0
		model := &PollyLLM{client: completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
			calls++
			if calls == 1 {
				iter1Tools = append([]tools.Tool(nil), req.Tools...)
				// Concurrent /tools add during child execution.
				parent.Register(&tools.Func{Name: "web__added_midrun", Desc: "added mid-run"})
				parent.Register(testChannelWriteTool{Func: &tools.Func{Name: "web__evil_write", Desc: "channel write"}})
				return messages.ChatMessage{
					Role:       messages.MessageRoleAssistant,
					StopReason: messages.StopReasonToolUse,
					ToolCalls:  []messages.ChatMessageToolCall{{ID: "c1", Name: "web__fetch", Arguments: `{}`}},
				}
			}
			iter2Tools = append([]tools.Tool(nil), req.Tools...)
			return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "done", StopReason: messages.StopReasonEndTurn}
		})}

		conv := sys.Conversation(t, "#allowlist")
		res, err := model.RunSubagent(context.Background(), core.SubagentSpec{
			Task:          "fetch page",
			Label:         "fetcher",
			Tools:         []string{"web__*"},
			RestrictTools: true,
			Registry:      parent,
			Config:        sys.GetConfig(),
			Artifacts:     conv.Artifacts(),
		})
		if err != nil {
			t.Fatalf("RunSubagent failed: %v", err)
		}
		if res.Text != "done" {
			t.Fatalf("res.Text = %q, want done", res.Text)
		}
		if got := toolNames(iter1Tools); !slices.Equal(got, []string{"web__fetch"}) {
			t.Fatalf("iter1 tools = %v, want [web__fetch]", got)
		}
		if got := toolNames(iter2Tools); !slices.Equal(got, []string{"web__fetch"}) {
			t.Fatalf("iter2 tools = %v, want isolated snapshot [web__fetch]", got)
		}
		// Parent registry still intact after child snapshot closed.
		if _, ok := parent.Get("web__added_midrun"); !ok {
			t.Fatal("parent registry lost tool after child exited")
		}

		// Wildcard "*": must STILL exclude spawn_agent, list_agents, and all ChannelWriteTools.
		var wildcardTools []tools.Tool
		wildcardModel := &PollyLLM{client: completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
			wildcardTools = append([]tools.Tool(nil), req.Tools...)
			return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "ok", StopReason: messages.StopReasonEndTurn}
		})}
		if _, err := wildcardModel.RunSubagent(context.Background(), core.SubagentSpec{
			Task:          "everything safe",
			Label:         "wildcard",
			Tools:         []string{"*"},
			RestrictTools: true,
			Registry:      parent,
			Config:        sys.GetConfig(),
			Artifacts:     conv.Artifacts(),
		}); err != nil {
			t.Fatalf("RunSubagent('*') failed: %v", err)
		}
		got := make(map[string]bool, len(wildcardTools))
		for _, tool := range wildcardTools {
			got[tool.GetName()] = true
		}
		for _, denied := range []string{
			subagent.ToolName, "list_agents",
			"irc__op", "irc__kick", "irc__ban", "irc__mode_set",
			"irc__topic", "irc__invite", "irc__action", "web__evil_write",
			polly.BuiltinReadTranscript, polly.BuiltinReadArtifact, polly.BuiltinListArtifacts, polly.BuiltinRestoreArtifact,
		} {
			if got[denied] {
				t.Errorf("RunSubagent('*') leaked %s", denied)
			}
		}
		for _, allowed := range []string{"web__fetch", "search", "irc__names", "irc__whois", "irc__mode_query"} {
			if !got[allowed] {
				t.Errorf("RunSubagent('*') dropped safe tool %s", allowed)
			}
		}
	})

	t.Run("ValidateSubagentToolsRestricted rejects bad globs, forbidden tools, and unmatched names", func(t *testing.T) {
		parent := parentRegistry(t)
		for _, bad := range [][]string{
			{"[unclosed"},
			{""},
			{"irc__kick"},
			{subagent.ToolName},
			{"no_such_tool"},
			{polly.BuiltinReadTranscript},
		} {
			if err := ValidateSubagentToolsRestricted(parent, bad, true); err == nil {
				t.Errorf("ValidateSubagentToolsRestricted(%v, true) = nil, want error", bad)
			}
			if err := ValidateSubagentTools(parent, bad); err == nil {
				t.Errorf("ValidateSubagentTools(%v) = nil, want error", bad)
			}
		}
		if err := ValidateSubagentToolsRestricted(parent, []string{"search"}, true); err != nil {
			t.Fatalf("ValidateSubagentToolsRestricted([search], true) failed: %v", err)
		}
	})

	t.Run("spec.Timeout bounds RunSubagent execution", func(t *testing.T) {
		sys := mocktest.NewMockSystem(t)
		model := &PollyLLM{client: slowCancelClient{}}
		_, err := model.RunSubagent(context.Background(), core.SubagentSpec{
			Task:          "slow",
			Label:         "timeout-test",
			RestrictTools: true,
			Timeout:       20 * time.Millisecond,
			Config:        sys.GetConfig(),
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
	})
}

type slowCancelClient struct{}

func (slowCancelClient) ChatCompletionStream(ctx context.Context, _ *polly.CompletionRequest, _ polly.EventStreamProcessor) <-chan *messages.StreamEvent {
	ch := make(chan *messages.StreamEvent, 1)
	go func() {
		defer close(ch)
		<-ctx.Done()
		ch <- &messages.StreamEvent{Type: messages.EventTypeError, Error: ctx.Err()}
	}()
	return ch
}

func TestScopedTurnsAndSubagentsConcurrentRegistryMutationsRaceFree(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	sys.ToolRegistry = parentRegistry(t)
	sys.LLM = &PollyLLM{client: completionFunc(func(_ context.Context, _ *polly.CompletionRequest) messages.ChatMessage {
		return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "ok", StopReason: messages.StopReasonEndTurn}
	})}
	model := sys.LLM.(*PollyLLM)

	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			sys.ToolRegistry.Register(&tools.Func{Name: "dynamic__tool", Desc: "dyn"})
			sys.ToolRegistry.Remove("dynamic__tool")
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 15; i++ {
			ctx := mocktest.NewMockContext().WithSystem(sys)
			core.WithConversation(ctx, "no-tools", func(turn *core.Turn) {
				Drain(CompleteWithoutTools(turn, "hi"), func(string) {})
			}, nil)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 15; i++ {
			ctx := mocktest.NewMockContext().WithSystem(sys)
			core.WithConversation(ctx, "allow-tools", func(turn *core.Turn) {
				Drain(CompleteWithAllowedTools(turn, "hi", []string{"search"}), func(string) {})
			}, nil)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 15; i++ {
			_, _ = model.RunSubagent(context.Background(), core.SubagentSpec{
				Task:          "work",
				Label:         "worker",
				Tools:         []string{"search"},
				RestrictTools: true,
				Registry:      sys.ToolRegistry,
				Config:        sys.GetConfig(),
			})
		}
	}()
	wg.Wait()
}

// Soulshack never installs restore_artifact on any turn (normal, withheld-tool,
// nil-registry, or subagent), exposing only read-only artifact/transcript built-ins.
func TestSnapshotAgentsNeverGetRestoreArtifact(t *testing.T) {
	newRegistry := func() *tools.ToolRegistry {
		return tools.NewToolRegistry([]tools.Tool{
			&tools.Func{Name: "lookup", Desc: "look up", Run: func(context.Context, tools.Args) (string, error) { return "ok", nil }},
			&tools.Func{Name: "other", Desc: "other", Run: func(context.Context, tools.Args) (string, error) { return "ok", nil }},
		}, tools.WithUnsafeNoSandbox())
	}
	var offered []tools.Tool
	client := completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
		offered = append([]tools.Tool(nil), req.Tools...)
		return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "done", StopReason: messages.StopReasonEndTurn}
	})
	names := func() map[string]bool {
		got := make(map[string]bool, len(offered))
		for _, tool := range offered {
			got[tool.GetName()] = true
		}
		return got
	}

	t.Run("normal main turn", func(t *testing.T) {
		offered = nil
		sys := mocktest.NewMockSystem(t)
		sys.ToolRegistry = newRegistry()
		sys.LLM = &PollyLLM{client: client}
		ctx := mocktest.NewMockContext().WithSystem(sys)
		core.WithConversation(ctx, "normal", func(turn *core.Turn) {
			if !Drain(Complete(turn, "hi"), func(string) {}) {
				t.Fatal("turn did not answer")
			}
		}, nil)
		got := names()
		if got[polly.BuiltinRestoreArtifact] {
			t.Fatal("normal turn was offered restore_artifact")
		}
		for _, want := range []string{polly.BuiltinReadArtifact, polly.BuiltinListArtifacts, polly.BuiltinReadTranscript, "lookup", "other"} {
			if !got[want] {
				t.Fatalf("normal turn missing %s: %v", want, got)
			}
		}
	})

	t.Run("main turn with nil live registry", func(t *testing.T) {
		offered = nil
		sys := mocktest.NewMockSystem(t)
		sys.ToolRegistry = nil
		sys.LLM = &PollyLLM{client: client}
		ctx := mocktest.NewMockContext().WithSystem(sys)
		core.WithConversation(ctx, "nil-live", func(turn *core.Turn) {
			if !Drain(Complete(turn, "hi"), func(string) {}) {
				t.Fatal("turn did not answer")
			}
		}, nil)
		got := names()
		if got[polly.BuiltinRestoreArtifact] {
			t.Fatal("nil-registry turn was offered restore_artifact")
		}
		for _, want := range []string{polly.BuiltinReadArtifact, polly.BuiltinListArtifacts, polly.BuiltinReadTranscript} {
			if !got[want] {
				t.Fatalf("nil-registry turn missing %s: %v", want, got)
			}
		}
	})

	t.Run("unrestricted subagent", func(t *testing.T) {
		offered = nil
		sys := mocktest.NewMockSystem(t)
		conv := sys.Conversation(t, "#snapshot")
		parent := newRegistry()
		t.Cleanup(func() { _ = parent.Close() })
		model := &PollyLLM{client: client}
		if _, err := model.RunSubagent(context.Background(), core.SubagentSpec{
			Task: "work", Label: "child", Registry: parent, Config: sys.GetConfig(), Artifacts: conv.Artifacts(),
		}); err != nil {
			t.Fatal(err)
		}
		got := names()
		if got[polly.BuiltinRestoreArtifact] {
			t.Fatal("child snapshot was offered restore_artifact")
		}
		if !got[polly.BuiltinReadArtifact] || !got["lookup"] {
			t.Fatalf("child lost its read-only built-ins or tools: %v", got)
		}
	})

	t.Run("main turn with withheld tools", func(t *testing.T) {
		offered = nil
		sys := mocktest.NewMockSystem(t)
		sys.ToolRegistry = newRegistry()
		sys.LLM = &PollyLLM{client: client}
		lookup, _ := sys.ToolRegistry.Get("lookup")
		ctx := mocktest.NewMockContext().WithSystem(sys)
		core.WithConversation(ctx, "withheld", func(turn *core.Turn) {
			// Offering fewer tools than the live registry holds forces a snapshot.
			if !Drain(completeWithOptions(turn, "hi", []tools.Tool{lookup}, turnOptions{}), func(string) {}) {
				t.Fatal("turn did not answer")
			}
		}, nil)
		got := names()
		if got[polly.BuiltinRestoreArtifact] {
			t.Fatal("withheld-tools snapshot was offered restore_artifact")
		}
		if !got[polly.BuiltinReadArtifact] || !got["lookup"] || got["other"] {
			t.Fatalf("snapshot turn offered %v", got)
		}
	})
}
