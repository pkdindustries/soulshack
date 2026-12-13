package llm

import (
	"context"
	"strings"
	"testing"

	polly "github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"pkdindustries/soulshack/internal/core"
	mocktest "pkdindustries/soulshack/internal/testutil"
)

func TestZeroToolTurnFlattensPriorToolBlocksAndHonorsCompaction(t *testing.T) {
	t.Run("clear markers are applied before flattening and tool results are synthetic", func(t *testing.T) {
		sys := mocktest.NewMockSystem(t)
		ctx := mocktest.NewMockContext().WithSystem(sys)
		var sent []messages.ChatMessage
		sys.LLM = &PollyLLM{client: completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
			sent = append([]messages.ChatMessage(nil), req.Messages...)
			return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "relayed", StopReason: messages.StopReasonEndTurn}
		})}

		bigOutput := strings.Repeat("cleared-tool-payload ", 400)
		core.WithConversation(ctx, "seed", func(turn *core.Turn) {
			_ = turn.Conversation.Append([]messages.ChatMessage{
				{Role: messages.MessageRoleUser, Content: "search for x"},
				{
					Role:       messages.MessageRoleAssistant,
					TextBlocks: []messages.AssistantText{{Phase: messages.PhaseCommentary, Text: "checking with tool"}},
					ToolCalls:  []messages.ChatMessageToolCall{{ID: "c1", Name: "lookup", Arguments: `{"q":"x"}`}},
					StopReason: messages.StopReasonToolUse,
				},
				{Role: messages.MessageRoleTool, ToolCallID: "c1", ToolName: "lookup", Content: bigOutput},
				{Role: messages.MessageRoleAssistant, Content: "found x"},
				(messages.Compaction{ClearThrough: "c1"}).Message(),
				{Role: messages.MessageRoleUser, Content: "thanks"},
			})
		}, nil)

		core.WithConversation(ctx, "relay", func(turn *core.Turn) {
			if !Drain(CompleteWithoutTools(turn, "follow up"), func(string) {}) {
				t.Fatal("CompleteWithoutTools failed")
			}
		}, nil)

		var sawCall, sawResult bool
		for _, msg := range sent {
			if msg.Role == messages.MessageRoleInternal || msg.Role == messages.MessageRoleTool || len(msg.ToolCalls) > 0 {
				t.Fatalf("unexpected non-flattened/internal message: %+v", msg)
			}
			text := msg.GetContent()
			if strings.Contains(text, "cleared-tool-payload") {
				t.Fatalf("zero-tool turn resent cleared tool output in full: %.120q", text)
			}
			if msg.Role == messages.MessageRoleAssistant && strings.Contains(text, "lookup") {
				sawCall = true
				if !strings.Contains(text, "checking with tool") {
					t.Fatalf("flattened assistant message lost TextBlocks: %q", text)
				}
			}
			if msg.Role == messages.MessageRoleUser && strings.Contains(text, "Result of tool call c1 (lookup):") {
				sawResult = true
				if synthetic, _ := msg.Metadata[messages.MetadataKeyAgentSynthetic].(bool); !synthetic {
					t.Fatalf("flattened tool result missing synthetic marker: %+v", msg.Metadata)
				}
			}
		}
		if !sawCall || !sawResult {
			t.Fatalf("expected flattened call and result (sawCall=%v sawResult=%v): %+v", sawCall, sawResult, sent)
		}
	})

	t.Run("summary markers replace earlier history", func(t *testing.T) {
		sys := mocktest.NewMockSystem(t)
		ctx := mocktest.NewMockContext().WithSystem(sys)
		var sent []messages.ChatMessage
		sys.LLM = &PollyLLM{client: completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
			sent = append([]messages.ChatMessage(nil), req.Messages...)
			return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "ok", StopReason: messages.StopReasonEndTurn}
		})}

		core.WithConversation(ctx, "seed", func(turn *core.Turn) {
			_ = turn.Conversation.Append([]messages.ChatMessage{
				{Role: messages.MessageRoleUser, Content: "ANCIENT_SECRET_EXCHANGE"},
				{Role: messages.MessageRoleAssistant, Content: "old reply"},
				(messages.Compaction{Summary: "condensed prior work"}).Message(),
				{Role: messages.MessageRoleUser, Content: "latest question"},
			})
		}, nil)

		core.WithConversation(ctx, "relay", func(turn *core.Turn) {
			if !Drain(CompleteWithoutTools(turn, "next"), func(string) {}) {
				t.Fatal("CompleteWithoutTools failed")
			}
		}, nil)

		joined := ""
		for _, msg := range sent {
			if msg.Role == messages.MessageRoleInternal {
				t.Fatalf("internal compaction marker leaked: %+v", msg)
			}
			joined += msg.GetContent() + "\n"
		}
		if strings.Contains(joined, "ANCIENT_SECRET_EXCHANGE") {
			t.Fatalf("zero-tool turn included pre-summary history: %q", joined)
		}
		if !strings.Contains(joined, "condensed prior work") {
			t.Fatalf("zero-tool turn dropped summary: %q", joined)
		}
	})

	t.Run("CompleteWithoutTools compacts cleanly after flattened tool results", func(t *testing.T) {
		sys := mocktest.NewMockSystem(t)
		sys.Memory.SetBudget(2500)
		ctx := mocktest.NewMockContext().WithSystem(sys)
		var sawSummaryReq bool
		sys.LLM = &PollyLLM{client: completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
			if isSummaryRequest(req) {
				sawSummaryReq = true
				return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "summary of tool turn", StopReason: messages.StopReasonEndTurn}
			}
			for _, msg := range req.Messages {
				if msg.Role == messages.MessageRoleTool || len(msg.ToolCalls) > 0 {
					t.Errorf("zero-tool turn sent raw tool block: %+v", msg)
				}
			}
			return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "relayed cleanly", StopReason: messages.StopReasonEndTurn}
		})}
		core.WithConversation(ctx, "seed", func(turn *core.Turn) {
			_ = turn.Conversation.Append([]messages.ChatMessage{
				{Role: messages.MessageRoleUser, Content: strings.Repeat("history ", 1200)},
				{
					Role:       messages.MessageRoleAssistant,
					ToolCalls:  []messages.ChatMessageToolCall{{ID: "c1", Name: "lookup", Arguments: `{}`}},
					StopReason: messages.StopReasonToolUse,
				},
				{Role: messages.MessageRoleTool, ToolCallID: "c1", ToolName: "lookup", Content: strings.Repeat("tool-body ", 1200)},
			})
		}, nil)

		var reply string
		core.WithConversation(ctx, "relay", func(turn *core.Turn) {
			if !Drain(CompleteWithoutTools(turn, "(agent:worker) done"), func(s string) { reply += s }) {
				t.Fatal("CompleteWithoutTools failed")
			}
		}, nil)
		if !sawSummaryReq {
			t.Fatal("expected zero-tool turn to compact oversized history")
		}
		if !strings.Contains(reply, "relayed cleanly") {
			t.Fatalf("reply = %q", reply)
		}
	})
}
