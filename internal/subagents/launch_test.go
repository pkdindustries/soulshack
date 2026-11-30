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
