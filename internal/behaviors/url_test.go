package behaviors

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/lrstanley/girc"

	pollyllm "github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/subagent"

	"pkdindustries/soulshack/internal/commands"
	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/irc"
	"pkdindustries/soulshack/internal/subagents"
	mocktest "pkdindustries/soulshack/internal/testutil"
)

func TestURLBehavior_Check_BasicURL(t *testing.T) {
	behavior := &URLBehavior{}

	tests := []struct {
		name    string
		message string
		want    bool
	}{
		{"http URL", "http://example.com", true},
		{"https URL", "https://example.com/path", true},
		{"https with query", "https://example.com?foo=bar", true},
		{"https with fragment", "https://example.com#section", true},
		{"URL mid-message", "check out https://example.com please", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := mocktest.NewMockContext().
				WithURLWatcher(true).
				WithAddressed(false)

			event := &girc.Event{
				Command: girc.PRIVMSG,
				Params:  []string{"#test", tt.message},
			}

			got := behavior.Check(ctx, event)
			if got != tt.want {
				t.Errorf("URLBehavior.Check(%q) = %v, want %v", tt.message, got, tt.want)
			}
		})
	}
}

func TestURLBehavior_Check_URLWatcherDisabled(t *testing.T) {
	behavior := &URLBehavior{}

	ctx := mocktest.NewMockContext().
		WithURLWatcher(false).
		WithAddressed(false)

	event := &girc.Event{
		Command: girc.PRIVMSG,
		Params:  []string{"#test", "https://example.com"},
	}

	got := behavior.Check(ctx, event)
	if got != false {
		t.Error("expected false when URLWatcher is disabled")
	}
}

func TestURLBehavior_Check_AddressedMessage(t *testing.T) {
	behavior := &URLBehavior{}

	ctx := mocktest.NewMockContext().
		WithURLWatcher(true).
		WithAddressed(true)

	event := &girc.Event{
		Command: girc.PRIVMSG,
		Params:  []string{"#test", "https://example.com"},
	}

	got := behavior.Check(ctx, event)
	if got != false {
		t.Error("expected false when message is addressed to bot")
	}
}

func TestURLBehavior_Check_NoURL(t *testing.T) {
	behavior := &URLBehavior{}

	tests := []struct {
		name    string
		message string
	}{
		{"plain text", "hello world"},
		{"empty message", ""},
		{"URL-like text", "example.com/path"},
		{"ftp URL", "ftp://files.example.com"},
		{"malformed", "http:/missing-slash.com"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := mocktest.NewMockContext().
				WithURLWatcher(true).
				WithAddressed(false)

			event := &girc.Event{
				Command: girc.PRIVMSG,
				Params:  []string{"#test", tt.message},
			}

			got := behavior.Check(ctx, event)
			if got != false {
				t.Errorf("URLBehavior.Check(%q) = %v, want false", tt.message, got)
			}
		})
	}
}

func TestURLBehavior_Events(t *testing.T) {
	behavior := &URLBehavior{}
	events := behavior.Events()

	if len(events) != 1 || events[0] != girc.PRIVMSG {
		t.Errorf("URLBehavior.Events() = %v, want [%s]", events, girc.PRIVMSG)
	}
}

func TestURLBehavior_Name(t *testing.T) {
	behavior := &URLBehavior{}
	if behavior.Name() != "url" {
		t.Errorf("URLBehavior.Name() = %q, want %q", behavior.Name(), "url")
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

func TestSilentURLUsesTemporaryConversation(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	model := &mocktest.MockLLM{Responses: []string{"silent result"}}
	sys.LLM = model
	ctx := mocktest.NewMockContext().WithSystem(sys).WithAddressed(false)
	mocktest.SetConfig(t, sys, func(c *config.Configuration) { c.Bot.URLWatcherSilent = true })
	core.WithConversation(ctx, "seed", func(turn *core.Turn) {
		turn.Conversation.Append([]messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "channel history"}})
	}, nil)
	behavior := &URLBehavior{}
	settled(t, behavior.execute(ctx, &girc.Event{Command: girc.PRIVMSG, Params: []string{"#test", "https://example.com"}}))
	if model.LastRequest == nil {
		t.Fatal("silent URL did not run")
	}
	for _, msg := range model.LastRequest.Messages {
		if msg.Content == "channel history" {
			t.Fatal("silent URL received channel history")
		}
	}
	if ctx.ReplyCount() != 0 {
		t.Fatalf("silent URL replied: %v", ctx.Replies)
	}
	keys := sys.Memory.Keys()
	if len(keys) != 1 || keys[0] != ctx.GetConversationKey() {
		t.Fatalf("temporary conversation leaked: %v", keys)
	}
	core.WithConversation(ctx, "verify", func(turn *core.Turn) {
		history := turn.Conversation.Messages()
		if len(history) != 1 || history[0].Content != "channel history" {
			t.Fatalf("silent URL changed channel history: %v", history)
		}
	}, nil)
}

func TestURLObservationCannotDelegate(t *testing.T) {
	for _, silent := range []bool{true, false} {
		sys := mocktest.NewMockSystem(t)
		model := &mocktest.MockLLM{Responses: []string{"that link is about birds"}}
		sys.LLM = model
		subagents.Register(sys.ToolRegistry, subagents.NewTracker())
		ctx := mocktest.NewMockContext().WithSystem(sys).WithAddressed(false)
		mocktest.SetConfig(t, sys, func(c *config.Configuration) { c.Bot.URLWatcherSilent = silent })

		behavior := &URLBehavior{}
		settled(t, behavior.execute(ctx, &girc.Event{Command: girc.PRIVMSG, Params: []string{"#test", "https://example.com"}}))

		if model.LastRequest == nil {
			t.Fatalf("silent=%v: the observation did not run", silent)
		}
		for _, tool := range model.LastRequest.Tools {
			if tool.GetName() == subagent.ToolName {
				t.Fatalf("silent=%v: a URL observation was offered the spawning tool", silent)
			}
		}
	}
}

func TestSilentURLWithholdsChannelWriteTools(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	model := &mocktest.MockLLM{Responses: []string{"observed"}}
	sys.LLM = model
	irc.RegisterIRCTools(sys.ToolRegistry)
	for _, name := range []string{"irc__action", "irc__op", "irc__kick", "irc__names"} {
		if _, err := sys.ToolRegistry.LoadToolAuto(name); err != nil {
			t.Fatalf("LoadToolAuto(%s): %v", name, err)
		}
	}
	ctx := mocktest.NewMockContext().WithSystem(sys).WithAddressed(false)
	mocktest.SetConfig(t, sys, func(c *config.Configuration) { c.Bot.URLWatcherSilent = true })

	settled(t, (&URLBehavior{}).execute(ctx, &girc.Event{Command: girc.PRIVMSG, Params: []string{"#test", "https://example.com"}}))

	if model.LastRequest == nil {
		t.Fatal("silent URL did not run")
	}
	offered := make(map[string]bool)
	for _, tool := range model.LastRequest.Tools {
		offered[tool.GetName()] = true
	}
	for _, withheld := range []string{"irc__action", "irc__op", "irc__kick"} {
		if offered[withheld] {
			t.Errorf("silent URL observation was offered channel-acting tool %s", withheld)
		}
	}
	if !offered["irc__names"] {
		t.Errorf("silent URL observation should still be offered read-only tool irc__names")
	}
}

func TestSilentURLDoesNotBlockChannelTurns(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	reading := make(chan struct{})
	release := make(chan struct{})
	sys.LLM = &blockingLLM{reading: reading, release: release}
	mocktest.SetConfig(t, sys, func(c *config.Configuration) { c.Bot.URLWatcherSilent = true })

	ctx := mocktest.NewMockContext().WithSystem(sys).WithAddressed(false)
	done := (&URLBehavior{}).execute(ctx, &girc.Event{Command: girc.PRIVMSG, Params: []string{"#test", "https://example.com"}})
	<-reading

	ran := false
	core.WithConversation(ctx, "chat", func(*core.Turn) {
		ran = true
	}, func(err error) { t.Fatalf("channel turn blocked behind silent URL observation: %v", err) })
	if !ran {
		t.Fatal("channel turn did not run")
	}

	close(release)
	settled(t, done)
}

func TestNonSilentURLRetainsChannelContext(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	model := &mocktest.MockLLM{Responses: []string{"article summary"}}
	sys.LLM = model
	ctx := mocktest.NewMockContext().WithSystem(sys).WithAddressed(false)

	settled(t, (&URLBehavior{}).execute(ctx, &girc.Event{Command: girc.PRIVMSG, Params: []string{"#test", "https://example.com/post"}}))

	core.WithConversation(ctx, "verify", func(turn *core.Turn) {
		history := turn.Conversation.Messages()
		if len(history) == 0 {
			t.Fatal("non-silent URL observation was not recorded in channel history")
		}
	}, nil)
}

func TestURLObservationDoesNotHoldTheHandler(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	reading := make(chan struct{})
	release := make(chan struct{})
	sys.LLM = &blockingLLM{reading: reading, release: release}
	ctx := mocktest.NewMockContext().WithSystem(sys).WithAddressed(false)

	behavior := &URLBehavior{}
	done := behavior.execute(ctx, &girc.Event{Command: girc.PRIVMSG, Params: []string{"#test", "https://example.com"}})

	<-reading
	select {
	case <-done:
		t.Fatal("the observation finished before the model did")
	default:
	}
	close(release)
	settled(t, done)
}

type blockingLLM struct {
	mocktest.MockLLM
	reading, release chan struct{}
}

func (b *blockingLLM) ChatCompletionStream(turn *core.Turn, req *pollyllm.CompletionRequest) core.CompletionStream {
	out := make(chan string)
	done := make(chan error, 1)
	go func() {
		defer close(done)
		defer close(out)
		close(b.reading)
		<-b.release
		done <- nil
	}()
	return core.CompletionStream{Chunks: out, Done: done}
}

func TestURLBehavior_IgnoresPrivateMessages(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Bot.URLWatcher = true
	})

	cmdReg := commands.NewRegistry()
	cmdReg.Register(&commands.CompletionCommand{})

	reg := NewRegistry()
	// URLBehavior registered BEFORE AddressedBehavior, matching bot/run.go.
	reg.Register(&URLBehavior{})
	reg.Register(&AddressedBehavior{CmdRegistry: cmdReg})

	pm := mocktest.NewMockContext().
		WithSystem(sys).
		WithPrivate(true).
		WithAddressed(false).
		WithArgs("https://example.com/private")
	ev := &girc.Event{
		Command: girc.PRIVMSG,
		Source:  &girc.Source{Name: "alice"},
		Params:  []string{"soulshack", "https://example.com/private"},
	}

	if (&URLBehavior{}).Check(pm, ev) {
		t.Fatal("URLBehavior.Check returned true for a private message")
	}
	if !reg.Process(pm, ev) {
		t.Fatal("expected AddressedBehavior to handle PM URL")
	}
	if pm.ReplyCount() != 1 {
		t.Fatalf("expected direct PM completion reply, got %v", pm.AllReplies())
	}
}

type adminInspectingLLM struct {
	mocktest.MockLLM
	mu       sync.Mutex
	sawAdmin []bool
}

func (a *adminInspectingLLM) ChatCompletionStream(turn *core.Turn, req *pollyllm.CompletionRequest) core.CompletionStream {
	a.mu.Lock()
	a.sawAdmin = append(a.sawAdmin, turn.IsAdmin())
	a.mu.Unlock()
	return a.MockLLM.ChatCompletionStream(turn, req)
}

func TestURLBehavior_UsesUnprivilegedBackground(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	inspector := &adminInspectingLLM{MockLLM: mocktest.MockLLM{Responses: []string{"summary"}}}
	sys.LLM = inspector

	ctx := mocktest.NewMockContext().WithSystem(sys).WithAdmin(true).WithAddressed(false)
	settled(t, (&URLBehavior{}).execute(ctx, &girc.Event{Command: girc.PRIVMSG, Params: []string{"#test", "https://example.com"}}))

	inspector.mu.Lock()
	defer inspector.mu.Unlock()
	if len(inspector.sawAdmin) != 1 {
		t.Fatalf("expected 1 LLM call, got %d", len(inspector.sawAdmin))
	}
	if inspector.sawAdmin[0] {
		t.Fatal("URLBehavior background turn retained admin privileges")
	}
}

type barrierLLM struct {
	started atomic.Int32
	active  atomic.Int32
	maxSeen atomic.Int32
	release chan struct{}
}

func (b *barrierLLM) RunSubagent(context.Context, core.SubagentSpec) (core.SubagentResult, error) {
	return core.SubagentResult{}, nil
}

func (b *barrierLLM) ChatCompletionStream(turn *core.Turn, req *pollyllm.CompletionRequest) core.CompletionStream {
	out := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		defer close(done)
		defer close(out)
		cur := b.active.Add(1)
		for {
			prev := b.maxSeen.Load()
			if cur <= prev || b.maxSeen.CompareAndSwap(prev, cur) {
				break
			}
		}
		b.started.Add(1)
		select {
		case <-b.release:
		case <-turn.Done():
		}
		b.active.Add(-1)
		done <- nil
	}()
	return core.CompletionStream{Chunks: out, Done: done}
}

func TestURLBehavior_BoundedConcurrencyAndRateLimit(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Bot.URLWatcherSilent = true
	})

	llmStub := &barrierLLM{release: make(chan struct{})}
	sys.LLM = llmStub

	now := time.Now()
	b := &URLBehavior{
		MaxConcurrent: 2,
		RateBurst:     4,
		RateInterval:  10 * time.Second,
		now:           func() time.Time { return now },
	}

	ctx := mocktest.NewMockContext().WithSystem(sys).WithAddressed(false)
	ev := &girc.Event{Command: girc.PRIVMSG, Params: []string{"#test", "https://example.com"}}

	// Launch 5 simultaneous URLs; at most 2 should run concurrently and the rest dropped.
	dones := make([]<-chan struct{}, 5)
	for i := range dones {
		dones[i] = b.execute(ctx, ev)
	}

	deadline := time.Now().Add(2 * time.Second)
	for llmStub.started.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	close(llmStub.release)
	for _, d := range dones {
		settled(t, d)
	}

	if got := llmStub.maxSeen.Load(); got > 2 {
		t.Fatalf("max concurrent URL workers = %d, want <= 2", got)
	}
	if got := llmStub.started.Load(); got != 2 {
		t.Fatalf("started URL workers = %d, want 2 (excess dropped)", got)
	}

	// Token bucket had burst 4, 2 used above -> 2 remaining, then 3rd is rate-limited.
	llmStub2 := &barrierLLM{release: make(chan struct{})}
	close(llmStub2.release)
	sys.SetLLM(llmStub2)
	for range 3 {
		settled(t, b.execute(ctx, ev))
	}
	if got := llmStub2.started.Load(); got != 2 {
		t.Fatalf("rate-limited burst started %d, want 2", got)
	}

	// Advancing clock by RateInterval refills 1 token.
	now = now.Add(10 * time.Second)
	settled(t, b.execute(ctx, ev))
	if got := llmStub2.started.Load(); got != 3 {
		t.Fatalf("after refill started %d, want 3", got)
	}
}

func TestURLBehavior_TrackedBySystemGoAndDrainedOnClose(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Bot.URLWatcherSilent = true
	})

	llmStub := &barrierLLM{release: make(chan struct{})}
	sys.LLM = llmStub
	b := &URLBehavior{}
	ctx := mocktest.NewMockContext().WithSystem(sys).WithAddressed(false)
	ev := &girc.Event{Command: girc.PRIVMSG, Params: []string{"#test", "https://example.com"}}

	done := b.execute(ctx, ev)
	deadline := time.Now().Add(2 * time.Second)
	for llmStub.started.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	// Closing the system must cancel and drain the background URL worker cleanly.
	closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := sys.Close(closeCtx); err != nil {
		t.Fatalf("sys.Close failed: %v", err)
	}
	settled(t, done)

	// New executions after Close must not start.
	settled(t, b.execute(ctx, ev))
	if got := llmStub.started.Load(); got != 1 {
		t.Fatalf("URL worker started after sys.Close: count=%d", got)
	}
}
