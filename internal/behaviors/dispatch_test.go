package behaviors

import (
	"context"
	"strings"
	"testing"
	"time"

	"pkdindustries/soulshack/internal/commands"
	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/memory"
	mocktest "pkdindustries/soulshack/internal/testutil"
)

func TestStatelessCommandsBypassConversationQueueAndDoNotCreateSessions(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	reg := commands.NewRegistry()
	reg.Register(&commands.VersionCommand{Version: "v1.0.0"})
	reg.Register(&commands.GetCommand{})
	reg.Register(&commands.StatsCommand{})
	reg.Register(&commands.CompletionCommand{})

	// Running /version or /stats on a fresh key must not create a conversation entry in Memory.
	for _, cmd := range []string{"/version", "/stats"} {
		pm := mocktest.NewMockContext().WithSystem(sys).WithSource("stranger").WithPrivate(true).WithArgs(cmd)
		dispatch(pm, "addressed", reg)
		if pm.ReplyCount() != 1 {
			t.Fatalf("%s reply count = %d, want 1", cmd, pm.ReplyCount())
		}
		if keys := sys.Memory.Keys(); len(keys) != 0 {
			t.Fatalf("stateless command %s opened conversation keys: %v", cmd, keys)
		}
	}

	// While a turn holds #test's queue, stateless commands still answer immediately.
	holder := mocktest.NewMockContext().WithSystem(sys)
	_ = core.WithConversation(holder, "busy", func(*core.Turn) {
		ctx := mocktest.NewMockContext().WithSystem(sys).WithArgs("/version")
		dispatch(ctx, "addressed", reg)
		if ctx.LastReply() != "v1.0.0" {
			t.Fatalf("stateless command blocked or failed while busy: %q", ctx.LastReply())
		}
	}, nil)
}

func TestDispatch_AdminOnlyConversationCommandDeniedBeforeQueueingOrAllocating(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	reg := commands.NewRegistry()
	reg.Register(&commands.ClearCommand{})
	reg.Register(&commands.CompletionCommand{})

	// Non-admin calling /clear on a fresh key must be rejected without allocating a session.
	fresh := mocktest.NewMockContext().WithSystem(sys).WithSource("stranger").WithPrivate(true).WithAdmin(false).WithArgs("/clear")
	dispatch(fresh, "addressed", reg)
	if !strings.Contains(fresh.LastReply(), "permission") {
		t.Fatalf("reply = %q, want permission denial", fresh.LastReply())
	}
	if keys := sys.Memory.Keys(); len(keys) != 0 {
		t.Fatalf("rejected admin command allocated conversation sessions: %v", keys)
	}

	// While #test's conversation queue is held by another turn, non-admin /clear still returns immediately.
	holder := mocktest.NewMockContext().WithSystem(sys)
	_ = core.WithConversation(holder, "busy", func(*core.Turn) {
		ctx := mocktest.NewMockContext().WithSystem(sys).WithAdmin(false).WithArgs("/clear")
		dispatch(ctx, "addressed", reg)
		if !strings.Contains(ctx.LastReply(), "permission") {
			t.Fatalf("non-admin /clear while busy reply = %q, want permission denial", ctx.LastReply())
		}
	}, nil)
}

func TestDispatch_WithConversationErrorMapping(t *testing.T) {
	reg := commands.NewRegistry()
	reg.Register(&commands.CompletionCommand{})

	t.Run("deadline_exceeded", func(t *testing.T) {
		sys := mocktest.NewMockSystem(t)
		// Hold the conversation lock so the waiter hits its deadline.
		_ = sys.Conversation(t, "#test")

		timedCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		ctx := mocktest.NewMockContext().WithSystem(sys).WithContext(timedCtx).WithArgs("hello")
		dispatch(ctx, "addressed", reg)
		if !strings.Contains(ctx.LastReply(), "timed out") {
			t.Fatalf("deadline exceeded reply = %q, want timeout message", ctx.LastReply())
		}
	})

	t.Run("canceled_is_silent", func(t *testing.T) {
		sys := mocktest.NewMockSystem(t)
		_ = sys.Conversation(t, "#test")

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		ctx := mocktest.NewMockContext().WithSystem(sys).WithContext(canceledCtx).WithArgs("hello")
		dispatch(ctx, "addressed", reg)
		if ctx.ReplyCount() != 0 {
			t.Fatalf("canceled turn replied %v, want silent", ctx.AllReplies())
		}
	})

	t.Run("conversation_busy", func(t *testing.T) {
		sys := mocktest.NewMockSystem(t)
		mem, err := memory.New(memory.Config{
			Budget:     100000,
			MaxWaiters: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(mem.Close)
		sys.Memory = mem

		// Hold the active turn.
		_ = sys.Conversation(t, "#test")

		// Occupy the single allowed waiter slot.
		waiterCtx, cancelWaiter := context.WithCancel(context.Background())
		defer cancelWaiter()
		waiterDone := make(chan struct{})
		go func() {
			defer close(waiterDone)
			_ = mem.With(waiterCtx, "#test", func(*memory.Conversation) {})
		}()

		// Wait until the waiter goroutine is queued, using a bounded timeout on each probe
		// so the probe can never deadlock if it races ahead of the waiter goroutine.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			probeCtx, cancelProbe := context.WithTimeout(context.Background(), 20*time.Millisecond)
			ctx := mocktest.NewMockContext().WithSystem(sys).WithContext(probeCtx).WithArgs("hello")
			dispatch(ctx, "addressed", reg)
			cancelProbe()
			if strings.Contains(ctx.LastReply(), "Too many requests queued") {
				cancelWaiter()
				<-waiterDone
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		cancelWaiter()
		<-waiterDone
		t.Fatal("never observed ErrConversationBusy reply")
	})
}
