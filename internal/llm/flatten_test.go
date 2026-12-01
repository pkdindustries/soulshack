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

func TestWithoutToolBlocksFlattensToolExchanges(t *testing.T) {
	plain := []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "hi"}}
	if got := withoutToolBlocks(plain); len(got) != 1 || got[0].Content != "hi" {
		t.Fatalf("history without tool blocks changed: %+v", got)
	}

	history := []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "look this up"},
		{
			Role:       messages.MessageRoleAssistant,
			Content:    "delegating",
			ToolCalls:  []messages.ChatMessageToolCall{{ID: "c1", Name: "spawn_agent", Arguments: `{"task":"x"}`}},
			StopReason: messages.StopReasonToolUse,
		},
		{Role: messages.MessageRoleTool, ToolCallID: "c1", ToolName: "spawn_agent", Content: "started"},
		{Role: messages.MessageRoleAssistant, Content: "on it"},
	}
	got := withoutToolBlocks(history)
	if len(got) != len(history) {
		t.Fatalf("flattening changed the message count: %d", len(got))
	}
	for i, msg := range got {
		if len(msg.ToolCalls) > 0 || msg.Role == messages.MessageRoleTool || msg.ToolCallID != "" {
			t.Fatalf("message %d still carries tool blocks: %+v", i, msg)
		}
	}
	if !strings.Contains(got[1].Content, "delegating") || !strings.Contains(got[1].Content, "[called spawn_agent") {
		t.Fatalf("assistant tool call was not kept as text: %q", got[1].Content)
	}
	if got[1].StopReason == messages.StopReasonToolUse {
		t.Fatal("flattened assistant message kept the tool_use stop reason")
	}
	if got[2].Role != messages.MessageRoleUser || !strings.Contains(got[2].Content, "started") {
		t.Fatalf("tool result was not kept as user text: %+v", got[2])
	}
	if len(history[1].ToolCalls) != 1 || history[2].Role != messages.MessageRoleTool {
		t.Fatal("flattening mutated the stored history")
	}
}

func TestZeroToolViewHonorsCompactionAndMarksSynthetic(t *testing.T) {
	t.Run("clear markers are applied before flattening and tool results are synthetic", func(t *testing.T) {
		origMeta := map[string]any{"custom": "keep"}
		bigOutput := strings.Repeat("cleared-tool-payload ", 400)
		history := []messages.ChatMessage{
			{Role: messages.MessageRoleUser, Content: "search for x"},
			{
				Role:       messages.MessageRoleAssistant,
				TextBlocks: []messages.AssistantText{{Phase: messages.PhaseCommentary, Text: "checking with tool"}},
				ToolCalls:  []messages.ChatMessageToolCall{{ID: "c1", Name: "lookup", Arguments: `{"q":"x"}`}},
				StopReason: messages.StopReasonToolUse,
			},
			{Role: messages.MessageRoleTool, ToolCallID: "c1", ToolName: "lookup", Content: bigOutput, Metadata: origMeta},
			{Role: messages.MessageRoleAssistant, Content: "found x"},
			(messages.Compaction{ClearThrough: "c1"}).Message(),
			{Role: messages.MessageRoleUser, Content: "thanks"},
		}

		view := zeroToolView(history)
		for _, msg := range view {
			if msg.Role == messages.MessageRoleInternal || msg.Role == messages.MessageRoleTool || len(msg.ToolCalls) > 0 {
				t.Fatalf("unexpected non-flattened/internal message in zeroToolView: %+v", msg)
			}
			if strings.Contains(msg.Content, "cleared-tool-payload") {
				t.Fatalf("zeroToolView resent cleared tool output in full: %.120q", msg.Content)
			}
		}
		// Assistant TextBlocks preserved when Content was empty.
		if !strings.Contains(view[1].Content, "checking with tool") || !strings.Contains(view[1].Content, "[called lookup") {
			t.Fatalf("flattened assistant message lost TextBlocks: %q", view[1].Content)
		}
		// Flattened tool result is marked synthetic without mutating original metadata.
		if synthetic, _ := view[2].Metadata[messages.MetadataKeyAgentSynthetic].(bool); !synthetic {
			t.Fatalf("flattened tool result missing synthetic marker: %+v", view[2].Metadata)
		}
		if view[2].Metadata["custom"] != "keep" {
			t.Fatalf("flattened tool result dropped existing metadata: %+v", view[2].Metadata)
		}
		if _, leaked := origMeta[messages.MetadataKeyAgentSynthetic]; leaked {
			t.Fatal("withoutToolBlocks mutated original tool message Metadata")
		}
	})

	t.Run("summary markers replace earlier history", func(t *testing.T) {
		history := []messages.ChatMessage{
			{Role: messages.MessageRoleUser, Content: "ANCIENT_SECRET_EXCHANGE"},
			{Role: messages.MessageRoleAssistant, Content: "old reply"},
			(messages.Compaction{Summary: "condensed prior work"}).Message(),
			{Role: messages.MessageRoleUser, Content: "latest question"},
		}
		view := zeroToolView(history)
		joined := ""
		for _, msg := range view {
			if msg.Role == messages.MessageRoleInternal {
				t.Fatalf("internal compaction marker leaked into zeroToolView: %+v", msg)
			}
			joined += msg.Content + "\n"
		}
		if strings.Contains(joined, "ANCIENT_SECRET_EXCHANGE") {
			t.Fatalf("zeroToolView included pre-summary history: %q", joined)
		}
		if !strings.Contains(joined, "condensed prior work") {
			t.Fatalf("zeroToolView dropped summary: %q", joined)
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
