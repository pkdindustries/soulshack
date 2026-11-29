package behaviors

import (
	"context"
	"errors"

	"github.com/lrstanley/girc"

	"pkdindustries/soulshack/internal/commands"
	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/irc"
	"pkdindustries/soulshack/internal/llm"
	"pkdindustries/soulshack/internal/memory"
)

// Behavior defines the interface for event-based behaviors.
type Behavior interface {
	Name() string
	Events() []string // IRC events to handle: girc.PRIVMSG, girc.MODE, etc.
	Check(ctx irc.ChatContextInterface, event *girc.Event) bool
	Execute(ctx irc.ChatContextInterface, event *girc.Event)
}

// Registry manages behavior registration and dispatch.
type Registry struct {
	behaviors map[string][]Behavior // event type -> behaviors
}

// NewRegistry creates a new behavior registry.
func NewRegistry() *Registry {
	return &Registry{
		behaviors: make(map[string][]Behavior),
	}
}

// Register adds a behavior to the registry for all events it handles.
func (r *Registry) Register(b Behavior) {
	for _, event := range b.Events() {
		r.behaviors[event] = append(r.behaviors[event], b)
	}
}

// Handles returns true if any behaviors are registered for the given event type.
func (r *Registry) Handles(event string) bool {
	_, ok := r.behaviors[event]
	return ok
}

// Process routes an event to registered behaviors, runs Check, and if true runs Execute.
// Returns true after the first matching behavior executes (first-match-wins).
func (r *Registry) Process(ctx irc.ChatContextInterface, event *girc.Event) bool {
	behaviors, ok := r.behaviors[event.Command]
	if !ok {
		return false
	}

	for _, b := range behaviors {
		if b.Check(ctx, event) {
			ctx.GetLogger().Info("behavior_executing", "behavior", b.Name())
			b.Execute(ctx, event)
			return true
		}
	}
	return false
}

// observe runs a completion for unrequested/passive turns; it cannot delegate.
func observe(turn *core.Turn, prompt string, silent bool) {
	turn.Silent = silent
	llm.Drain(llm.CompleteWithoutDelegating(turn, prompt), turn.Reply)
}

// dispatch runs stateless commands immediately, rejects unauthorized admin commands
// before leasing a conversation, and queues conversation turns with typed error replies.
func dispatch(ctx irc.ChatContextInterface, operation string, registry *commands.Registry) {
	cmdName := ctx.GetCommand()
	if !registry.NeedsConversation(cmdName) {
		registry.DispatchStateless(ctx)
		return
	}
	if cmd, ok := registry.Get(cmdName); ok && cmd.AdminOnly() && !ctx.IsAdmin() {
		ctx.Reply("You don't have permission to perform this action.")
		return
	}
	_ = core.WithConversation(ctx, operation, func(turn *core.Turn) {
		registry.DispatchTurn(turn)
	}, func(err error) {
		switch {
		case errors.Is(err, memory.ErrConversationBusy):
			ctx.Reply("Too many requests queued for this conversation; please try again shortly.")
		case errors.Is(err, context.DeadlineExceeded):
			ctx.Reply("Request timed out waiting for previous operation to complete")
		case errors.Is(err, context.Canceled):
			// Shutdown or caller cancellation: stay silent.
		default:
			ctx.Reply("Failed to open conversation storage.")
		}
	})
}
