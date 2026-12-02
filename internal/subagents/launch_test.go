package subagents

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/subagent"
	"github.com/alexschlessinger/pollytool/tools"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/irc"
	mocktest "pkdindustries/soulshack/internal/testutil"
)

func boolPtr(v bool) *bool          { return &v }
func float32Ptr(v float32) *float32 { return &v }

func getSpawnTool(t *testing.T, reg *tools.ToolRegistry) tools.Tool {
	t.Helper()
	tool, ok := reg.Get(subagent.ToolName)
	if !ok {
		t.Fatalf("%s tool not registered", subagent.ToolName)
	}
	return tool
}

func TestLaunchDirectAndSilentMemoryModes(t *testing.T) {
	t.Run("direct + scratch replies directly without relay LLM or channel memory write", func(t *testing.T) {
		_, ctx, model, tracker := newFixture(t)
		seed(t, ctx)
		model.Subagent = func(_ context.Context, spec core.SubagentSpec) (core.SubagentResult, error) {
			if len(spec.History) != 0 {
				t.Errorf("scratch memory unexpectedly received history: %+v", spec.History)
			}
			return core.SubagentResult{Text: "direct answer from child"}, nil
		}

		res, err := Launch(ctx, tracker, LaunchRequest{
			Task:          "summarize url",
			Label:         "url-watcher",
			RestrictTools: true,
			Memory:        "scratch",
			Reply:         "direct",
			Announce:      false,
		})
		if err != nil {
			t.Fatalf("Launch failed: %v", err)
		}
		settled(t, res)

		if actions := ctx.AllActions(); len(actions) != 0 {
			t.Fatalf("Announce=false emitted actions: %q", actions)
		}
		if replies := ctx.AllReplies(); len(replies) != 1 || replies[0] != "direct answer from child" {
			t.Fatalf("direct replies = %q, want [direct answer from child]", replies)
		}
		if model.GetLastRequest() != nil {
			t.Fatal("direct reply unexpectedly invoked relay LLM")
		}
		// Channel conversation must still have only the original seed message.
		snap, err := core.InspectConversation(ctx)
		if err != nil {
			t.Fatalf("InspectConversation: %v", err)
		}
		if len(snap.Messages) != 1 {
			t.Fatalf("scratch direct modified channel conversation: %+v", snap.Messages)
		}
	})

	t.Run("direct + channel snapshots history lock-free and records task + reply", func(t *testing.T) {
		sys, ctx, model, tracker := newFixture(t)
		seed(t, ctx)

		childStarted := make(chan struct{})
		releaseChild := make(chan struct{})
		var gotHistory []messages.ChatMessage
		model.Subagent = func(_ context.Context, spec core.SubagentSpec) (core.SubagentResult, error) {
			gotHistory = append([]messages.ChatMessage(nil), spec.History...)
			close(childStarted)
			<-releaseChild
			return core.SubagentResult{Text: "the article explains birds"}, nil
		}

		res, err := Launch(ctx, tracker, LaunchRequest{
			Task:          "(nick:alice) https://example.com/birds",
			Label:         "url-watcher",
			RestrictTools: true,
			Memory:        "channel",
			Reply:         "direct",
			Announce:      false,
		})
		if err != nil {
			t.Fatalf("Launch failed: %v", err)
		}
		<-childStarted

		// Conversation lock must NOT be held while child executes.
		lockAcquired := false
		if err := core.WithConversation(ctx, "concurrent-check", func(*core.Turn) {
			lockAcquired = true
		}, nil); err != nil {
			t.Fatalf("channel lock was held during child execution: %v", err)
		}
		if !lockAcquired {
			t.Fatal("failed to acquire channel lock during child execution")
		}

		close(releaseChild)
		settled(t, res)

		if len(gotHistory) != 1 || !strings.Contains(gotHistory[0].Content, "go find out about the thing") {
			t.Fatalf("child did not receive channel history snapshot: %+v", gotHistory)
		}
		if replies := ctx.AllReplies(); len(replies) != 1 || replies[0] != "the article explains birds" {
			t.Fatalf("direct replies = %q, want [the article explains birds]", replies)
		}
		if model.GetLastRequest() != nil {
			t.Fatal("direct reply unexpectedly invoked relay LLM")
		}

		// Channel conversation must now include seed + task + child reply.
		snap, err := core.InspectConversation(ctx)
		if err != nil {
			t.Fatalf("InspectConversation: %v", err)
		}
		if len(snap.Messages) != 3 {
			t.Fatalf("len(channel messages) = %d, want 3: %+v", len(snap.Messages), snap.Messages)
		}
		if snap.Messages[1].Role != messages.MessageRoleUser || snap.Messages[1].Content != "(nick:alice) https://example.com/birds" {
			t.Fatalf("recorded user task = %+v", snap.Messages[1])
		}
		if snap.Messages[2].Role != messages.MessageRoleAssistant || snap.Messages[2].Content != "the article explains birds" {
			t.Fatalf("recorded assistant reply = %+v", snap.Messages[2])
		}
		_ = sys
	})

	t.Run("direct reply bounds bytes and chunks like verbatim", func(t *testing.T) {
		_, base, model, tracker := newFixture(t)
		const limit = 32
		ctx := &chunkingContext{ChatContextInterface: base, limit: limit}
		model.Subagent = func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
			return core.SubagentResult{Text: strings.Repeat("word ", 400)}, nil
		}

		res, err := Launch(ctx, tracker, LaunchRequest{
			Task:          "flood test",
			Label:         "direct-flood",
			RestrictTools: true,
			Reply:         "direct",
		})
		if err != nil {
			t.Fatalf("Launch: %v", err)
		}
		settled(t, res)

		replies := base.AllReplies()
		if len(replies) == 0 || len(replies) > maxVerbatimChunks {
			t.Fatalf("direct chunk count = %d, want 1..%d", len(replies), maxVerbatimChunks)
		}
		for i, chunk := range replies {
			if len(chunk) > limit {
				t.Errorf("chunk %d exceeds limit %d: %q", i, limit, chunk)
			}
			if !utf8.ValidString(chunk) {
				t.Errorf("chunk %d is invalid UTF-8: %q", i, chunk)
			}
		}
	})

	t.Run("silent + scratch emits nothing and writes nothing", func(t *testing.T) {
		_, ctx, model, tracker := newFixture(t)
		seed(t, ctx)
		model.Subagent = func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
			return core.SubagentResult{Text: "quiet note"}, nil
		}

		res, err := Launch(ctx, tracker, LaunchRequest{
			Task:          "observe quietly",
			Label:         "silent-scratch",
			RestrictTools: true,
			Memory:        "scratch",
			Reply:         "silent",
		})
		if err != nil {
			t.Fatalf("Launch: %v", err)
		}
		settled(t, res)

		if len(ctx.AllReplies()) != 0 || len(ctx.AllActions()) != 0 {
			t.Fatalf("silent agent emitted IRC output: replies=%q actions=%q", ctx.AllReplies(), ctx.AllActions())
		}
		snap, err := core.InspectConversation(ctx)
		if err != nil {
			t.Fatalf("InspectConversation: %v", err)
		}
		if len(snap.Messages) != 1 {
			t.Fatalf("silent+scratch modified channel memory: %+v", snap.Messages)
		}
	})

	t.Run("silent + channel emits nothing and records task + reply", func(t *testing.T) {
		_, ctx, model, tracker := newFixture(t)
		seed(t, ctx)
		var sawHistory int
		model.Subagent = func(_ context.Context, spec core.SubagentSpec) (core.SubagentResult, error) {
			sawHistory = len(spec.History)
			return core.SubagentResult{Text: "background observation"}, nil
		}

		res, err := Launch(ctx, tracker, LaunchRequest{
			Task:          "watch channel",
			Label:         "silent-channel",
			RestrictTools: true,
			Memory:        "channel",
			Reply:         "silent",
		})
		if err != nil {
			t.Fatalf("Launch: %v", err)
		}
		settled(t, res)

		if sawHistory != 1 {
			t.Fatalf("silent+channel sawHistory = %d, want 1", sawHistory)
		}
		if len(ctx.AllReplies()) != 0 || len(ctx.AllActions()) != 0 {
			t.Fatalf("silent agent emitted IRC output: replies=%q actions=%q", ctx.AllReplies(), ctx.AllActions())
		}
		snap, err := core.InspectConversation(ctx)
		if err != nil {
			t.Fatalf("InspectConversation: %v", err)
		}
		if len(snap.Messages) != 3 || snap.Messages[2].Content != "background observation" {
			t.Fatalf("silent+channel did not record memory: %+v", snap.Messages)
		}
	})

	t.Run("silent agent stays silent on error and timeout", func(t *testing.T) {
		_, ctx, model, tracker := newFixture(t)
		model.Subagent = func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
			return core.SubagentResult{}, errors.New("boom")
		}
		res, err := Launch(ctx, tracker, LaunchRequest{
			Task:          "fail quietly",
			Label:         "silent-fail",
			RestrictTools: true,
			Reply:         "silent",
		})
		if err != nil {
			t.Fatalf("Launch: %v", err)
		}
		settled(t, res)

		if len(ctx.AllReplies()) != 0 || len(ctx.AllActions()) != 0 {
			t.Fatalf("failed silent agent emitted IRC output: replies=%q actions=%q", ctx.AllReplies(), ctx.AllActions())
		}
	})

	t.Run("relay + channel snapshots history and relays with zero tools", func(t *testing.T) {
		sys, ctx, _, tracker := newFixture(t)
		sys.ToolRegistry.Register(&tools.Func{Name: "search", Desc: "search"})
		seed(t, ctx)

		var childHistoryLen int
		insp := &inspectingLLM{
			deliveryResp: []string{"relayed summary"},
			subagentFn: func(_ context.Context, spec core.SubagentSpec) (core.SubagentResult, error) {
				childHistoryLen = len(spec.History)
				return core.SubagentResult{Text: "child findings"}, nil
			},
		}
		sys.SetLLM(insp)

		res, err := Launch(ctx, tracker, LaunchRequest{
			Task:          "research",
			Label:         "relay-channel",
			RestrictTools: true,
			Memory:        "channel",
			Reply:         "relay",
		})
		if err != nil {
			t.Fatalf("Launch: %v", err)
		}
		settled(t, res)

		if childHistoryLen != 1 {
			t.Fatalf("relay+channel child history len = %d, want 1", childHistoryLen)
		}
		insp.mu.Lock()
		req := insp.deliveryReq
		insp.mu.Unlock()
		if req == nil {
			t.Fatal("relay did not invoke LLM")
		}
		if len(req.Tools) != 0 {
			t.Fatalf("relay turn offered tools %v, want zero", req.Tools)
		}
		if replies := ctx.AllReplies(); len(replies) != 1 || replies[0] != "relayed summary" {
			t.Fatalf("replies = %q, want [relayed summary]", replies)
		}
	})
}

func TestLaunchOnFinishGuarantee(t *testing.T) {
	t.Run("runs once before Done closes on success", func(t *testing.T) {
		_, ctx, model, tracker := newFixture(t)
		model.Subagent = func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
			return core.SubagentResult{Text: "ok"}, nil
		}
		var count atomic.Int32
		res, err := Launch(ctx, tracker, LaunchRequest{
			Task:          "work",
			Label:         "finish-ok",
			RestrictTools: true,
			Reply:         "silent",
			OnFinish:      func() { count.Add(1) },
		})
		if err != nil {
			t.Fatalf("Launch: %v", err)
		}
		settled(t, res)
		if got := count.Load(); got != 1 {
			t.Fatalf("OnFinish count = %d, want 1", got)
		}
	})

	t.Run("runs once on synchronous validation, cap, and shutdown errors", func(t *testing.T) {
		sys, ctx, model, tracker := newFixture(t)

		// Invalid tool pattern
		var c1 atomic.Int32
		if _, err := Launch(ctx, tracker, LaunchRequest{
			Task:          "bad tool",
			Label:         "bad",
			Tools:         []string{"nonexistent"},
			RestrictTools: true,
			OnFinish:      func() { c1.Add(1) },
		}); err == nil {
			t.Fatal("expected tool validation error")
		}
		if c1.Load() != 1 {
			t.Fatalf("OnFinish count on tool error = %d, want 1", c1.Load())
		}

		// Tracker cap reached
		mocktest.SetConfig(t, sys, func(c *config.Configuration) {
			c.Bot.SubagentMax = 1
			c.Bot.SubagentMaxPerChat = 1
		})
		release := make(chan struct{})
		model.Subagent = func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
			<-release
			return core.SubagentResult{Text: "ok"}, nil
		}
		first, err := Launch(ctx, tracker, LaunchRequest{
			Task:          "first",
			Label:         "first",
			RestrictTools: true,
			Reply:         "silent",
		})
		if err != nil {
			t.Fatalf("first Launch: %v", err)
		}
		var c2 atomic.Int32
		if _, err := Launch(ctx, tracker, LaunchRequest{
			Task:          "second",
			Label:         "second",
			RestrictTools: true,
			Reply:         "silent",
			OnFinish:      func() { c2.Add(1) },
		}); err == nil {
			t.Fatal("expected cap error")
		}
		if c2.Load() != 1 {
			t.Fatalf("OnFinish count on cap error = %d, want 1", c2.Load())
		}
		close(release)
		settled(t, first)

		// Shutdown rejection
		_ = sys.Close(context.Background())
		var c3 atomic.Int32
		if _, err := Launch(ctx, tracker, LaunchRequest{
			Task:          "after close",
			Label:         "late",
			RestrictTools: true,
			Reply:         "silent",
			OnFinish:      func() { c3.Add(1) },
		}); err == nil {
			t.Fatal("expected shutdown error")
		}
		if c3.Load() != 1 {
			t.Fatalf("OnFinish count on shutdown error = %d, want 1", c3.Load())
		}
	})
}

func TestRegisterDescribesOnlyDelegatablePresets(t *testing.T) {
	sys, _, _, tracker := newFixture(t)
	Register(sys.ToolRegistry, tracker,
		config.AgentConfig{Name: "researcher", Description: "Deep research helper"},
		config.AgentConfig{Name: "url-watcher", Description: "Passive URL watcher", Delegate: boolPtr(false)},
		config.AgentConfig{Name: "coder", Delegate: boolPtr(true)},
	)

	desc := getSpawnTool(t, sys.ToolRegistry).GetSchema().Description()
	if !strings.Contains(desc, "researcher: Deep research helper") {
		t.Errorf("spawn_agent description missing delegatable researcher preset: %s", desc)
	}
	if !strings.Contains(desc, "- coder") {
		t.Errorf("spawn_agent description missing delegatable coder preset: %s", desc)
	}
	if strings.Contains(desc, "url-watcher") {
		t.Errorf("spawn_agent description leaked delegate:false preset url-watcher: %s", desc)
	}
}

func TestSpawnAgentAdHocParametersAndTimeoutClamping(t *testing.T) {
	sys, ctx, model, tracker := newFixture(t)
	sys.ToolRegistry.Register(&tools.Func{Name: "web__fetch", Desc: "fetch"})
	sys.ToolRegistry.Register(&tools.Func{Name: "search", Desc: "search"})
	Register(sys.ToolRegistry, tracker)
	seed(t, ctx)

	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Bot.SubagentTimeout = 2 * time.Minute
		c.API.Timeout = 5 * time.Minute
	})

	spawner := getSpawnTool(t, sys.ToolRegistry)

	// Wait helper via channel captured from Subagent hook
	var mu sync.Mutex
	var specs []core.SubagentSpec
	doneCh := make(chan struct{}, 4)
	model.Subagent = func(_ context.Context, spec core.SubagentSpec) (core.SubagentResult, error) {
		mu.Lock()
		specs = append(specs, spec)
		mu.Unlock()
		doneCh <- struct{}{}
		return core.SubagentResult{Text: "ad-hoc result"}, nil
	}

	// 1. Ad-hoc with all overrides and timeout exceeding SubagentTimeout -> clamped to 2m.
	out, err := spawner.Execute(ctx, map[string]any{
		"task":            "investigate topic",
		"label":           "custom job",
		"model":           "openai/gpt-5-mini",
		"prompt":          "Be terse.",
		"tools":           []any{"web__*"},
		"timeout":         "10m",
		"reply":           "direct",
		"memory":          "channel",
		"thinking_effort": "medium",
	})
	if err != nil {
		t.Fatalf("ad-hoc Execute failed: %v", err)
	}
	if !strings.Contains(out, "custom job") {
		t.Fatalf("unexpected tool output: %q", out)
	}
	<-doneCh
	// Wait until tracker empties so delivery finishes.
	deadline := time.Now().Add(2 * time.Second)
	for len(tracker.List()) > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	mu.Lock()
	spec := specs[0]
	mu.Unlock()
	if spec.Model != "openai/gpt-5-mini" {
		t.Errorf("Model = %q, want openai/gpt-5-mini", spec.Model)
	}
	if spec.Prompt != "Be terse." {
		t.Errorf("Prompt = %q, want Be terse.", spec.Prompt)
	}
	if spec.ThinkingEffort != "medium" {
		t.Errorf("ThinkingEffort = %q, want medium", spec.ThinkingEffort)
	}
	if !spec.RestrictTools || len(spec.Tools) != 1 || spec.Tools[0] != "web__*" {
		t.Errorf("Tools=%v RestrictTools=%v, want [web__*] true", spec.Tools, spec.RestrictTools)
	}
	if spec.Timeout != 2*time.Minute {
		t.Errorf("Timeout = %v, want clamped 2m", spec.Timeout)
	}
	if len(spec.History) != 1 {
		t.Errorf("memory=channel History len = %d, want 1", len(spec.History))
	}

	// 2. When SubagentTimeout is 0, timeout clamps to API.Timeout.
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Bot.SubagentTimeout = 0
		c.API.Timeout = 45 * time.Second
	})
	if _, err := spawner.Execute(ctx, map[string]any{
		"task":    "quick check",
		"timeout": "5m",
		"reply":   "silent",
	}); err != nil {
		t.Fatalf("second ad-hoc Execute failed: %v", err)
	}
	<-doneCh
	for len(tracker.List()) > 0 && time.Now().Before(time.Now().Add(2*time.Second)) {
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	spec2 := specs[1]
	mu.Unlock()
	if spec2.Timeout != 45*time.Second {
		t.Errorf("Timeout with SubagentTimeout=0 = %v, want clamped 45s (API.Timeout)", spec2.Timeout)
	}
	// Omitting tools in ad-hoc mode leaves RestrictTools=false (inherits child-safe tools).
	if spec2.RestrictTools {
		t.Errorf("ad-hoc without tools set RestrictTools=true, want false")
	}

	// 3. Invalid arguments rejected cleanly without announcing.
	actionsBefore := len(ctx.AllActions())
	for _, bad := range []map[string]any{
		{"task": "x", "timeout": "notaduration"},
		{"task": "x", "timeout": "-5s"},
		{"task": "x", "timeout": "0s"},
		{"task": "x", "reply": "bogus"},
		{"task": "x", "memory": "bogus"},
		{"task": "x", "thinking_effort": "galaxybrain"},
	} {
		if _, err := spawner.Execute(ctx, bad); err == nil {
			t.Errorf("Execute(%v) succeeded, want error", bad)
		}
	}
	if len(ctx.AllActions()) != actionsBefore {
		t.Fatalf("invalid spawn_agent calls emitted actions: %q", ctx.AllActions()[actionsBefore:])
	}
}

func TestSpawnAgentNamedPresetAndStrictToolNarrowing(t *testing.T) {
	sys, ctx, model, tracker := newFixture(t)
	irc.RegisterIRCTools(sys.ToolRegistry)
	for _, name := range []string{"irc__kick", "irc__names"} {
		if _, err := sys.ToolRegistry.LoadToolAuto(name); err != nil {
			t.Fatalf("LoadToolAuto(%s): %v", name, err)
		}
	}
	sys.ToolRegistry.Register(&tools.Func{Name: "web__fetch", Desc: "fetch"})
	sys.ToolRegistry.Register(&tools.Func{Name: "web__search", Desc: "search"})
	sys.ToolRegistry.Register(&tools.Func{Name: "github__get_pr", Desc: "get pr"})
	sys.ToolRegistry.Register(&tools.Func{Name: "bash", Desc: "shell"})

	presets := []config.AgentConfig{
		{
			Name:            "researcher",
			Description:     "Research preset",
			Model:           "anthropic/claude-sonnet-4-5",
			Prompt:          "Research thoroughly.",
			ThinkingEffort:  "high",
			MaxTokens:       2048,
			Temperature:     float32Ptr(0.3),
			TopP:            float64Ptr(0.95),
			TopK:            intPtr(40),
			MinP:            float64Ptr(0.05),
			PresencePenalty: float64Ptr(0.75),
			Tools:           []string{"web__*", "github__get_pr"},
			Timeout:         90 * time.Second,
			Memory:          "channel",
			Reply:           "direct",
		},
		{
			Name:     "strict-fetcher",
			Tools:    []string{"web__fetch"},
			Reply:    "silent",
			Delegate: boolPtr(true),
		},
		{
			Name:     "no-tools-agent",
			Tools:    nil,
			Reply:    "silent",
			Delegate: boolPtr(true),
		},
		{
			Name:     "wildcard-agent",
			Tools:    []string{"*"},
			Reply:    "silent",
			Delegate: boolPtr(true),
		},
		{
			Name:     "trigger-only",
			Tools:    []string{"web__fetch"},
			Delegate: boolPtr(false),
		},
	}

	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Agents = presets
		c.Bot.SubagentMax = 8
		c.Bot.SubagentMaxPerChat = 8
	})
	Register(sys.ToolRegistry, tracker, presets...)
	spawner := getSpawnTool(t, sys.ToolRegistry)

	doneCh := make(chan core.SubagentSpec, 8)
	model.Subagent = func(_ context.Context, spec core.SubagentSpec) (core.SubagentResult, error) {
		doneCh <- spec
		return core.SubagentResult{Text: "preset result"}, nil
	}

	// 1. Named preset inherits all fields and defaults label to preset.Name (case-insensitive lookup).
	if _, err := spawner.Execute(ctx, map[string]any{
		"agent": "Researcher",
		"task":  "check RFC",
	}); err != nil {
		t.Fatalf("named preset Execute failed: %v", err)
	}
	spec := <-doneCh
	if spec.Label != "researcher" {
		t.Errorf("Label = %q, want researcher", spec.Label)
	}
	if spec.Model != "anthropic/claude-sonnet-4-5" {
		t.Errorf("Model = %q", spec.Model)
	}
	if spec.Prompt != "Research thoroughly." {
		t.Errorf("Prompt = %q", spec.Prompt)
	}
	if spec.ThinkingEffort != "high" {
		t.Errorf("ThinkingEffort = %q", spec.ThinkingEffort)
	}
	if spec.MaxTokens != 2048 {
		t.Errorf("MaxTokens = %d", spec.MaxTokens)
	}
	if spec.Temperature == nil || *spec.Temperature != 0.3 {
		t.Errorf("Temperature = %v", spec.Temperature)
	}
	if spec.TopP == nil || *spec.TopP != 0.95 {
		t.Errorf("TopP = %v, want 0.95", spec.TopP)
	}
	if spec.TopK == nil || *spec.TopK != 40 {
		t.Errorf("TopK = %v, want 40", spec.TopK)
	}
	if spec.MinP == nil || *spec.MinP != 0.05 {
		t.Errorf("MinP = %v, want 0.05", spec.MinP)
	}
	if spec.PresencePenalty == nil || *spec.PresencePenalty != 0.75 {
		t.Errorf("PresencePenalty = %v, want 0.75", spec.PresencePenalty)
	}
	if !spec.RestrictTools || len(spec.Tools) != 2 {
		t.Errorf("Tools=%v RestrictTools=%v", spec.Tools, spec.RestrictTools)
	}
	if spec.Timeout != 90*time.Second {
		t.Errorf("Timeout = %v, want 90s", spec.Timeout)
	}

	// 2. Narrowing preset tools is ALLOWED:
	//    - ["web__*"] narrows ["web__*", "github__get_pr"]
	//    - ["web__fetch"] narrows ["web__*", "github__get_pr"]
	//    - [] narrows to zero tools
	for _, narrowed := range [][]any{
		{"web__*"},
		{"web__fetch"},
		{},
	} {
		if _, err := spawner.Execute(ctx, map[string]any{
			"agent": "researcher",
			"task":  "narrow check",
			"tools": narrowed,
			"reply": "silent",
		}); err != nil {
			t.Fatalf("narrowing tools %v unexpectedly refused: %v", narrowed, err)
		}
		got := <-doneCh
		if !got.RestrictTools {
			t.Errorf("narrowed %v lost RestrictTools=true", narrowed)
		}
		if len(got.Tools) != len(narrowed) {
			t.Errorf("narrowed %v got tools %v", narrowed, got.Tools)
		}
	}

	// 3. Refusal cases: unknown agent, delegate:false, and EVERY widening attempt.
	refusalCases := []struct {
		name string
		args map[string]any
	}{
		{"unknown agent", map[string]any{"agent": "missing", "task": "hi"}},
		{"delegate false", map[string]any{"agent": "trigger-only", "task": "hi"}},
		{"widen zero-tool preset with tool", map[string]any{"agent": "no-tools-agent", "task": "hi", "tools": []any{"web__fetch"}}},
		{"widen zero-tool preset with star", map[string]any{"agent": "no-tools-agent", "task": "hi", "tools": []any{"*"}}},
		{"widen single tool to glob", map[string]any{"agent": "strict-fetcher", "task": "hi", "tools": []any{"web__*"}}},
		{"widen single tool to star", map[string]any{"agent": "strict-fetcher", "task": "hi", "tools": []any{"*"}}},
		{"widen preset with extra unpermitted tool", map[string]any{"agent": "researcher", "task": "hi", "tools": []any{"web__fetch", "bash"}}},
		{"widen preset with star", map[string]any{"agent": "researcher", "task": "hi", "tools": []any{"*"}}},
		{"wildcard preset cannot grant channel write", map[string]any{"agent": "wildcard-agent", "task": "hi", "tools": []any{"irc__kick"}}},
		{"wildcard preset cannot grant spawn_agent", map[string]any{"agent": "wildcard-agent", "task": "hi", "tools": []any{subagent.ToolName}}},
	}

	for _, tc := range refusalCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := spawner.Execute(ctx, tc.args)
			if err == nil {
				t.Fatalf("expected refusal for %s, got nil", tc.name)
			}
			var toolErr *tools.ToolError
			if !errors.As(err, &toolErr) || toolErr.Code != "SPAWN_REFUSED" {
				t.Fatalf("expected SPAWN_REFUSED tool error, got %T: %v", err, err)
			}
		})
	}

	// 4. Even when the preset's single tool is the ONLY tool registered in the registry,
	//    widening with "*" or "web__*" MUST STILL be refused!
	soloSys, soloCtx, _, soloTracker := newFixture(t)
	soloSys.ToolRegistry.Register(&tools.Func{Name: "web__fetch", Desc: "fetch"})
	soloPresets := []config.AgentConfig{{Name: "solo", Tools: []string{"web__fetch"}}}
	mocktest.SetConfig(t, soloSys, func(c *config.Configuration) { c.Agents = soloPresets })
	Register(soloSys.ToolRegistry, soloTracker, soloPresets...)
	soloSpawner := getSpawnTool(t, soloSys.ToolRegistry)
	for _, widen := range [][]any{{"*"}, {"web__*"}} {
		if _, err := soloSpawner.Execute(soloCtx, map[string]any{
			"agent": "solo",
			"task":  "hi",
			"tools": widen,
		}); err == nil {
			t.Fatalf("widening solo preset with %v succeeded, want refusal", widen)
		}
	}

	// Drain any remaining tracked agents cleanly before test cleanup.
	deadline := time.Now().Add(2 * time.Second)
	for len(tracker.List()) > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
}

func float64Ptr(v float64) *float64 { return &v }
func intPtr(v int) *int             { return &v }

func TestLaunchRejectsInvalidSamplingSynchronously(t *testing.T) {
	_, ctx, _, tracker := newFixture(t)
	cases := []struct {
		name string
		req  LaunchRequest
	}{
		{"top_p", LaunchRequest{Task: "hi", TopP: float64Ptr(1.2), RestrictTools: true}},
		{"top_k", LaunchRequest{Task: "hi", TopK: intPtr(-1), RestrictTools: true}},
		{"min_p", LaunchRequest{Task: "hi", MinP: float64Ptr(-0.1), RestrictTools: true}},
		{"presence_penalty", LaunchRequest{Task: "hi", PresencePenalty: float64Ptr(3.0), RestrictTools: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			finished := false
			tc.req.OnFinish = func() { finished = true }
			if _, err := Launch(ctx, tracker, tc.req); err == nil {
				t.Fatalf("Launch(%s) succeeded, want error", tc.name)
			}
			if !finished {
				t.Fatalf("Launch(%s) did not invoke OnFinish on error", tc.name)
			}
		})
	}
}

// An agent's limits bind the agent, not one entry point: every caller gets the same Limiter.
func TestTrackerSharesOneLimiterPerAgent(t *testing.T) {
	tracker := NewTracker()
	agent := config.AgentConfig{Name: "Researcher", MaxConcurrent: 1, RateBurst: 2, RateInterval: 10 * time.Minute}
	fromTrigger := tracker.LimiterFor(agent)
	fromSpawn := tracker.LimiterFor(config.AgentConfig{Name: " researcher "})
	if fromTrigger != fromSpawn {
		t.Fatal("the trigger and spawn_agent paths got different limiters for one agent")
	}
	if other := tracker.LimiterFor(config.AgentConfig{Name: "other"}); other == fromTrigger {
		t.Fatal("two agents share a limiter")
	}

	now := time.Unix(1000, 0)
	if ok, reason := fromTrigger.TryAcquire(now); !ok {
		t.Fatalf("first run refused: %s", reason)
	}
	if ok, reason := fromSpawn.TryAcquire(now); ok || reason != "concurrency_limit" {
		t.Fatalf("second concurrent run = (%v, %q), want concurrency_limit", ok, reason)
	}
	fromTrigger.Release()
	if ok, reason := fromSpawn.TryAcquire(now); !ok {
		t.Fatalf("run after release refused: %s", reason)
	}
	fromSpawn.Release()
	if ok, reason := fromSpawn.TryAcquire(now); ok || reason != "rate_limit" {
		t.Fatalf("third run in the window = (%v, %q), want rate_limit", ok, reason)
	}
	if got := fromTrigger.Active(); got != 0 {
		t.Fatalf("active = %d after refusals and releases, want 0", got)
	}
}

// Trigger-launched YAML agents carry their own limiter: they neither count against
// nor are refused by the spawn_agent caps.
func TestTrackerCapsIgnoreTriggeredAgents(t *testing.T) {
	tracker := NewTracker()
	info := core.AgentInfo{Label: "x", Conversation: "#chan", Started: time.Now()}
	for i := range 5 {
		if _, err := tracker.admit(info, false, 4, 2, nil); err != nil {
			t.Fatalf("triggered run %d refused by the spawn caps: %v", i+1, err)
		}
	}
	for i := range 2 {
		if _, err := tracker.admit(info, true, 4, 2, nil); err != nil {
			t.Fatalf("spawn %d refused although no capped run was active: %v", i+1, err)
		}
	}
	if _, err := tracker.admit(info, true, 4, 2, nil); err == nil {
		t.Fatal("third spawn in one conversation passed the per-chat cap of 2")
	}
	if got := len(tracker.List()); got != 7 {
		t.Fatalf("tracker lists %d runs, want all 7 for /agents and /clear", got)
	}
}

func TestPatternSubsumedByRejectsClassesThatCanMatchSlash(t *testing.T) {
	for _, tc := range []struct {
		req, allow string
		want       bool
	}{
		{"web_fetch", "web_*", true},
		{"web_f*", "web_*", true},
		{"web_*", "*", true},
		{"web_[^x]", "web_*", false},
		{"web_[^x]", "*", false},
		{"a/b", "*", false},
		{"web_[^x]", "web_[^x]", true},
	} {
		if got := patternSubsumedBy(tc.req, tc.allow); got != tc.want {
			t.Errorf("patternSubsumedBy(%q, %q) = %v, want %v", tc.req, tc.allow, got, tc.want)
		}
	}
}

func TestLaunchPassiveSilence(t *testing.T) {
	t.Run("error stays silent", func(t *testing.T) {
		_, ctx, model, tracker := newFixture(t)
		model.Subagent = func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
			return core.SubagentResult{}, errors.New("upstream outage")
		}
		res, err := Launch(ctx, tracker, LaunchRequest{
			Task:          "watch chatter",
			Label:         "watcher",
			RestrictTools: true,
			Reply:         "relay",
			Passive:       true,
		})
		if err != nil {
			t.Fatalf("Launch: %v", err)
		}
		settled(t, res)
		if len(ctx.AllReplies()) != 0 || len(ctx.AllActions()) != 0 {
			t.Fatalf("passive error spoke: replies=%q actions=%q", ctx.AllReplies(), ctx.AllActions())
		}
	})

	t.Run("timeout stays silent", func(t *testing.T) {
		_, ctx, model, tracker := newFixture(t)
		model.Subagent = func(runCtx context.Context, _ core.SubagentSpec) (core.SubagentResult, error) {
			<-runCtx.Done()
			return core.SubagentResult{}, runCtx.Err()
		}
		res, err := Launch(ctx, tracker, LaunchRequest{
			Task:          "slow watch",
			Label:         "watcher",
			RestrictTools: true,
			Timeout:       20 * time.Millisecond,
			Reply:         "relay",
			Passive:       true,
		})
		if err != nil {
			t.Fatalf("Launch: %v", err)
		}
		settled(t, res)
		if len(ctx.AllReplies()) != 0 || len(ctx.AllActions()) != 0 {
			t.Fatalf("passive timeout spoke: replies=%q actions=%q", ctx.AllReplies(), ctx.AllActions())
		}
	})

	t.Run("panic stays silent", func(t *testing.T) {
		_, ctx, model, tracker := newFixture(t)
		model.Subagent = func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
			panic("unexpected crash")
		}
		res, err := Launch(ctx, tracker, LaunchRequest{
			Task:          "crash watch",
			Label:         "watcher",
			RestrictTools: true,
			Reply:         "relay",
			Passive:       true,
		})
		if err != nil {
			t.Fatalf("Launch: %v", err)
		}
		settled(t, res)
		if len(ctx.AllReplies()) != 0 || len(ctx.AllActions()) != 0 {
			t.Fatalf("passive panic spoke: replies=%q actions=%q", ctx.AllReplies(), ctx.AllActions())
		}
	})

	t.Run("empty relay reply stays silent", func(t *testing.T) {
		_, ctx, model, tracker := newFixture(t)
		seed(t, ctx)
		model.Subagent = func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
			return core.SubagentResult{Text: "   "}, nil
		}
		res, err := Launch(ctx, tracker, LaunchRequest{
			Task:          "quiet watch",
			Label:         "watcher",
			RestrictTools: true,
			Reply:         "relay",
			Passive:       true,
		})
		if err != nil {
			t.Fatalf("Launch: %v", err)
		}
		settled(t, res)
		if len(ctx.AllReplies()) != 0 || len(ctx.AllActions()) != 0 {
			t.Fatalf("passive empty relay spoke: replies=%q actions=%q", ctx.AllReplies(), ctx.AllActions())
		}
	})
}

func TestRelayNonexistentConversationDoesNotCreateSession(t *testing.T) {
	sys, ctx, model, tracker := newFixture(t)
	model.Subagent = func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
		return core.SubagentResult{Text: "verbatim answer"}, nil
	}

	res, err := Launch(ctx, tracker, LaunchRequest{
		Task:          "answer without history",
		Label:         "helper",
		RestrictTools: true,
		Reply:         "relay",
	})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	settled(t, res)

	if replies := ctx.AllReplies(); len(replies) != 1 || replies[0] != "[helper] verbatim answer" {
		t.Fatalf("replies = %q, want [[helper] verbatim answer]", replies)
	}
	if model.GetLastRequest() != nil {
		t.Fatal("relay on nonexistent conversation unexpectedly ran LLM")
	}
	if keys := sys.Memory.Keys(); len(keys) != 0 {
		t.Fatalf("relay on nonexistent conversation created sessions: %v", keys)
	}
}

// Simulates /clear holding the conversation lease and clearing the transcript before
// canceling active subagents: delivery must serialize through WithConversation on an
// existing-but-empty conversation rather than bypassing the lease via InspectConversation.
func TestRelayClearCancellationRaceStaysSilent(t *testing.T) {
	_, ctx, model, tracker := newFixture(t)
	seed(t, ctx)

	clearCleared := make(chan struct{})
	childFinished := make(chan struct{})
	releaseClear := make(chan struct{})
	clearDone := make(chan struct{})

	go func() {
		defer close(clearDone)
		_ = core.WithConversation(ctx, "clear", func(turn *core.Turn) {
			if err := turn.Conversation.Clear(); err != nil {
				t.Errorf("Clear: %v", err)
			}
			close(clearCleared)
			<-childFinished
			// Give delivery a moment to reach InspectConversation / WithConversation.
			time.Sleep(30 * time.Millisecond)
			tracker.CancelSession(turn.GetConversationKey())
			<-releaseClear
		}, nil)
	}()
	<-clearCleared

	model.Subagent = func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
		close(childFinished)
		return core.SubagentResult{Text: "stale report after clear"}, nil
	}
	res, err := Launch(ctx, tracker, LaunchRequest{
		Task:          "in-flight work",
		Label:         "racer",
		RestrictTools: true,
		Reply:         "relay",
	})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	close(releaseClear)
	<-clearDone
	settled(t, res)

	if replies := ctx.AllReplies(); len(replies) != 0 {
		t.Fatalf("canceled subagent leaked reply during /clear race: %q", replies)
	}
}

type budgetRecordingContext struct {
	*mocktest.MockChatContext
	mu       sync.Mutex
	timeouts []time.Duration
}

func (c *budgetRecordingContext) UnprivilegedBackground(timeout time.Duration) (core.ChatContextInterface, context.CancelFunc) {
	c.mu.Lock()
	c.timeouts = append(c.timeouts, timeout)
	c.mu.Unlock()
	base, cancel := c.MockChatContext.UnprivilegedBackground(timeout)
	return &budgetRecordingChild{ChatContextInterface: base, parent: c}, cancel
}

type budgetRecordingChild struct {
	core.ChatContextInterface
	parent *budgetRecordingContext
}

func (c *budgetRecordingChild) UnprivilegedBackground(timeout time.Duration) (core.ChatContextInterface, context.CancelFunc) {
	return c.parent.UnprivilegedBackground(timeout)
}

func TestDeliveryUsesLiveAPITimeout(t *testing.T) {
	sys, base, model, tracker := newFixture(t)
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.API.Timeout = 100 * time.Millisecond
	})
	ctx := &budgetRecordingContext{MockChatContext: base.WithConfig(sys.GetConfig())}
	seed(t, base)

	model.Subagent = func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
		mocktest.SetConfig(t, sys, func(c *config.Configuration) {
			c.API.Timeout = 30 * time.Second
		})
		return core.SubagentResult{Text: "done after timeout change"}, nil
	}
	model.Responses = []string{"relayed with live budget"}

	res, err := Launch(ctx, tracker, LaunchRequest{
		Task:          "long job",
		Label:         "worker",
		RestrictTools: true,
		Reply:         "relay",
	})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	settled(t, res)

	ctx.mu.Lock()
	got := append([]time.Duration(nil), ctx.timeouts...)
	ctx.mu.Unlock()
	if len(got) < 2 {
		t.Fatalf("expected at least 2 UnprivilegedBackground calls (exec + delivery), got %v", got)
	}
	// Last UnprivilegedBackground call is deliveryWithLifecycle: 2 * live API.Timeout (60s).
	if deliveryBudget := got[len(got)-1]; deliveryBudget != 60*time.Second {
		t.Fatalf("delivery budget = %s, want 60s from live API.Timeout", deliveryBudget)
	}
}

func TestRecordChannelMemoryBoundsOversizedMessages(t *testing.T) {
	sys, ctx, model, tracker := newFixture(t)
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Session.MaxContext = 4000
	})
	sys.Memory.SetBudget(4000)

	hugeTask := strings.Repeat("task-word ", 6000)
	hugeReply := strings.Repeat("reply-word ", 6000)
	model.Subagent = func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
		return core.SubagentResult{Text: hugeReply}, nil
	}

	res, err := Launch(ctx, tracker, LaunchRequest{
		Task:          hugeTask,
		Label:         "archiver",
		RestrictTools: true,
		Memory:        "channel",
		Reply:         "silent",
	})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	settled(t, res)

	snap, err := core.InspectConversation(ctx)
	if err != nil {
		t.Fatalf("InspectConversation: %v", err)
	}
	if len(snap.Messages) != 2 {
		t.Fatalf("recorded messages = %d, want 2", len(snap.Messages))
	}
	for i, orig := range []string{hugeTask, hugeReply} {
		stored := snap.Messages[i].Content
		if len(stored) >= len(orig) {
			t.Errorf("message[%d] was not bounded: stored %d bytes >= original %d bytes", i, len(stored), len(orig))
		}
		if !strings.Contains(stored, "message stored as artifact") {
			t.Errorf("message[%d] missing artifact receipt: %q", i, stored[max(0, len(stored)-120):])
		}
	}
}

func TestSpawnAgentSharesLimiterWithoutBurningTokensOnRejection(t *testing.T) {
	sys, ctx, model, tracker := newFixture(t)
	preset := config.AgentConfig{
		Name:          "researcher",
		MaxConcurrent: 1,
		RateBurst:     1,
		RateInterval:  10 * time.Minute,
		Delegate:      boolPtr(true),
		Reply:         "silent",
	}
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Bot.SubagentMax = 4
		c.Bot.SubagentMaxPerChat = 1
		c.Agents = []config.AgentConfig{preset}
	})
	ctx = ctx.WithConfig(sys.GetConfig())

	Register(sys.ToolRegistry, tracker, preset)
	spawnTool := getSpawnTool(t, sys.ToolRegistry)

	// Hold the single per-chat cap with an ad-hoc subagent so spawn_agent(agent=researcher) is rejected.
	adHocStarted := make(chan struct{})
	releaseAdHoc := make(chan struct{})
	model.Subagent = func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
		select {
		case <-adHocStarted:
		default:
			close(adHocStarted)
		}
		<-releaseAdHoc
		return core.SubagentResult{Text: "ok"}, nil
	}
	adHocRes, err := Launch(ctx, tracker, LaunchRequest{
		Task:          "occupy cap",
		Label:         "blocker",
		RestrictTools: true,
		Reply:         "silent",
	})
	if err != nil {
		t.Fatalf("ad-hoc Launch: %v", err)
	}
	<-adHocStarted

	// Two rejected spawn_agent calls must NOT leak active slots or burn researcher's single rate token.
	for i := range 2 {
		_, err := spawnTool.Execute(core.WithChat(ctx, ctx), map[string]any{
			"agent": "researcher",
			"task":  "should be cap-refused",
		})
		if err == nil {
			t.Fatalf("rejected spawn %d unexpectedly succeeded", i+1)
		}
	}
	limiter := tracker.LimiterFor(preset)
	if got := limiter.Active(); got != 0 {
		t.Fatalf("limiter.Active() = %d after rejected spawns, want 0", got)
	}

	// Free the per-chat cap: researcher must still have its rate token intact and launch cleanly.
	close(releaseAdHoc)
	settled(t, adHocRes)

	researchStarted := make(chan struct{})
	releaseResearch := make(chan struct{})
	model.Subagent = func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
		close(researchStarted)
		<-releaseResearch
		return core.SubagentResult{Text: "done"}, nil
	}

	if _, err := spawnTool.Execute(core.WithChat(ctx, ctx), map[string]any{
		"agent": "researcher",
		"task":  "real work",
	}); err != nil {
		t.Fatalf("spawn_agent failed after cap cleared (token was burned on prior rejections): %v", err)
	}
	<-researchStarted

	// While running via spawn_agent, the shared limiter refuses concurrent trigger/spawn acquisition.
	if ok, reason := limiter.TryAcquire(time.Now()); ok || reason != "concurrency_limit" {
		t.Fatalf("shared limiter while spawn_agent active = (%v, %q), want concurrency_limit", ok, reason)
	}
	close(releaseResearch)
	deadline := time.Now().Add(5 * time.Second)
	for limiter.Active() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := limiter.Active(); got != 0 {
		t.Fatalf("limiter.Active() = %d after spawn_agent finished, want 0", got)
	}
}

type panickingReplyActionContext struct {
	*mocktest.MockChatContext
}

func (c *panickingReplyActionContext) ReplyAction(string) {
	panic("reply action boom")
}

func TestLaunchPanicDuringAnnounceCleansUpWithoutHanging(t *testing.T) {
	sys, base, model, tracker := newFixture(t)
	model.Subagent = func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
		return core.SubagentResult{Text: "ok"}, nil
	}
	limiter := NewLimiter(config.AgentConfig{Name: "p", MaxConcurrent: 1, RateBurst: 2, RateInterval: time.Minute})
	if ok, reason := limiter.TryAcquire(time.Now()); !ok {
		t.Fatalf("TryAcquire: %s", reason)
	}

	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
			}
		}()
		_, _ = Launch(&panickingReplyActionContext{MockChatContext: base}, tracker, LaunchRequest{
			Task:          "announce panic",
			Label:         "panicker",
			RestrictTools: true,
			Announce:      true,
			OnFinish:      limiter.Release,
			OnReject:      limiter.ReleaseUnused,
		})
	}()
	if !panicked {
		t.Fatal("expected panic from ReplyAction")
	}

	// Goroutine must unblock, release the limiter, forget tracker entry, and drain cleanly.
	closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := sys.Close(closeCtx); err != nil {
		t.Fatalf("sys.Close hung or failed after announce panic: %v", err)
	}
	if got := limiter.Active(); got != 0 {
		t.Fatalf("limiter.Active() = %d after announce panic, want 0", got)
	}
	if got := len(tracker.List()); got != 0 {
		t.Fatalf("tracker still lists %d agents after announce panic", got)
	}
}
