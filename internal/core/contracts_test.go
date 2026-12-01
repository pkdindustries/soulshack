package core_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
		if calls == 2 {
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

func TestLoadToolSpecRoutesMultiServerMCPSpecs(t *testing.T) {
	reg := tools.NewToolRegistry([]tools.Tool{}, tools.WithUnsafeNoSandbox())
	t.Cleanup(func() { _ = reg.Close() })

	// Native tools route through LoadToolAuto.
	reg.RegisterNative("demo__ping", func() tools.Tool {
		return &tools.Func{Name: "demo__ping", Desc: "ping"}
	})
	res, err := core.LoadToolSpec(reg, "demo__ping")
	if err != nil {
		t.Fatalf("LoadToolSpec(native) failed: %v", err)
	}
	if res.Type != "native" {
		t.Fatalf("LoadToolSpec(native) Type = %q, want native", res.Type)
	}

	// Multi-server MCP specs (path.json#servername) must route through LoadMCPServer
	// rather than LoadToolAuto (which would look for a literal file named "mcp.json#missing").
	mcpJSON := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(mcpJSON, []byte(`{"mcpServers":{"alpha":{"command":"false"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = core.LoadToolSpec(reg, mcpJSON+"#missing")
	if err == nil {
		t.Fatal("expected error for unknown server name in multi-server MCP spec")
	}
	if strings.Contains(err.Error(), "file not found") {
		t.Fatalf("LoadToolSpec routed #servername through LoadToolAuto instead of LoadMCPServer: %v", err)
	}
}

func TestAddToolWithStoreRollbackRestoresNonMCPAndDropsMCP(t *testing.T) {
	t.Run("restores replaced non-MCP tool on budget rejection", func(t *testing.T) {
		reg := tools.NewToolRegistry([]tools.Tool{}, tools.WithUnsafeNoSandbox())
		t.Cleanup(func() { _ = reg.Close() })
		store := config.NewStore(testutil.DefaultTestConfig())
		var toolMu sync.Mutex

		orig := &tools.Func{Name: "demo__tool", Desc: "v1"}
		reg.Register(orig)
		reg.RegisterNative("demo__tool", func() tools.Tool {
			return &tools.Func{Name: "demo__tool", Desc: "v2"}
		})

		checks := 0
		check := func(*config.Configuration, *tools.ToolRegistry) error {
			checks++
			if checks == 1 {
				return nil // trial passes
			}
			return errors.New("budget shrank concurrently")
		}

		_, err := core.AddToolWithStore(&toolMu, reg, store, "demo__tool", check)
		if !errors.Is(err, core.ErrToolBudgetRejected) {
			t.Fatalf("AddToolWithStore err = %v, want ErrToolBudgetRejected", err)
		}
		got, ok := reg.Get("demo__tool")
		if !ok {
			t.Fatal("replaced non-MCP tool was deleted instead of restored on rollback")
		}
		if got != orig {
			t.Fatalf("restored tool = %v (%s), want original v1", got, got.GetSchema().Description())
		}
		if slices.Contains(store.Snapshot().Bot.Tools, "demo__tool") {
			t.Fatalf("rejected spec was recorded in Bot.Tools: %v", store.Snapshot().Bot.Tools)
		}
	})

	t.Run("drops replaced MCP tool instead of restoring dead client", func(t *testing.T) {
		reg := tools.NewToolRegistry([]tools.Tool{}, tools.WithUnsafeNoSandbox())
		t.Cleanup(func() { _ = reg.Close() })
		store := config.NewStore(testutil.DefaultTestConfig())
		var toolMu sync.Mutex

		oldMCP := typedToolStub{
			Func:     &tools.Func{Name: "srv__fetch", Desc: "old mcp"},
			toolType: "mcp",
		}
		reg.Register(oldMCP)
		reg.RegisterNative("srv__fetch", func() tools.Tool {
			return &tools.Func{Name: "srv__fetch", Desc: "new native"}
		})

		checks := 0
		check := func(*config.Configuration, *tools.ToolRegistry) error {
			checks++
			if checks == 1 {
				return nil
			}
			return errors.New("budget shrank concurrently")
		}

		_, err := core.AddToolWithStore(&toolMu, reg, store, "srv__fetch", check)
		if !errors.Is(err, core.ErrToolBudgetRejected) {
			t.Fatalf("AddToolWithStore err = %v, want ErrToolBudgetRejected", err)
		}
		if _, exists := reg.Get("srv__fetch"); exists {
			t.Fatal("replaced MCP tool was re-registered on rollback instead of dropped")
		}
	})
}
