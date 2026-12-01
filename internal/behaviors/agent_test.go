package behaviors

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/tools"
	"github.com/lrstanley/girc"

	"pkdindustries/soulshack/internal/commands"
	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/subagents"
	mocktest "pkdindustries/soulshack/internal/testutil"
)

func boolPtr(v bool) *bool          { return &v }
func float32Ptr(v float32) *float32 { return &v }
func float64Ptr(v float64) *float64 { return &v }
func intPtr(v int) *int             { return &v }

func TestNewAgentBehaviorValidationAndMetadata(t *testing.T) {
	t.Run("deduplicates events and sets name", func(t *testing.T) {
		ab, err := NewAgentBehavior(config.AgentConfig{
			Name: "multi",
			Triggers: []config.AgentTriggerConfig{
				{Command: "!one"},
				{Match: "foo"},
				{Event: "topic", Match: "release"},
				{Event: "join", TargetSelf: true},
				{Event: "mode", Mode: "+o", TargetSelf: true},
				{Event: "topic"},
			},
		}, subagents.NewTracker())
		if err != nil {
			t.Fatalf("NewAgentBehavior failed: %v", err)
		}
		if ab.Name() != "agent:multi" {
			t.Fatalf("Name() = %q, want agent:multi", ab.Name())
		}
		wantEvents := []string{girc.PRIVMSG, girc.TOPIC, girc.JOIN, girc.MODE}
		if got := ab.Events(); !slices.Equal(got, wantEvents) {
			t.Fatalf("Events() = %v, want %v", got, wantEvents)
		}
	})

	t.Run("rejects empty name, bad regex, and unsupported event", func(t *testing.T) {
		for _, tc := range []config.AgentConfig{
			{Name: "", Triggers: []config.AgentTriggerConfig{{Command: "!x"}}},
			{Name: "badre", Triggers: []config.AgentTriggerConfig{{Match: "[unclosed"}}},
			{Name: "badev", Triggers: []config.AgentTriggerConfig{{Event: "part"}}},
		} {
			if _, err := NewAgentBehavior(tc, nil); err == nil {
				t.Errorf("NewAgentBehavior(%+v) succeeded, want error", tc)
			}
		}
	})
}

func TestAgentBehaviorTriggerMatching(t *testing.T) {
	t.Run("privmsg command matching, addressing strip, and trailing task", func(t *testing.T) {
		ab, err := NewAgentBehavior(config.AgentConfig{
			Name: "researcher",
			Triggers: []config.AgentTriggerConfig{
				{Command: "!research"},
			},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}

		// Standard command with trailing arguments
		ctx := mocktest.NewMockContext().WithAddressed(false).WithSource("alice")
		ev := &girc.Event{Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{"#test", "!research   quantum computing  "}}
		m, ok := ab.matchTrigger(ctx, ev)
		if !ok || m.task != "quantum computing" {
			t.Fatalf("match = (%+v, %v), want task 'quantum computing'", m, ok)
		}

		// Case-insensitive command match with no trailing text falls back to command token
		evBare := &girc.Event{Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{"#test", "!RESEARCH"}}
		m, ok = ab.matchTrigger(ctx, evBare)
		if !ok || m.task != "!research" {
			t.Fatalf("bare match = (%+v, %v), want task '!research'", m, ok)
		}

		// Prefix collision (!researcher != !research) must NOT match
		evCollision := &girc.Event{Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{"#test", "!researcher foo"}}
		if _, ok := ab.matchTrigger(ctx, evCollision); ok {
			t.Fatal("!research falsely matched !researcher")
		}

		// Mid-message token must NOT match
		evMid := &girc.Event{Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{"#test", "please !research foo"}}
		if _, ok := ab.matchTrigger(ctx, evMid); ok {
			t.Fatal("mid-message !research falsely matched")
		}

		// Addressed command strips bot nick prefix
		abAddr, err := NewAgentBehavior(config.AgentConfig{
			Name: "researcher-addr",
			Triggers: []config.AgentTriggerConfig{
				{Command: "!research", Addressed: boolPtr(true)},
			},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		addrCtx := mocktest.NewMockContext().WithAddressed(true).WithSource("alice")
		addrCtx.SetBotNick("soulshack")
		evAddr := &girc.Event{Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{"#test", "SoulShack: !research irc history"}}
		m, ok = abAddr.matchTrigger(addrCtx, evAddr)
		if !ok || m.task != "irc history" {
			t.Fatalf("addressed command match = (%+v, %v), want task 'irc history'", m, ok)
		}
		if _, ok := abAddr.matchTrigger(ctx, ev); ok {
			t.Fatal("non-addressed message matched addressed:true trigger")
		}
	})

	t.Run("private policy, channels allowlist, and fail-closed from hostmask", func(t *testing.T) {
		abDefault, _ := NewAgentBehavior(config.AgentConfig{
			Name: "chan-only",
			Triggers: []config.AgentTriggerConfig{
				{Match: "ping", Channels: []string{"#Ops"}, From: []string{"alice!*@trusted.host"}},
			},
		}, nil)

		chanCtx := mocktest.NewMockContext().WithPrivate(false).WithAddressed(false).WithSource("alice")
		pmCtx := mocktest.NewMockContext().WithPrivate(true).WithAddressed(false).WithSource("alice")

		goodEv := &girc.Event{
			Command: girc.PRIVMSG,
			Source:  &girc.Source{Name: "alice", Ident: "~a", Host: "trusted.host"},
			Params:  []string{"#ops", "ping"},
		}
		if !abDefault.Check(chanCtx, goodEv) {
			t.Fatal("expected case-folded channel + hostmask match")
		}
		// PM rejected when Private is nil
		if abDefault.Check(pmCtx, goodEv) {
			t.Fatal("PM matched default (Private=nil) trigger")
		}
		// Wrong channel rejected
		wrongChan := &girc.Event{
			Command: girc.PRIVMSG,
			Source:  goodEv.Source,
			Params:  []string{"#other", "ping"},
		}
		if abDefault.Check(chanCtx, wrongChan) {
			t.Fatal("wrong channel matched")
		}
		// Wrong hostmask or incomplete source fails closed
		wrongHost := &girc.Event{
			Command: girc.PRIVMSG,
			Source:  &girc.Source{Name: "alice", Ident: "~a", Host: "evil.host"},
			Params:  []string{"#ops", "ping"},
		}
		if abDefault.Check(chanCtx, wrongHost) {
			t.Fatal("wrong hostmask matched")
		}
		incompleteSrc := &girc.Event{
			Command: girc.PRIVMSG,
			Source:  &girc.Source{Name: "alice"},
			Params:  []string{"#ops", "ping"},
		}
		if abDefault.Check(chanCtx, incompleteSrc) {
			t.Fatal("incomplete source matched from allowlist")
		}
		nilSrc := &girc.Event{Command: girc.PRIVMSG, Params: []string{"#ops", "ping"}}
		if abDefault.Check(chanCtx, nilSrc) {
			t.Fatal("nil source matched from allowlist")
		}

		// Explicit private: true matches ONLY PMs, never channels
		abPM, _ := NewAgentBehavior(config.AgentConfig{
			Name: "pm-only",
			Triggers: []config.AgentTriggerConfig{
				{Match: "secret", Private: boolPtr(true)},
			},
		}, nil)
		pmEv := &girc.Event{Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{"soulshack", "secret"}}
		if !abPM.Check(pmCtx, pmEv) {
			t.Fatal("PM did not match private:true trigger")
		}
		if abPM.Check(chanCtx, &girc.Event{Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{"#ops", "secret"}}) {
			t.Fatal("channel message matched private:true trigger")
		}
	})

	t.Run("topic, join, and mode triggers including target_self and case folding", func(t *testing.T) {
		abTopic, _ := NewAgentBehavior(config.AgentConfig{
			Name:     "topic-watcher",
			Triggers: []config.AgentTriggerConfig{{Event: "topic", Match: "(?i)incident"}},
		}, nil)
		ctx := mocktest.NewMockContext().WithSource("alice")
		ctx.SetBotNick("soul[bot]")
		ctx.SetServerOption("CASEMAPPING", "rfc1459")
		ctx.SetServerOption("CHANMODES", "beI,k,lfj,imnpst")

		if !abTopic.Check(ctx, &girc.Event{Command: girc.TOPIC, Source: &girc.Source{Name: "alice"}, Params: []string{"#ops", "Active INCIDENT #42"}}) {
			t.Fatal("topic trigger failed to match regex")
		}
		if abTopic.Check(ctx, &girc.Event{Command: girc.TOPIC, Source: &girc.Source{Name: "alice"}, Params: []string{"#ops", "normal chatter"}}) {
			t.Fatal("topic trigger falsely matched non-matching topic")
		}

		abJoinSelf, _ := NewAgentBehavior(config.AgentConfig{
			Name:     "join-self",
			Triggers: []config.AgentTriggerConfig{{Event: "join", TargetSelf: true}},
		}, nil)
		if !abJoinSelf.Check(ctx, &girc.Event{Command: girc.JOIN, Source: &girc.Source{Name: "Soul{Bot}"}, Params: []string{"#ops"}}) {
			t.Fatal("join target_self failed on RFC1459 folded bot nick")
		}
		if abJoinSelf.Check(ctx, &girc.Event{Command: girc.JOIN, Source: &girc.Source{Name: "other"}, Params: []string{"#ops"}}) {
			t.Fatal("join target_self falsely matched other user")
		}

		abJoinAny, _ := NewAgentBehavior(config.AgentConfig{
			Name:     "join-any",
			Triggers: []config.AgentTriggerConfig{{Event: "join"}},
		}, nil)
		if !abJoinAny.Check(ctx, &girc.Event{Command: girc.JOIN, Source: &girc.Source{Name: "other"}, Params: []string{"#ops"}}) {
			t.Fatal("join (target_self=false) failed to match other user")
		}

		abModeOpSelf, _ := NewAgentBehavior(config.AgentConfig{
			Name:     "mode-op-self",
			Triggers: []config.AgentTriggerConfig{{Event: "mode", Mode: "+o", TargetSelf: true}},
		}, nil)
		if !abModeOpSelf.Check(ctx, &girc.Event{Command: girc.MODE, Source: &girc.Source{Name: "alice"}, Params: []string{"#ops", "+jo", "3:10", "Soul{Bot}"}}) {
			t.Fatal("mode +o target_self failed on mixed mode with RFC1459 nick")
		}
		if abModeOpSelf.Check(ctx, &girc.Event{Command: girc.MODE, Source: &girc.Source{Name: "alice"}, Params: []string{"#ops", "-o", "soul[bot]"}}) {
			t.Fatal("mode +o falsely matched -o")
		}
		if abModeOpSelf.Check(ctx, &girc.Event{Command: girc.MODE, Source: &girc.Source{Name: "alice"}, Params: []string{"#ops", "+o", "someoneelse"}}) {
			t.Fatal("mode +o target_self falsely matched another nick")
		}
		if abModeOpSelf.Check(ctx, &girc.Event{Command: girc.MODE, Source: &girc.Source{Name: "alice"}, Params: []string{"#ops", "+o"}}) {
			t.Fatal("mode +o target_self falsely matched missing nick")
		}

		abModeChan, _ := NewAgentBehavior(config.AgentConfig{
			Name:     "mode-moderated",
			Triggers: []config.AgentTriggerConfig{{Event: "mode", Mode: "+m"}},
		}, nil)
		if !abModeChan.Check(ctx, &girc.Event{Command: girc.MODE, Source: &girc.Source{Name: "alice"}, Params: []string{"#ops", "+m"}}) {
			t.Fatal("mode +m failed to match parameterless channel mode")
		}
	})
}

func TestRegistryProcessFallthroughBehavior(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	tracker := subagents.NewTracker()
	sys.SetAgents(tracker)

	var agentRan atomic.Bool
	agentDone := make(chan struct{})
	sys.SetLLM(&mocktest.MockLLM{
		Responses: []string{"addressed reply"},
		Subagent: func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
			agentRan.Store(true)
			close(agentDone)
			return core.SubagentResult{Text: "background observed"}, nil
		},
	})

	fallthroughAgent, err := NewAgentBehavior(config.AgentConfig{
		Name:  "observer",
		Reply: "silent",
		Triggers: []config.AgentTriggerConfig{
			{Match: "hello", Fallthrough: true},
		},
	}, tracker)
	if err != nil {
		t.Fatal(err)
	}

	cmdReg := commands.NewRegistry()
	cmdReg.Register(&commands.CompletionCommand{})

	reg := NewRegistry()
	reg.Register(fallthroughAgent)
	reg.Register(&AddressedBehavior{CmdRegistry: cmdReg})

	ctx := mocktest.NewMockContext().WithSystem(sys).WithAddressed(true).WithArgs("hello").WithSource("alice")
	ev := &girc.Event{Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{"#test", "soulshack: hello"}}

	if !reg.Process(ctx, ev) {
		t.Fatal("Process returned false")
	}
	select {
	case <-agentDone:
	case <-time.After(2 * time.Second):
		t.Fatal("fallthrough agent did not run")
	}
	if !agentRan.Load() {
		t.Fatal("expected fallthrough agent to run")
	}
	if ctx.ReplyCount() != 1 || ctx.LastReply() != "addressed reply" {
		t.Fatalf("subsequent AddressedBehavior did not run after fallthrough: %q", ctx.AllReplies())
	}

	// Non-fallthrough agent stops dispatch before AddressedBehavior.
	stopAgent, err := NewAgentBehavior(config.AgentConfig{
		Name:  "stopper",
		Reply: "silent",
		Triggers: []config.AgentTriggerConfig{
			{Command: "!stop", Fallthrough: false},
		},
	}, tracker)
	if err != nil {
		t.Fatal(err)
	}
	stopDone := make(chan struct{})
	sys.SetLLM(&mocktest.MockLLM{
		Responses: []string{"should not run"},
		Subagent: func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
			close(stopDone)
			return core.SubagentResult{Text: "stopped"}, nil
		},
	})
	reg2 := NewRegistry()
	reg2.Register(stopAgent)
	reg2.Register(&AddressedBehavior{CmdRegistry: cmdReg})

	ctx2 := mocktest.NewMockContext().WithSystem(sys).WithAddressed(true).WithArgs("!stop", "now").WithSource("alice")
	ev2 := &girc.Event{Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{"#test", "soulshack: !stop now"}}
	if !reg2.Process(ctx2, ev2) {
		t.Fatal("Process returned false for non-fallthrough agent")
	}
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("stopAgent did not run")
	}
	if ctx2.ReplyCount() != 0 {
		t.Fatalf("AddressedBehavior ran despite Fallthrough=false: %q", ctx2.AllReplies())
	}

	// Drain tracker cleanly.
	deadline := time.Now().Add(2 * time.Second)
	for len(tracker.List()) > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
}

func TestAgentBehaviorExecutionWiringUnprivilegedAndZeroToolsDefault(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	tracker := subagents.NewTracker()
	sys.SetAgents(tracker)
	sys.ToolRegistry.Register(&tools.Func{Name: "web__fetch", Desc: "fetch"})

	var sawAdmin bool
	var gotSpec core.SubagentSpec
	sys.SetLLM(&mocktest.MockLLM{
		Subagent: func(ctx context.Context, spec core.SubagentSpec) (core.SubagentResult, error) {
			if chat, ok := core.ChatFromContext(ctx); ok {
				sawAdmin = chat.IsAdmin()
			}
			gotSpec = spec
			return core.SubagentResult{Text: "concise summary"}, nil
		},
	})

	ab, err := NewAgentBehavior(config.AgentConfig{
		Name:            "summarizer",
		Model:           "anthropic/claude-haiku-4-5",
		Prompt:          "Summarize in one line.",
		ThinkingEffort:  "low",
		MaxTokens:       512,
		Temperature:     float32Ptr(0.2),
		TopP:            float64Ptr(0.9),
		TopK:            intPtr(32),
		MinP:            float64Ptr(0.05),
		PresencePenalty: float64Ptr(0.5),
		Tools:           nil, // omitted => ZERO tools via RestrictTools=true
		Timeout:         30 * time.Second,
		Memory:          "scratch",
		Reply:           "direct",
		Triggers:        []config.AgentTriggerConfig{{Command: "!sum"}},
	}, tracker)
	if err != nil {
		t.Fatal(err)
	}

	// Triggered by an admin user: agent MUST run unprivileged (IsAdmin == false).
	ctx := mocktest.NewMockContext().WithSystem(sys).WithAdmin(true).WithAddressed(false).WithSource("adminuser")
	ev := &girc.Event{Command: girc.PRIVMSG, Source: &girc.Source{Name: "adminuser"}, Params: []string{"#test", "!sum hello world"}}

	settled(t, ab.execute(ctx, ev))

	if sawAdmin {
		t.Fatal("AgentBehavior ran with admin privileges")
	}
	if !gotSpec.RestrictTools || len(gotSpec.Tools) != 0 {
		t.Fatalf("RestrictTools=%v Tools=%v, want true [] (fail-closed zero tools)", gotSpec.RestrictTools, gotSpec.Tools)
	}
	if gotSpec.Task != "hello world" {
		t.Errorf("Task = %q, want 'hello world'", gotSpec.Task)
	}
	if gotSpec.Label != "summarizer" {
		t.Errorf("Label = %q, want summarizer", gotSpec.Label)
	}
	if gotSpec.Model != "anthropic/claude-haiku-4-5" || gotSpec.Prompt != "Summarize in one line." || gotSpec.ThinkingEffort != "low" || gotSpec.MaxTokens != 512 {
		t.Errorf("unexpected spec fields: %+v", gotSpec)
	}
	if gotSpec.Temperature == nil || *gotSpec.Temperature != 0.2 {
		t.Errorf("Temperature = %v, want 0.2", gotSpec.Temperature)
	}
	if gotSpec.TopP == nil || *gotSpec.TopP != 0.9 {
		t.Errorf("TopP = %v, want 0.9", gotSpec.TopP)
	}
	if gotSpec.TopK == nil || *gotSpec.TopK != 32 {
		t.Errorf("TopK = %v, want 32", gotSpec.TopK)
	}
	if gotSpec.MinP == nil || *gotSpec.MinP != 0.05 {
		t.Errorf("MinP = %v, want 0.05", gotSpec.MinP)
	}
	if gotSpec.PresencePenalty == nil || *gotSpec.PresencePenalty != 0.5 {
		t.Errorf("PresencePenalty = %v, want 0.5", gotSpec.PresencePenalty)
	}
	if gotSpec.Timeout != 30*time.Second {
		t.Errorf("Timeout = %v, want 30s", gotSpec.Timeout)
	}
	if actions := ctx.AllActions(); len(actions) != 0 {
		t.Errorf("triggered agent emitted Announce actions: %q", actions)
	}
	if replies := ctx.AllReplies(); len(replies) != 1 || replies[0] != "concise summary" {
		t.Errorf("direct replies = %q, want [concise summary]", replies)
	}
}

func TestAgentBehaviorSemaphoreRateLimitAndReleaseOnLaunchError(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Bot.SubagentMax = 10
		c.Bot.SubagentMaxPerChat = 10
	})
	tracker := subagents.NewTracker()
	sys.SetAgents(tracker)

	var started, active, maxSeen atomic.Int32
	release := make(chan struct{})
	sys.SetLLM(&mocktest.MockLLM{
		Subagent: func(ctx context.Context, _ core.SubagentSpec) (core.SubagentResult, error) {
			cur := active.Add(1)
			for {
				prev := maxSeen.Load()
				if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
					break
				}
			}
			started.Add(1)
			select {
			case <-release:
			case <-ctx.Done():
			}
			active.Add(-1)
			return core.SubagentResult{Text: "done"}, nil
		},
	})

	now := time.Now()
	ab, err := NewAgentBehavior(config.AgentConfig{
		Name:          "bounded",
		MaxConcurrent: 2,
		RateBurst:     4,
		RateInterval:  10 * time.Second,
		Reply:         "silent",
		Triggers:      []config.AgentTriggerConfig{{Match: "^go$"}},
	}, tracker)
	if err != nil {
		t.Fatal(err)
	}
	ab.now = func() time.Time { return now }

	ctx := mocktest.NewMockContext().WithSystem(sys).WithAddressed(false)
	ev := &girc.Event{Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{"#test", "go"}}

	// Launch 5 simultaneously: at most 2 run concurrently, excess dropped.
	dones := make([]<-chan struct{}, 5)
	for i := range dones {
		dones[i] = ab.execute(ctx, ev)
	}
	deadline := time.Now().Add(2 * time.Second)
	for started.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	close(release)
	for _, d := range dones {
		settled(t, d)
	}

	if got := maxSeen.Load(); got > 2 {
		t.Fatalf("max concurrent = %d, want <= 2", got)
	}
	if got := started.Load(); got != 2 {
		t.Fatalf("started = %d, want 2", got)
	}

	// Token bucket: burst 4, 2 used -> 2 remaining, 3rd rate-limited.
	var started2 atomic.Int32
	sys.SetLLM(&mocktest.MockLLM{
		Subagent: func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
			started2.Add(1)
			return core.SubagentResult{Text: "ok"}, nil
		},
	})
	for range 3 {
		settled(t, ab.execute(ctx, ev))
	}
	if got := started2.Load(); got != 2 {
		t.Fatalf("burst remainder started %d, want 2", got)
	}

	// Advance clock by RateInterval to refill 1 token.
	now = now.Add(10 * time.Second)
	settled(t, ab.execute(ctx, ev))
	if got := started2.Load(); got != 3 {
		t.Fatalf("after refill started %d, want 3", got)
	}

	// Semaphore must release cleanly even when Launch fails synchronously (unloaded tool!).
	abFail, err := NewAgentBehavior(config.AgentConfig{
		Name:          "missing-tool",
		Tools:         []string{"missing__tool"},
		MaxConcurrent: 1,
		RateBurst:     5,
		RateInterval:  time.Second,
		Reply:         "silent",
		Triggers:      []config.AgentTriggerConfig{{Match: "^go$"}},
	}, tracker)
	if err != nil {
		t.Fatal(err)
	}
	settled(t, abFail.execute(ctx, ev))
	leakedActive := abFail.limiter.Active()
	if leakedActive != 0 {
		t.Fatalf("semaphore leaked after synchronous Launch error: active=%d", leakedActive)
	}
	// Once the missing tool is registered, the single semaphore slot is immediately usable!
	sys.ToolRegistry.Register(&tools.Func{Name: "missing__tool", Desc: "loaded"})
	var ranAfterFix atomic.Bool
	sys.SetLLM(&mocktest.MockLLM{
		Subagent: func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
			ranAfterFix.Store(true)
			return core.SubagentResult{Text: "ok"}, nil
		},
	})
	settled(t, abFail.execute(ctx, ev))
	if !ranAfterFix.Load() {
		t.Fatal("agent failed to acquire slot after prior Launch failure")
	}
}

func TestAgentBehaviorConcurrentRaceFreeMatchingAndCancelSession(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Bot.SubagentMax = 20
		c.Bot.SubagentMaxPerChat = 20
	})
	tracker := subagents.NewTracker()
	sys.SetAgents(tracker)

	sys.SetLLM(&mocktest.MockLLM{
		Subagent: func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
			return core.SubagentResult{Text: "ok"}, nil
		},
	})

	ab, err := NewAgentBehavior(config.AgentConfig{
		Name:          "racer",
		MaxConcurrent: 8,
		RateBurst:     100,
		RateInterval:  time.Millisecond,
		Reply:         "silent",
		Triggers: []config.AgentTriggerConfig{
			{Command: "!fast", Fallthrough: true},
			{Match: "slow", Fallthrough: false},
		},
	}, tracker)
	if err != nil {
		t.Fatal(err)
	}

	ctx := mocktest.NewMockContext().WithSystem(sys).WithAddressed(false).WithSource("alice")
	evFast := &girc.Event{Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{"#test", "!fast work"}}
	evSlow := &girc.Event{Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{"#test", "slow work"}}
	evMiss := &girc.Event{Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{"#test", "unrelated"}}

	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			switch i % 3 {
			case 0:
				if !ab.Check(ctx, evFast) || !ab.ShouldFallthrough(ctx, evFast) {
					t.Errorf("evFast match/fallthrough mismatch")
				}
				settled(t, ab.execute(ctx, evFast))
			case 1:
				if !ab.Check(ctx, evSlow) || ab.ShouldFallthrough(ctx, evSlow) {
					t.Errorf("evSlow match/fallthrough mismatch")
				}
				settled(t, ab.execute(ctx, evSlow))
			default:
				if ab.Check(ctx, evMiss) || ab.ShouldFallthrough(ctx, evMiss) {
					t.Errorf("evMiss unexpectedly matched")
				}
			}
		}(i)
	}
	wg.Wait()

	// Verify /clear (tracker.CancelSession) cancels an active triggered agent and releases its semaphore.
	started := make(chan struct{})
	sys.SetLLM(&mocktest.MockLLM{
		Subagent: func(runCtx context.Context, _ core.SubagentSpec) (core.SubagentResult, error) {
			close(started)
			<-runCtx.Done()
			return core.SubagentResult{}, runCtx.Err()
		},
	})
	done := ab.execute(ctx, evFast)
	<-started
	if n := tracker.CancelSession(ctx.GetConversationKey()); n != 1 {
		t.Fatalf("CancelSession canceled %d agents, want 1", n)
	}
	settled(t, done)
	activeAfterCancel := ab.limiter.Active()
	if activeAfterCancel != 0 {
		t.Fatalf("semaphore active = %d after CancelSession, want 0", activeAfterCancel)
	}
}

func settled(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the observation never finished")
	}
}

func TestAgentBehaviorErrNoMatchingToolsExplicitReplyAndNoTokenBurn(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	tracker := subagents.NewTracker()
	sys.SetAgents(tracker)

	now := time.Unix(1000, 0)
	ab, err := NewAgentBehavior(config.AgentConfig{
		Name:          "checker",
		Tools:         []string{"missing__tool"},
		MaxConcurrent: 1,
		RateBurst:     2,
		RateInterval:  10 * time.Minute,
		Reply:         "direct",
		Triggers: []config.AgentTriggerConfig{
			{Command: "!check"},
			{Match: "^ping$"},
		},
	}, tracker)
	if err != nil {
		t.Fatal(err)
	}
	ab.now = func() time.Time { return now }

	// Explicit trigger fails > RateBurst times: every attempt must report the missing
	// tools message (never degrading to "busy" from burned tokens).
	explicitEv := &girc.Event{Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{"#test", "!check status"}}
	for i := range 3 {
		ctx := mocktest.NewMockContext().WithSystem(sys).WithAddressed(false)
		settled(t, ab.execute(ctx, explicitEv))
		replies := ctx.AllReplies()
		if len(replies) != 1 || !strings.Contains(replies[0], "tools are not loaded") {
			t.Fatalf("attempt %d replies = %q, want tools-not-loaded notice", i+1, replies)
		}
	}
	if got := ab.limiter.Active(); got != 0 {
		t.Fatalf("active = %d after ErrNoMatchingTools failures, want 0", got)
	}

	// Passive trigger with missing tools stays silent and also does not burn tokens.
	passiveCtx := mocktest.NewMockContext().WithSystem(sys).WithAddressed(false)
	passiveEv := &girc.Event{Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{"#test", "ping"}}
	settled(t, ab.execute(passiveCtx, passiveEv))
	if replies := passiveCtx.AllReplies(); len(replies) != 0 {
		t.Fatalf("passive trigger emitted replies on ErrNoMatchingTools: %q", replies)
	}

	// Once the tool is registered, the full RateBurst of 2 must still be available.
	sys.ToolRegistry.Register(&tools.Func{Name: "missing__tool", Desc: "loaded"})
	var ran atomic.Int32
	sys.SetLLM(&mocktest.MockLLM{
		Subagent: func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
			ran.Add(1)
			return core.SubagentResult{Text: "ok"}, nil
		},
	})
	for range 2 {
		ctx := mocktest.NewMockContext().WithSystem(sys).WithAddressed(false)
		settled(t, ab.execute(ctx, explicitEv))
	}
	if got := ran.Load(); got != 2 {
		t.Fatalf("runs after tool loaded = %d, want full burst of 2", got)
	}
}

func TestAgentBehaviorPMNonFallthroughVsFallthroughPassivity(t *testing.T) {
	runPMCase := func(t *testing.T, fallthroughFlag bool, subagentFn func(context.Context, core.SubagentSpec) (core.SubagentResult, error)) (replies, actions []string) {
		t.Helper()
		sys := mocktest.NewMockSystem(t)
		tracker := subagents.NewTracker()
		sys.SetAgents(tracker)
		sys.SetLLM(&mocktest.MockLLM{Subagent: subagentFn})

		ab, err := NewAgentBehavior(config.AgentConfig{
			Name:  "pm-helper",
			Reply: "relay",
			Triggers: []config.AgentTriggerConfig{
				{Match: "^help", Private: boolPtr(true), Fallthrough: fallthroughFlag},
			},
		}, tracker)
		if err != nil {
			t.Fatal(err)
		}

		ctx := mocktest.NewMockContext().WithSystem(sys).WithPrivate(true).WithAddressed(false).WithSource("alice")
		ev := &girc.Event{Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{"soulshack", "help me"}}
		settled(t, ab.execute(ctx, ev))
		return ctx.AllReplies(), ctx.AllActions()
	}

	t.Run("non-fallthrough PM trigger is explicit and reports errors and empty replies", func(t *testing.T) {
		_, actions := runPMCase(t, false, func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
			return core.SubagentResult{}, errors.New("backend down")
		})
		if len(actions) != 1 || !strings.Contains(actions[0], "failed") {
			t.Fatalf("non-fallthrough PM error actions = %q, want failure notice", actions)
		}

		replies, _ := runPMCase(t, false, func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
			return core.SubagentResult{Text: ""}, nil
		})
		if len(replies) != 1 || !strings.Contains(replies[0], "returned no reply") {
			t.Fatalf("non-fallthrough PM empty replies = %q, want no-reply notice", replies)
		}
	})

	t.Run("fallthrough PM watcher stays passive and silent on errors and empty replies", func(t *testing.T) {
		replies, actions := runPMCase(t, true, func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
			return core.SubagentResult{}, errors.New("backend down")
		})
		if len(replies) != 0 || len(actions) != 0 {
			t.Fatalf("fallthrough PM watcher spoke on error: replies=%q actions=%q", replies, actions)
		}

		replies, actions = runPMCase(t, true, func(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
			return core.SubagentResult{Text: ""}, nil
		})
		if len(replies) != 0 || len(actions) != 0 {
			t.Fatalf("fallthrough PM watcher spoke on empty reply: replies=%q actions=%q", replies, actions)
		}
	})
}
