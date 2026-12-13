package core_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/memory"
	"pkdindustries/soulshack/internal/testutil"
)

type writeToolStub struct {
	*tools.Func
	writes bool
}

func (w writeToolStub) WritesChannel() bool { return w.writes }

func TestTurnValuePreservesTurnAndUnprivileged(t *testing.T) {
	sys := testutil.NewMockSystem(t)
	base := testutil.NewMockContext().WithSystem(sys).WithAdmin(true)

	unpriv := base.WithoutAdmin()
	if !base.IsAdmin() {
		t.Fatal("WithoutAdmin mutated original context")
	}
	if unpriv.IsAdmin() {
		t.Fatal("WithoutAdmin did not strip admin privileges")
	}

	var gotChat core.ChatContextInterface
	core.WithConversation(unpriv, "unpriv-turn", func(turn *core.Turn) {
		derived, cancel := context.WithCancel(turn)
		defer cancel()

		var ok bool
		gotChat, ok = core.ChatFromContext(derived)
		if !ok {
			t.Fatal("ChatFromContext failed on derived Turn context")
		}
		if gotChat != turn {
			t.Fatalf("ChatFromContext unwrapped Turn: got %T, want *core.Turn", gotChat)
		}
		if gotChat.IsAdmin() {
			t.Fatal("Turn lost unprivileged status through ChatFromContext")
		}
	}, func(err error) { t.Fatalf("unexpected error: %v", err) })
}

func TestWithConversationDistinguishesBusyTimeoutAndCancel(t *testing.T) {
	mem, err := memory.New(memory.Config{
		Budget:     100000,
		TTL:        time.Minute * 10,
		MaxWaiters: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mem.Close)

	sys := testutil.NewMockSystem(t)
	sys.Memory.Close()
	sys.Memory = mem

	holder := testutil.NewMockContext().WithSystem(sys)
	inTurn := make(chan struct{})
	release := make(chan struct{})
	holderDone := make(chan struct{})
	go func() {
		defer close(holderDone)
		_ = core.WithConversation(holder, "hold", func(*core.Turn) {
			close(inTurn)
			<-release
		}, nil)
	}()
	<-inTurn

	// Start two waiters against MaxWaiters=1: one deterministically occupies the single
	// waiter slot until canceled, and the other immediately receives ErrConversationBusy.
	waitCtx, waitCancel := context.WithCancel(context.Background())
	type waitRes struct {
		err   error
		cbErr error
	}
	results := make(chan waitRes, 2)
	for _, op := range []string{"wait1", "wait2"} {
		go func(name string) {
			w := testutil.NewMockContext().WithSystem(sys).WithContext(waitCtx)
			var cbErr error
			err := core.WithConversation(w, name, func(*core.Turn) {
				t.Errorf("%s should not have executed", name)
			}, func(e error) { cbErr = e })
			results <- waitRes{err: err, cbErr: cbErr}
		}(op)
	}

	first := <-results
	if !errors.Is(first.err, memory.ErrConversationBusy) || !errors.Is(first.cbErr, memory.ErrConversationBusy) {
		waitCancel()
		t.Fatalf("first waiter result = (%v, %v), want ErrConversationBusy", first.err, first.cbErr)
	}

	// Cancel the queued waiter and verify context.Canceled is returned.
	waitCancel()
	second := <-results
	if !errors.Is(second.err, context.Canceled) || !errors.Is(second.cbErr, context.Canceled) {
		t.Fatalf("second waiter result = (%v, %v), want context.Canceled", second.err, second.cbErr)
	}

	// Timeout waiter verifies context.DeadlineExceeded.
	toCtx, toCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer toCancel()
	var timeoutCbErr error
	toErr := core.WithConversation(
		testutil.NewMockContext().WithSystem(sys).WithContext(toCtx),
		"timeout",
		func(*core.Turn) { t.Fatal("timed-out waiter ran") },
		func(e error) { timeoutCbErr = e },
	)
	if !errors.Is(toErr, context.DeadlineExceeded) || !errors.Is(timeoutCbErr, context.DeadlineExceeded) {
		t.Fatalf("timeout err = (%v, %v), want DeadlineExceeded", toErr, timeoutCbErr)
	}

	close(release)
	<-holderDone
}

func TestInspectConversationAndPeekUsageAreReadOnly(t *testing.T) {
	sys := testutil.NewMockSystem(t)
	ctx := testutil.NewMockContext().WithSystem(sys)

	// Missing conversation returns Exists=false and creates no session.
	snap, err := core.InspectConversation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Exists {
		t.Fatal("expected Exists=false for unopened conversation")
	}
	if keys := sys.Memory.Keys(); len(keys) != 0 {
		t.Fatalf("InspectConversation created sessions: %v", keys)
	}

	// Seed conversation and verify Inspect + Peek work even while another turn holds the lease.
	_ = core.WithConversation(ctx, "seed", func(turn *core.Turn) {
		_ = turn.Conversation.Append([]messages.ChatMessage{
			{Role: messages.MessageRoleUser, Content: "(nick:alice) hi"},
		})
		turn.Conversation.SetUsage(memory.ContextUsage{EstimatedTokens: 420, Budget: 1000})

		snap, err := core.InspectConversation(ctx)
		if err != nil {
			t.Fatalf("InspectConversation failed while turn active: %v", err)
		}
		if !snap.Exists || len(snap.Messages) != 1 {
			t.Fatalf("unexpected snapshot: %+v", snap)
		}
		usage, ok := core.PeekConversationUsage(ctx)
		if !ok || usage.EstimatedTokens != 420 || usage.Budget != 1000 {
			t.Fatalf("unexpected peek usage: %+v, ok=%v", usage, ok)
		}
	}, nil)
}

func TestChannelWriteToolCapabilityHelper(t *testing.T) {
	reg := tools.NewToolRegistry([]tools.Tool{}, tools.WithUnsafeNoSandbox())
	t.Cleanup(func() { _ = reg.Close() })

	reg.Register(writeToolStub{Func: &tools.Func{Name: "irc__kick"}, writes: true})
	reg.Register(writeToolStub{Func: &tools.Func{Name: "irc__op"}, writes: true})
	reg.Register(writeToolStub{Func: &tools.Func{Name: "irc__names"}, writes: false})
	reg.Register(&tools.Func{Name: "search"})

	got := core.ChannelWriteTools(reg)
	want := []string{"irc__kick", "irc__op"}
	if !slices.Equal(got, want) {
		t.Fatalf("ChannelWriteTools = %v, want %v", got, want)
	}
}

func TestGlobalLoggerConcurrentAccess(t *testing.T) {
	orig := core.GetLogger()
	t.Cleanup(func() { core.SetLogger(orig) })

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				core.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				if core.GetLogger() == nil {
					t.Error("GetLogger returned nil")
				}
			}
		}()
	}
	wg.Wait()
}

func TestAddAndRemoveToolWithStoreSyncsConfigWithoutBlockingStore(t *testing.T) {
	reg := tools.NewToolRegistry([]tools.Tool{}, tools.WithUnsafeNoSandbox())
	t.Cleanup(func() { _ = reg.Close() })
	store := config.NewStore(testutil.DefaultTestConfig())
	var toolMu sync.Mutex

	entered := make(chan struct{})
	release := make(chan struct{})
	var calls int
	reg.RegisterNative("demo__ping", func() tools.Tool {
		calls++
		if calls == 1 {
			close(entered)
			<-release
		}
		return &tools.Func{Name: "demo__ping", Desc: "ping"}
	})

	done := make(chan error, 1)
	go func() {
		_, err := core.AddToolWithStore(&toolMu, reg, store, "demo__ping", nil)
		done <- err
	}()
	<-entered

	// Unrelated Store.Update must NOT block behind live tool loading!
	updated := make(chan error, 1)
	go func() {
		updated <- store.Update(func(c *config.Configuration) error {
			c.Bot.Prompt = "updated while loading"
			return nil
		})
	}()
	select {
	case err := <-updated:
		if err != nil {
			t.Fatalf("unrelated Store.Update failed: %v", err)
		}
	case <-time.After(250 * time.Millisecond):
		t.Fatal("Store.Update blocked behind AddToolWithStore I/O")
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("AddToolWithStore failed: %v", err)
	}
	if !slices.Contains(store.Snapshot().Bot.Tools, "demo__ping") {
		t.Fatalf("Bot.Tools missing added spec: %v", store.Snapshot().Bot.Tools)
	}

	removed, _, _ := core.RemoveToolWithStore(&toolMu, reg, store, "demo__ping")
	if !slices.Equal(removed, []string{"demo__ping"}) {
		t.Fatalf("removed = %v, want [demo__ping]", removed)
	}
	if slices.Contains(store.Snapshot().Bot.Tools, "demo__ping") {
		t.Fatalf("Bot.Tools still contains removed spec: %v", store.Snapshot().Bot.Tools)
	}
}

func TestSubagentSpecDefaultsAndOverrides(t *testing.T) {
	// Zero-value compatibility for ad-hoc callers.
	adhoc := core.SubagentSpec{
		Task:  "lookup",
		Label: "research",
	}
	if adhoc.RestrictTools || adhoc.Model != "" || adhoc.Prompt != "" || adhoc.ThinkingEffort != "" || adhoc.MaxTokens != 0 || adhoc.Temperature != nil || adhoc.Timeout != 0 || len(adhoc.History) != 0 {
		t.Fatalf("unexpected non-zero ad-hoc defaults: %+v", adhoc)
	}

	temp := float32(0.0)
	configured := core.SubagentSpec{
		Task:           "summarize url",
		Label:          "url-watcher",
		Model:          "anthropic/claude-haiku-4-5",
		Prompt:         "be concise",
		ThinkingEffort: "low",
		MaxTokens:      512,
		Temperature:    &temp,
		Tools:          []string{"web__fetch"},
		RestrictTools:  true,
		Timeout:        30 * time.Second,
		History: []messages.ChatMessage{
			{Role: messages.MessageRoleUser, Content: "(nick:alice) check this"},
		},
	}
	if !configured.RestrictTools || configured.Temperature == nil || *configured.Temperature != 0.0 || len(configured.History) != 1 || configured.Timeout != 30*time.Second {
		t.Fatalf("unexpected configured SubagentSpec: %+v", configured)
	}
}

type typedToolStub struct {
	*tools.Func
	toolType string
}

func (s typedToolStub) GetType() string { return s.toolType }

func TestAddToolWithStoreBudgetRejectionPreservesExistingTools(t *testing.T) {
	for _, tc := range []struct {
		name     string
		toolName string
		existing tools.Tool
	}{
		{
			name:     "preserves existing non-MCP tool",
			toolName: "demo__tool",
			existing: &tools.Func{Name: "demo__tool", Desc: "v1"},
		},
		{
			name:     "preserves existing MCP tool without retiring it",
			toolName: "srv__fetch",
			existing: typedToolStub{Func: &tools.Func{Name: "srv__fetch", Desc: "old mcp"}, toolType: "mcp"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := tools.NewToolRegistry([]tools.Tool{}, tools.WithUnsafeNoSandbox())
			t.Cleanup(func() { _ = reg.Close() })
			store := config.NewStore(testutil.DefaultTestConfig())
			var toolMu sync.Mutex

			reg.Register(tc.existing)
			reg.RegisterNative(tc.toolName, func() tools.Tool {
				return &tools.Func{Name: tc.toolName, Desc: "v2"}
			})

			checks := 0
			check := func(_ *config.Configuration, preview *tools.ToolRegistry) error {
				checks++
				if got, ok := preview.Get(tc.toolName); !ok || got.GetSchema().Description() != "v2" {
					t.Fatalf("preview did not contain staged v2 tool: ok=%v got=%v", ok, got)
				}
				return errors.New("budget exceeded")
			}

			_, err := core.AddToolWithStore(&toolMu, reg, store, tc.toolName, check)
			if !errors.Is(err, core.ErrToolBudgetRejected) {
				t.Fatalf("AddToolWithStore err = %v, want ErrToolBudgetRejected", err)
			}
			if checks != 1 {
				t.Fatalf("expected single staged check, got %d", checks)
			}
			got, ok := reg.Get(tc.toolName)
			if !ok {
				t.Fatalf("existing tool %s was removed on rejected load", tc.toolName)
			}
			if got != tc.existing {
				t.Fatalf("live tool = %v, want original %v untouched", got, tc.existing)
			}
			if slices.Contains(store.Snapshot().Bot.Tools, tc.toolName) {
				t.Fatalf("rejected spec was recorded in Bot.Tools: %v", store.Snapshot().Bot.Tools)
			}
		})
	}
}
