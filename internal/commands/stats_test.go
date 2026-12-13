package commands

import (
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/messages"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/memory"
	mocktest "pkdindustries/soulshack/internal/testutil"
)

func TestStatsSeparatesProjectedInputFromRetainedHistory(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Server.Channel = "#stats"
	})
	conversation := sys.Conversation(t, "#stats")
	ctx := mocktest.NewMockContext().WithSystem(sys)
	generated := []messages.ChatMessage{{Role: messages.MessageRoleAssistant, Content: "reply"}}
	generated[0].SetTokenUsage(12345, 42)
	_ = conversation.Append([]messages.ChatMessage{{Role: messages.MessageRoleUser, Content: strings.Repeat("old history ", 1000)}})
	_ = conversation.Append(generated)
	conversation.SetUsage(memory.ContextUsage{EstimatedTokens: 800, Budget: 1000, Compacted: true})

	cmd := &StatsCommand{}
	cmd.Execute(ctx)
	for _, want := range []string{"total token input: 12345", "total token output: 42", "last completed input: ~800/1000 tokens (older exchanges compacted)", "stored messages: 2", "idle expiry: after 10m idle"} {
		if !ctx.HasReply(want) {
			t.Errorf("stats missing %q: %v", want, ctx.Replies)
		}
	}

	_ = conversation.Clear()
	cmd.Execute(ctx)
	if !strings.Contains(ctx.LastReply(), "last completed input: no completed request") {
		t.Fatalf("clear left stale projection: %s", ctx.LastReply())
	}
	if !strings.Contains(ctx.LastReply(), "stored messages: 0") {
		t.Fatalf("clear left stored messages: %s", ctx.LastReply())
	}
}

func TestStatsExcludesInternalCompactionMarkersAndNotesCompactedRestart(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Server.Channel = "#stats-compacted"
	})
	conversation := sys.Conversation(t, "#stats-compacted")
	ctx := mocktest.NewMockContext().WithSystem(sys)

	if err := conversation.Append([]messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "(nick:alice) hi"},
		messages.Compaction{Summary: "older summary"}.Message(),
		{Role: messages.MessageRoleAssistant, Content: "hello"},
	}); err != nil {
		t.Fatal(err)
	}

	// No Usage recorded yet (as right after restart).
	(&StatsCommand{}).Execute(ctx)
	reply := ctx.LastReply()
	for _, want := range []string{
		"last completed input: no completed request (older exchanges compacted)",
		"stored messages: 2 (user: 1, assistant: 1, tool: 0)",
	} {
		if !strings.Contains(reply, want) {
			t.Errorf("stats reply %q missing %q", reply, want)
		}
	}
}

func TestStats_StatelessDoesNotAllocateOrBlockBehindActiveTurn(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	cmd := &StatsCommand{}

	// 1. Inspecting a fresh conversation does NOT allocate a session.
	fresh := mocktest.NewMockContext().WithSystem(sys).WithPrivate(true).WithSource("freshuser")
	cmd.Execute(fresh)
	if !strings.Contains(fresh.LastReply(), "stored messages: 0") {
		t.Fatalf("fresh /stats reply = %q", fresh.LastReply())
	}
	if keys := sys.Memory.Keys(); len(keys) != 0 {
		t.Fatalf("/stats allocated conversation keys: %v", keys)
	}

	// 2. While a turn holds #test's queue, /stats returns immediately without blocking.
	holder := mocktest.NewMockContext().WithSystem(sys)
	_ = core.WithConversation(holder, "busy", func(turn *core.Turn) {
		_ = turn.Conversation.Append([]messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "(nick:alice) busy"}})
		reader := mocktest.NewMockContext().WithSystem(sys)
		cmd.Execute(reader)
		if !strings.Contains(reader.LastReply(), "stored messages: 1") {
			t.Fatalf("stateless /stats while busy reply = %q", reader.LastReply())
		}
	}, nil)

	// 3. TTL == 0 reports idle expiry: off.
	mocktest.SetConfig(t, sys, func(c *config.Configuration) { c.Session.TTL = 0 })
	sys.Memory.SetTTL(0)
	cmd.Execute(fresh)
	if !strings.Contains(fresh.LastReply(), "idle expiry: off") {
		t.Fatalf("/stats with TTL 0 = %q, want idle expiry: off", fresh.LastReply())
	}
}

func TestStats_ExpiredConversationDoesNotResurrectStaleUsage(t *testing.T) {
	mem, err := memory.New(memory.Config{
		Budget: 1000,
		TTL:    10 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mem.Close)

	sys := mocktest.NewMockSystem(t)
	sys.Memory = mem
	ctx := mocktest.NewMockContext().WithSystem(sys)

	// Seed conversation and record usage before TTL expiry.
	_ = core.WithConversation(ctx, "seed", func(turn *core.Turn) {
		_ = turn.Conversation.Append([]messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "(nick:alice) hi"}})
		turn.Conversation.SetUsage(memory.ContextUsage{EstimatedTokens: 650, Budget: 1000})
	}, nil)

	cmd := &StatsCommand{}
	cmd.Execute(ctx)
	if !strings.Contains(ctx.LastReply(), "last completed input: ~650/1000 tokens") {
		t.Fatalf("pre-expiry /stats reply = %q", ctx.LastReply())
	}

	// Leave it idle past the TTL without running the background expiry sweep.
	mem.SetTTL(time.Nanosecond)
	time.Sleep(5 * time.Millisecond)
	expiredCtx := mocktest.NewMockContext().WithSystem(sys)
	cmd.Execute(expiredCtx)
	reply := expiredCtx.LastReply()
	if !strings.Contains(reply, "last completed input: no completed request") {
		t.Fatalf("expired /stats resurrected stale usage: %q", reply)
	}
	if !strings.Contains(reply, "stored messages: 0") {
		t.Fatalf("expired /stats reported non-zero messages: %q", reply)
	}
}
