package llm

import (
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/messages"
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
