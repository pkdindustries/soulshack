package llm

import (
	"context"
	"strings"
	"testing"

	polly "github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/memory"
	mocktest "pkdindustries/soulshack/internal/testutil"
)

func TestCompletionWarnsWhenContextUsageIncreases(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	// Dwarfs polly's ~600-token builtin schemas.
	sys.Memory.SetBudget(10000)
	ctx := mocktest.NewMockContext().WithSystem(sys)
	sys.LLM = &PollyLLM{client: completionFunc(func(context.Context, *polly.CompletionRequest) messages.ChatMessage {
		return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "done", StopReason: messages.StopReasonEndTurn}
	})}

	for _, tc := range []struct {
		promptBytes int
		want        string
	}{
		{16000, ""},
		{30000, "Model input reached 75% of its context budget"},
		{30000, ""},
		{35600, "Model input reached 90% of its context budget"},
		{35600, ""},
	} {
		mocktest.SetConfig(t, sys, func(c *config.Configuration) { c.Bot.Prompt = strings.Repeat("a", tc.promptBytes) })
		ctx.Actions = nil
		core.WithConversation(ctx, "complete", func(turn *core.Turn) {
			for range Complete(turn, "hello").Chunks {
			}
		}, nil)
		if tc.want == "" {
			if len(ctx.Actions) != 0 {
				t.Fatalf("unexpected warnings: %v", ctx.Actions)
			}
		} else if len(ctx.Actions) != 1 || ctx.Actions[0] != tc.want {
			t.Fatalf("warnings = %v, want %q", ctx.Actions, tc.want)
		}
	}
}

func TestContextUsageWarningsFollowProjection(t *testing.T) {
	for _, tc := range []struct {
		name              string
		previous, current memory.ContextUsage
		want              string
	}{
		{"below threshold", memory.ContextUsage{}, memory.ContextUsage{EstimatedTokens: 500, Budget: 1000}, ""},
		{"75 percent", memory.ContextUsage{}, memory.ContextUsage{EstimatedTokens: 760, Budget: 1000}, "Model input reached 75% of its context budget"},
		{"90 percent", memory.ContextUsage{EstimatedTokens: 760, Budget: 1000}, memory.ContextUsage{EstimatedTokens: 910, Budget: 1000}, "Model input reached 90% of its context budget"},
		{"no repeat", memory.ContextUsage{EstimatedTokens: 760, Budget: 1000}, memory.ContextUsage{EstimatedTokens: 800, Budget: 1000}, ""},
		{"unlimited", memory.ContextUsage{}, memory.ContextUsage{EstimatedTokens: 100000}, ""},
		{"compacted history", memory.ContextUsage{}, memory.ContextUsage{EstimatedTokens: 500, Budget: 1000, Compacted: true}, "Model input compacted: older exchanges are now a summary"},
		{"no repeated compaction", memory.ContextUsage{EstimatedTokens: 500, Budget: 1000, Compacted: true}, memory.ContextUsage{EstimatedTokens: 500, Budget: 1000, Compacted: true}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := mocktest.NewMockSystem(t)
			ctx := mocktest.NewMockContext().WithSystem(sys).WithConversation(sys.Conversation(t, "test"))
			turn := ctx.Turn()
			if tc.previous != (memory.ContextUsage{}) {
				turn.Conversation.SetUsage(tc.previous)
			}

			checkContextUsage(turn, tc.current)

			if tc.want == "" {
				if len(ctx.Actions) != 0 {
					t.Fatalf("unexpected warning: %v", ctx.Actions)
				}
			} else if len(ctx.Actions) != 1 || ctx.Actions[0] != tc.want {
				t.Fatalf("warning = %v, want %q", ctx.Actions, tc.want)
			}
		})
	}
}

func TestZeroToolTurnPreservesBaselineAndReportsCompaction(t *testing.T) {
	t.Run("zero-tool turn does not reset 75% baseline and repeat warning", func(t *testing.T) {
		sys := mocktest.NewMockSystem(t)
		sys.Memory.SetBudget(10000)
		// Enough prompt + builtins to land right above 75% on a normal turn,
		// while a zero-tool turn (no builtin schemas) drops below 75%.
		mocktest.SetConfig(t, sys, func(c *config.Configuration) {
			c.Bot.Prompt = strings.Repeat("a", 29000)
		})
		ctx := mocktest.NewMockContext().WithSystem(sys)
		sys.LLM = &PollyLLM{client: completionFunc(func(context.Context, *polly.CompletionRequest) messages.ChatMessage {
			return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "done", StopReason: messages.StopReasonEndTurn}
		})}

		// 1. Normal turn crosses 75% and warns once.
		ctx.Actions = nil
		core.WithConversation(ctx, "normal1", func(turn *core.Turn) {
			Drain(Complete(turn, "hello"), func(string) {})
		}, nil)
		if len(ctx.Actions) != 1 || ctx.Actions[0] != "Model input reached 75% of its context budget" {
			t.Fatalf("normal turn 1 actions = %v, want 75%% warning", ctx.Actions)
		}

		// 2. Zero-tool turn (relay/greeting) runs without clobbering the baseline.
		ctx.Actions = nil
		core.WithConversation(ctx, "relay", func(turn *core.Turn) {
			Drain(CompleteWithoutTools(turn, "relay"), func(string) {})
		}, nil)
		if len(ctx.Actions) != 0 {
			t.Fatalf("zero-tool turn unexpected actions: %v", ctx.Actions)
		}

		// 3. Next normal turn must NOT repeat the 75% warning.
		ctx.Actions = nil
		core.WithConversation(ctx, "normal2", func(turn *core.Turn) {
			Drain(Complete(turn, "again"), func(string) {})
		}, nil)
		if len(ctx.Actions) != 0 {
			t.Fatalf("normal turn 2 repeated warning after zero-tool turn: %v", ctx.Actions)
		}
	})

	t.Run("compaction during a zero-tool turn still emits notice once and updates budget", func(t *testing.T) {
		sys := mocktest.NewMockSystem(t)
		sys.Memory.SetBudget(4000)
		ctx := mocktest.NewMockContext().WithSystem(sys)
		sys.LLM = &PollyLLM{client: completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
			if isSummaryRequest(req) {
				return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "compacted summary", StopReason: messages.StopReasonEndTurn}
			}
			return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "ok", StopReason: messages.StopReasonEndTurn}
		})}

		// Establish prior normal-turn usage (hadUsage == true, Compacted == false).
		core.WithConversation(ctx, "normal", func(turn *core.Turn) {
			Drain(Complete(turn, "hello"), func(string) {})
			for range 6 {
				_ = turn.Conversation.Append([]messages.ChatMessage{
					{Role: messages.MessageRoleUser, Content: strings.Repeat("words ", 400)},
					{Role: messages.MessageRoleAssistant, Content: "reply"},
				})
			}
		}, nil)

		// Change budget before the zero-tool turn to verify previous.Budget is updated too.
		sys.Memory.SetBudget(3000)
		ctx.Actions = nil
		core.WithConversation(ctx, "relay-compact", func(turn *core.Turn) {
			if !Drain(CompleteWithoutTools(turn, "(agent:research) finished"), func(string) {}) {
				t.Fatal("zero-tool turn failed")
			}
			u, ok := turn.Conversation.Usage()
			if !ok || !u.Compacted || u.Budget != 3000 {
				t.Fatalf("usage after zero-tool compaction = %+v, ok=%v", u, ok)
			}
		}, nil)
		if len(ctx.Actions) != 1 || ctx.Actions[0] != "Model input compacted: older exchanges are now a summary" {
			t.Fatalf("zero-tool compaction actions = %v, want compaction notice", ctx.Actions)
		}

		// Subsequent normal turn must NOT repeat the compaction notice.
		ctx.Actions = nil
		core.WithConversation(ctx, "followup", func(turn *core.Turn) {
			Drain(Complete(turn, "next"), func(string) {})
		}, nil)
		for _, a := range ctx.Actions {
			if strings.Contains(a, "compacted") {
				t.Fatalf("compaction notice repeated on follow-up turn: %v", ctx.Actions)
			}
		}
	})
}
