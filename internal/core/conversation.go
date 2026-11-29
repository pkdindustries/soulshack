package core

import (
	"context"
	"errors"

	"pkdindustries/soulshack/internal/memory"
)

// Turn is one chat turn: the IRC context plus its leased conversation.
// Only WithConversation and WithDetachedConversation (or test helpers) create one;
// Conversation is always non-nil during command and completion execution.
type Turn struct {
	ChatContextInterface

	Conversation *memory.Conversation

	// Silent suppresses replies, announcements, and channel-acting IRC tools.
	Silent bool
}

func (t *Turn) Reply(message string) {
	if !t.Silent {
		t.ChatContextInterface.Reply(message)
	}
}

func (t *Turn) ReplyAction(message string) {
	if !t.Silent {
		t.ChatContextInterface.ReplyAction(message)
	}
}

func (t *Turn) SendAction(target, message string) {
	if !t.Silent {
		t.ChatContextInterface.SendAction(target, message)
	}
}

// Value resolves ChatKey() to the Turn itself so ChatFromContext(turn) never unwraps
// Turn and always preserves Silent and any stripped privileges on the underlying context.
func (t *Turn) Value(key any) any {
	if key == ChatKey() {
		return ChatContextInterface(t)
	}
	return t.ChatContextInterface.Value(key)
}

// WithConversation runs one turn on ctx's conversation, queued behind any running turn.
// If acquiring or opening the conversation fails (e.g., context.DeadlineExceeded,
// context.Canceled, memory.ErrConversationBusy, or a storage error), onError (if non-nil)
// is called with the underlying error and that error is returned.
func WithConversation(ctx ChatContextInterface, operation string, run func(*Turn), onError func(error)) error {
	return withConversation(ctx, operation, false, run, onError)
}

// WithDetachedConversation runs one turn on an unqueued, discarded scratch conversation.
func WithDetachedConversation(ctx ChatContextInterface, operation string, run func(*Turn), onError func(error)) error {
	return withConversation(ctx, operation, true, run, onError)
}

func withConversation(ctx ChatContextInterface, operation string, detached bool, run func(*Turn), onError func(error)) error {
	key := ctx.GetConversationKey()
	logger := ctx.GetLogger()
	mem := ctx.GetSystem().GetMemory()

	turn := func(conversation *memory.Conversation) {
		logger.Debug("turn_started", "conversation", key, "operation", operation, "messages", conversation.Len())
		run(&Turn{ChatContextInterface: ctx, Conversation: conversation})
	}

	var err error
	if detached {
		err = mem.WithScratch(ctx, turn)
	} else {
		logger.Debug("turn_waiting", "conversation", key, "operation", operation)
		err = mem.With(ctx, key, turn)
	}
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
