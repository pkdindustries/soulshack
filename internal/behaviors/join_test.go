package behaviors

import (
	"sync"
	"testing"

	pollyllm "github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/lrstanley/girc"

	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/subagents"
	mocktest "pkdindustries/soulshack/internal/testutil"
)

func TestJoinBehavior_SkipsGreetingWhenResumingHistory(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	model := &mocktest.MockLLM{Responses: []string{"hey everyone!"}}
	sys.LLM = model

	joinEvent := &girc.Event{
		Command: girc.JOIN,
		Source:  &girc.Source{Name: "testbot"},
		Params:  []string{"#test"},
	}
	b := &JoinBehavior{BotNick: "testbot"}

	// Fresh conversation greets normally.
	freshCtx := mocktest.NewMockContext().WithSystem(sys)
	b.Execute(freshCtx, joinEvent)
	if freshCtx.ReplyCount() != 1 || freshCtx.LastReply() != "hey everyone!" {
		t.Fatalf("fresh join replies = %q, want greeting", freshCtx.AllReplies())
	}

	// Rejoining a conversation that already has persisted history does not inject another greeting.
	model.LastRequest = nil
	resumedCtx := mocktest.NewMockContext().WithSystem(sys)
	_ = core.WithConversation(resumedCtx, "seed", func(turn *core.Turn) {
		if turn.Conversation.Len() == 0 {
			_ = turn.Conversation.Append([]messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "prior chat"}})
		}
	}, nil)

	b.Execute(resumedCtx, joinEvent)
	if resumedCtx.ReplyCount() != 0 {
		t.Fatalf("resumed join unexpectedly greeted: %q", resumedCtx.AllReplies())
	}
	if model.LastRequest != nil {
		t.Fatal("resumed join unexpectedly called the LLM")
	}
}

func TestJoinBehavior_CheckUsesLiveCaseFoldedNickAndFallback(t *testing.T) {
	tests := []struct {
		name        string
		liveNick    string
		fallback    string
		joiner      string
		caseMapping string
		greeting    string
		want        bool
	}{
		{"live nick exact", "renamedbot", "startupbot", "renamedbot", "rfc1459", "hi", true},
		{"live nick case folded", "Soul[Bot]", "startupbot", "soul{bot}", "rfc1459", "hi", true},
		{"live nick ascii distinct brackets", "Soul[Bot]", "startupbot", "soul{bot}", "ascii", "hi", false},
		{"stale startup nick ignored when live nick differs", "renamedbot", "startupbot", "startupbot", "rfc1459", "hi", false},
		{"fallback used only when live nick empty", "", "startupbot", "StartupBot", "rfc1459", "hi", true},
		{"empty greeting disables join", "soulshack", "", "soulshack", "rfc1459", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := mocktest.DefaultTestConfig()
			cfg.Bot.Greeting = tt.greeting
			ctx := mocktest.NewMockContext().WithConfig(cfg)
			ctx.SetBotNick(tt.liveNick)
			if tt.caseMapping != "" {
				ctx.SetServerOption("CASEMAPPING", tt.caseMapping)
			}
			b := &JoinBehavior{BotNick: tt.fallback}
			ev := &girc.Event{Command: girc.JOIN, Source: &girc.Source{Name: tt.joiner}, Params: []string{"#test"}}
			if got := b.Check(ctx, ev); got != tt.want {
				t.Fatalf("JoinBehavior.Check() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestJoinBehavior_CannotDelegate(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	inspector := &adminInspectingLLM{MockLLM: mocktest.MockLLM{Responses: []string{"hello!"}}}
	sys.LLM = inspector
	subagents.Register(sys.ToolRegistry, subagents.NewTracker())
	sys.ToolRegistry.Register(&tools.Func{Name: "search", Desc: "search"})

	ctx := mocktest.NewMockContext().WithSystem(sys).WithAdmin(true)
	ev := &girc.Event{Command: girc.JOIN, Source: &girc.Source{Name: "soulshack"}, Params: []string{"#test"}}
	(&JoinBehavior{}).Execute(ctx, ev)

	req := inspector.GetLastRequest()
	if req == nil {
		t.Fatal("join behavior did not call LLM")
	}
	if len(req.Tools) != 0 {
		t.Fatalf("join behavior must run with zero tools, got %v", req.Tools)
	}
	inspector.mu.Lock()
	defer inspector.mu.Unlock()
	if len(inspector.sawAdmin) != 1 || inspector.sawAdmin[0] {
		t.Fatalf("join behavior must run unprivileged, sawAdmin=%v", inspector.sawAdmin)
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
