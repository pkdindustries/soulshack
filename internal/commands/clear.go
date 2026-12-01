package commands

import (
	"fmt"

	"pkdindustries/soulshack/internal/core"
)

// SubagentCanceler cancels active background subagents for a conversation session.
type SubagentCanceler interface {
	CancelSession(session string) int
}

// ClearCommand resets the current conversation's transcript and artifacts,
// and cancels any in-flight subagents for the cleared session when a canceler is available.
type ClearCommand struct {
	Canceler SubagentCanceler
}

// NewClearCommand creates a ClearCommand.
func NewClearCommand() *ClearCommand {
	return &ClearCommand{}
}

// SetSubagentCanceler configures an optional canceler invoked when a session is cleared.
func (c *ClearCommand) SetSubagentCanceler(canceler SubagentCanceler) {
	c.Canceler = canceler
}

func (c *ClearCommand) Name() string    { return "/clear" }
func (c *ClearCommand) AdminOnly() bool { return true }

func (c *ClearCommand) ExecuteTurn(turn *core.Turn) {
	// Cancel active subagents before clearing the conversation so any finishing
	// child observes cancellation before the transcript becomes empty.
	canceler := c.Canceler
	if canceler == nil && turn.GetSystem() != nil {
		canceler, _ = turn.GetSystem().GetAgents().(SubagentCanceler)
	}
	canceled := 0
	if canceler != nil {
		canceled = canceler.CancelSession(turn.GetConversationKey())
		if canceled > 0 {
			turn.GetLogger().Info("conversation_subagents_canceled", "conversation", turn.GetConversationKey(), "count", canceled)
		}
	}

	if err := turn.Conversation.Clear(); err != nil {
		turn.GetLogger().Error("conversation_clear_failed", "error", err)
		turn.Reply("Failed to clear conversation.")
		return
	}

	switch canceled {
	case 0:
		turn.Reply("Conversation cleared.")
	case 1:
		turn.Reply("Conversation cleared (1 active agent canceled).")
	default:
		turn.Reply(fmt.Sprintf("Conversation cleared (%d active agents canceled).", canceled))
	}
}
