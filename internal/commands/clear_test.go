package commands

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/subagent"

	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/memory"
	"pkdindustries/soulshack/internal/subagents"
	mocktest "pkdindustries/soulshack/internal/testutil"
)

func TestClearCommand_ClearsConversationAndRequiresAdmin(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	reg := NewRegistry()
	reg.Register(&ClearCommand{})

	conv := sys.Conversation(t, "#test")
	if err := conv.Append([]messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "hello"}}); err != nil {
		t.Fatal(err)
	}
	conv.SetUsage(memory.ContextUsage{EstimatedTokens: 50, Budget: 1000, Compacted: true})

	nonAdmin := mocktest.NewMockContext().WithSystem(sys).WithConversation(conv).WithAdmin(false).WithArgs("/clear")
	reg.Dispatch(nonAdmin.Turn())
	if !strings.Contains(nonAdmin.LastReply(), "permission") {
		t.Fatalf("non-admin reply = %q, want permission denial", nonAdmin.LastReply())
	}
	if conv.Len() != 1 {
		t.Fatalf("non-admin /clear modified history: len=%d", conv.Len())
	}

	admin := mocktest.NewMockContext().WithSystem(sys).WithConversation(conv).WithAdmin(true).WithArgs("/clear")
	reg.Dispatch(admin.Turn())
	if admin.LastReply() != "Conversation cleared." {
		t.Fatalf("admin reply = %q, want %q", admin.LastReply(), "Conversation cleared.")
	}
	if conv.Len() != 0 {
		t.Fatalf("history after /clear = %d, want 0", conv.Len())
	}
	if _, ok := conv.Usage(); ok {
		t.Fatal("usage was not reset after /clear")
	}
}

func TestSetCommand_DoesNotClearConversation(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	conv := sys.Conversation(t, "#test")
	if err := conv.Append([]messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "keep me"}}); err != nil {
		t.Fatal(err)
	}

	ctx := mocktest.NewMockContext().WithSystem(sys).WithConversation(conv).WithAdmin(true).
		WithArgs("/set", "chunkmax", "300")
	(&SetCommand{}).Execute(ctx.Turn())

	if conv.Len() != 1 {
		t.Fatalf("/set cleared conversation history: len=%d, want 1", conv.Len())
	}
}

func TestRegistry_NeedsConversation(t *testing.T) {
	reg := NewRegistry()
	reg.Register(&HelpCommand{registry: reg})
	reg.Register(&VersionCommand{Version: "v1"})
	reg.Register(&GetCommand{})
	reg.Register(&SetCommand{})
	reg.Register(&ToolsCommand{})
	reg.Register(&AdminCommand{})
	reg.Register(&AgentsCommand{})
	reg.Register(&StatsCommand{})
	reg.Register(&ClearCommand{})
	reg.Register(&CompletionCommand{})

	for _, stateless := range []string{"/help", "/version", "/get", "/set", "/tools", "/admins", "/agents", "/stats"} {
		if reg.NeedsConversation(stateless) {
			t.Errorf("%s should not require a conversation turn", stateless)
		}
	}
	for _, stateful := range []string{"/clear", "hello"} {
		if !reg.NeedsConversation(stateful) {
			t.Errorf("%q should require a conversation turn", stateful)
		}
	}
}

type mockSubagentCanceler struct {
	sessions []string
	count    int
}

func (m *mockSubagentCanceler) List() []core.AgentInfo { return nil }

func (m *mockSubagentCanceler) CancelSession(session string) int {
	m.sessions = append(m.sessions, session)
	return m.count
}

func TestClearCommand_CancelsActiveSubagents(t *testing.T) {
	t.Run("explicit_canceler", func(t *testing.T) {
		sys := mocktest.NewMockSystem(t)
		conv := sys.Conversation(t, "#test")
		canceler := &mockSubagentCanceler{count: 2}

		cmd := NewClearCommand()
		cmd.SetSubagentCanceler(canceler)

		ctx := mocktest.NewMockContext().WithSystem(sys).WithConversation(conv).WithAdmin(true).WithArgs("/clear")
		cmd.ExecuteTurn(ctx.Turn())

		if len(canceler.sessions) != 1 || canceler.sessions[0] != "#test" {
			t.Fatalf("CancelSession calls = %v, want [#test]", canceler.sessions)
		}
		if ctx.LastReply() != "Conversation cleared (2 active agents canceled)." {
			t.Fatalf("reply = %q", ctx.LastReply())
		}
	})

	t.Run("system_agents_fallback_canceler", func(t *testing.T) {
		sys := mocktest.NewMockSystem(t)
		canceler := &mockSubagentCanceler{count: 1}
		sys.SetAgents(canceler)
		conv := sys.Conversation(t, "#test")

		cmd := &ClearCommand{}
		ctx := mocktest.NewMockContext().WithSystem(sys).WithConversation(conv).WithAdmin(true).WithArgs("/clear")
		cmd.ExecuteTurn(ctx.Turn())

		if len(canceler.sessions) != 1 || canceler.sessions[0] != "#test" {
			t.Fatalf("CancelSession calls = %v, want [#test]", canceler.sessions)
		}
		if ctx.LastReply() != "Conversation cleared (1 active agent canceled)." {
			t.Fatalf("reply = %q", ctx.LastReply())
		}
	})
}

var _ SubagentCanceler = (*subagents.Tracker)(nil)

func TestClearCommand_CancelsRealSubagentTracker(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	tracker := subagents.NewTracker()
	sys.SetAgents(tracker)
	subagents.Register(sys.ToolRegistry, tracker)

	targetStarted := make(chan struct{})
	otherStarted := make(chan struct{})
	targetCanceled := make(chan error, 1)
	releaseOther := make(chan struct{})
	otherDone := make(chan struct{})

	var mu sync.Mutex
	seen := map[string]bool{}
	sys.SetLLM(&mocktest.MockLLM{
		Responses: []string{"relay reply"},
		Subagent: func(ctx context.Context, spec core.SubagentSpec) (core.SubagentResult, error) {
			mu.Lock()
			if !seen[spec.Label] {
				seen[spec.Label] = true
				switch spec.Label {
				case "target-job":
					close(targetStarted)
				case "other-job":
					close(otherStarted)
				}
			}
			mu.Unlock()

			switch spec.Label {
			case "target-job":
				<-ctx.Done()
				targetCanceled <- ctx.Err()
				return core.SubagentResult{}, ctx.Err()
			case "other-job":
				defer close(otherDone)
				select {
				case <-releaseOther:
					return core.SubagentResult{Text: "other finished"}, nil
				case <-ctx.Done():
					return core.SubagentResult{}, ctx.Err()
				}
			default:
				return core.SubagentResult{Text: "unexpected"}, nil
			}
		},
	})

	spawnTool, ok := sys.ToolRegistry.Get(subagent.ToolName)
	if !ok {
		t.Fatalf("expected %s tool to be registered", subagent.ToolName)
	}

	targetConv := sys.Conversation(t, "#test")
	if err := targetConv.Append([]messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "start job"}}); err != nil {
		t.Fatal(err)
	}
	targetSpawnCtx := mocktest.NewMockContext().WithSystem(sys).WithConversation(targetConv).WithSource("alice")
	if _, err := spawnTool.Execute(targetSpawnCtx.Turn(), map[string]any{"task": "research #test", "label": "target-job"}); err != nil {
		t.Fatalf("spawn target-job: %v", err)
	}

	otherConv := sys.Conversation(t, "bob")
	otherSpawnCtx := mocktest.NewMockContext().WithSystem(sys).WithConversation(otherConv).WithPrivate(true).WithSource("bob")
	if _, err := spawnTool.Execute(otherSpawnCtx.Turn(), map[string]any{"task": "research dm", "label": "other-job"}); err != nil {
		t.Fatalf("spawn other-job: %v", err)
	}

	select {
	case <-targetStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("target-job did not start")
	}
	select {
	case <-otherStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("other-job did not start")
	}
	if got := len(tracker.List()); got != 2 {
		t.Fatalf("active agents before /clear = %d, want 2", got)
	}

	reg := NewRegistry()
	reg.Register(&ClearCommand{})
	adminCtx := mocktest.NewMockContext().WithSystem(sys).WithConversation(targetConv).WithAdmin(true).WithArgs("/clear")
	reg.Dispatch(adminCtx.Turn())

	if adminCtx.LastReply() != "Conversation cleared (1 active agent canceled)." {
		t.Fatalf("reply = %q, want %q", adminCtx.LastReply(), "Conversation cleared (1 active agent canceled).")
	}
	if targetConv.Len() != 0 {
		t.Fatalf("target conversation len after /clear = %d, want 0", targetConv.Len())
	}

	select {
	case err := <-targetCanceled:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("target-job cancel err = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("target-job was not canceled by /clear")
	}

	// Wait for target-job to be forgotten by the tracker while other-job remains active.
	deadline := time.Now().Add(3 * time.Second)
	for {
		active := tracker.List()
		if len(active) == 1 && active[0].Label == "other-job" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("tracker.List() after /clear = %+v, want only other-job", active)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Canceled subagent must not deliver a stray report to #test.
	if replies := targetSpawnCtx.AllReplies(); len(replies) != 0 {
		t.Fatalf("canceled subagent sent unexpected replies: %q", replies)
	}

	close(releaseOther)
	select {
	case <-otherDone:
	case <-time.After(3 * time.Second):
		t.Fatal("other-job did not finish")
	}
	if err := sys.Close(context.Background()); err != nil {
		t.Fatalf("sys.Close: %v", err)
	}
}

func TestClearCommand_CancelsTriggeredAgentLaunchedViaUnifiedRunner(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	tracker := subagents.NewTracker()
	sys.SetAgents(tracker)
	// Note: spawn_agent is NOT registered (simulating Subagents=false with YAML agents).

	started := make(chan struct{})
	canceled := make(chan error, 1)
	sys.SetLLM(&mocktest.MockLLM{
		Subagent: func(ctx context.Context, _ core.SubagentSpec) (core.SubagentResult, error) {
			close(started)
			<-ctx.Done()
			canceled <- ctx.Err()
			return core.SubagentResult{}, ctx.Err()
		},
	})

	conv := sys.Conversation(t, "#test")
	triggerCtx := mocktest.NewMockContext().WithSystem(sys).WithSource("alice")
	res, err := subagents.Launch(triggerCtx, tracker, subagents.LaunchRequest{
		Task:          "watch url",
		Label:         "url-watcher",
		RestrictTools: true,
		Reply:         "direct",
		Announce:      false,
	})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	<-started

	adminCtx := mocktest.NewMockContext().WithSystem(sys).WithConversation(conv).WithAdmin(true).WithArgs("/clear")
	(&ClearCommand{}).ExecuteTurn(adminCtx.Turn())

	if adminCtx.LastReply() != "Conversation cleared (1 active agent canceled)." {
		t.Fatalf("reply = %q, want canceled count 1", adminCtx.LastReply())
	}
	select {
	case err := <-canceled:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("triggered agent was not canceled by /clear")
	}
	select {
	case <-res.Done:
	case <-time.After(2 * time.Second):
		t.Fatal("triggered agent did not settle after /clear")
	}
	if replies := triggerCtx.AllReplies(); len(replies) != 0 {
		t.Fatalf("canceled triggered agent wrote reply: %q", replies)
	}
}

type orderCheckingCanceler struct {
	onCancel func(session string) int
}

func (c *orderCheckingCanceler) CancelSession(session string) int {
	return c.onCancel(session)
}

func TestClearCommand_CancelsSubagentsBeforeClearingConversation(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	conv := sys.Conversation(t, "#test")
	if err := conv.Append([]messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "still here"}}); err != nil {
		t.Fatal(err)
	}

	lenAtCancel := -1
	cmd := NewClearCommand()
	cmd.SetSubagentCanceler(&orderCheckingCanceler{
		onCancel: func(session string) int {
			lenAtCancel = conv.Len()
			return 1
		},
	})

	ctx := mocktest.NewMockContext().WithSystem(sys).WithConversation(conv).WithAdmin(true).WithArgs("/clear")
	cmd.ExecuteTurn(ctx.Turn())

	if lenAtCancel != 1 {
		t.Fatalf("conversation len when CancelSession ran = %d, want 1 (cancel must precede Clear)", lenAtCancel)
	}
	if conv.Len() != 0 {
		t.Fatalf("conversation len after /clear = %d, want 0", conv.Len())
	}
	if got := ctx.LastReply(); got != "Conversation cleared (1 active agent canceled)." {
		t.Fatalf("reply = %q", got)
	}
}
