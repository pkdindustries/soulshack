package core

import (
	"context"
	"errors"

	"pkdindustries/soulshack/internal/memory"
)

// Turn is one chat turn: the IRC context plus its leased conversation.
// Only WithConversation (or test helpers) creates one;
// Conversation is always non-nil during command and completion execution.
type Turn struct {
	ChatContextInterface

	Conversation *memory.Conversation
}

// Value resolves ChatKey() to the Turn itself so ChatFromContext(turn) never unwraps
// Turn and always preserves any stripped privileges on the underlying context.
func (t *Turn) Value(key any) any {
	if key == ChatKey() {
		return ChatContextInterface(t)
	}
	return t.ChatContextInterface.Value(key)
}

// GetTarget forwards the wrapped context's optional GetTarget (the channel or PM nick
// exactly as the server sent it), which embedding the interface would otherwise hide.
// It returns "" when the wrapped context has no target.
func (t *Turn) GetTarget() string {
	if tp, ok := t.ChatContextInterface.(interface{ GetTarget() string }); ok {
		return tp.GetTarget()
	}
	return ""
}

// WithConversation runs one turn on ctx's conversation, queued behind any running turn.
// If acquiring or opening the conversation fails (e.g., context.DeadlineExceeded,
// context.Canceled, memory.ErrConversationBusy, or a storage error), onError (if non-nil)
// is called with the underlying error and that error is returned.
func WithConversation(ctx ChatContextInterface, operation string, run func(*Turn), onError func(error)) error {
	key := ctx.GetConversationKey()
	logger := ctx.GetLogger()
	mem := ctx.GetSystem().GetMemory()

	turn := func(conversation *memory.Conversation) {
		logger.Debug("turn_started", "conversation", key, "operation", operation, "messages", conversation.Len())
		run(&Turn{ChatContextInterface: ctx, Conversation: conversation})
	}

	logger.Debug("turn_waiting", "conversation", key, "operation", operation)
	err := mem.With(ctx, key, turn)
	if err != nil {
		switch {
		case errors.Is(err, memory.ErrConversationBusy):
			logger.Warn("turn_busy", "conversation", key, "operation", operation)
		case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || ctx.Err() != nil:
			logger.Warn("turn_timeout", "conversation", key, "operation", operation, "error", err)
		default:
			logger.Error("turn_failed", "conversation", key, "operation", operation, "error", err)
		}
		if onError != nil {
			onError(err)
		}
		return err
	}
	return nil
}

// InspectConversation returns a read-only snapshot of ctx's conversation without
// creating a session, updating LastUsed, or blocking behind an active turn lease.
func InspectConversation(ctx ChatContextInterface) (memory.Snapshot, error) {
	return ctx.GetSystem().GetMemory().Inspect(ctx, ctx.GetConversationKey())
}

// PeekConversationUsage returns the last recorded ContextUsage for ctx's conversation
// without creating a session, acquiring a turn lease, or performing I/O.
func PeekConversationUsage(ctx ChatContextInterface) (memory.ContextUsage, bool) {
	return ctx.GetSystem().GetMemory().PeekContextUsage(ctx.GetConversationKey())
}
