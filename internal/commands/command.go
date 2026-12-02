package commands

import (
	"fmt"

	"pkdindustries/soulshack/internal/core"
)

// Command defines the shared metadata for all bot commands.
// Implementations must also satisfy either StatelessCommand or ConversationCommand.
type Command interface {
	Name() string
	AdminOnly() bool
}

// StatelessCommand executes immediately without leasing a conversation turn.
type StatelessCommand interface {
	Command
	Execute(ctx core.ChatContextInterface)
}

// ConversationCommand executes within a leased conversation turn where turn.Conversation is non-nil.
type ConversationCommand interface {
	Command
	ExecuteTurn(turn *core.Turn)
}

// Registry manages command registration and dispatch.
type Registry struct {
	commands       map[string]Command
	defaultCommand Command
}

// NewRegistry creates a new command registry.
func NewRegistry() *Registry {
	return &Registry{
		commands: make(map[string]Command),
	}
}

// Register adds a command to the registry.
// Commands with empty name are registered as the default fallback.
func (r *Registry) Register(cmd Command) {
	_, isStateless := cmd.(StatelessCommand)
	_, isConv := cmd.(ConversationCommand)
	if !isStateless && !isConv {
		panic(fmt.Sprintf("command %q implements neither StatelessCommand nor ConversationCommand", cmd.Name()))
	}
	name := cmd.Name()
	if name == "" {
		r.defaultCommand = cmd
		return
	}
	r.commands[name] = cmd
}

// Get retrieves a command by name.
func (r *Registry) Get(name string) (Command, bool) {
	cmd, ok := r.commands[name]
	return cmd, ok
}

// NeedsConversation reports whether cmdName requires leasing a conversation turn.
func (r *Registry) NeedsConversation(cmdName string) bool {
	cmd, ok := r.commands[cmdName]
	if !ok {
		_, isConv := r.defaultCommand.(ConversationCommand)
		return isConv
	}
	_, isConv := cmd.(ConversationCommand)
	return isConv
}

// DispatchStateless executes a matching stateless command (or stateless default command)
// directly on ctx without constructing a core.Turn or leasing a conversation.
func (r *Registry) DispatchStateless(ctx core.ChatContextInterface) bool {
	cmdName := ctx.GetCommand()

	cmd, ok := r.commands[cmdName]
	if !ok {
		if sc, ok := r.defaultCommand.(StatelessCommand); ok {
			sc.Execute(ctx)
			return true
		}
		return false
	}

	sc, ok := cmd.(StatelessCommand)
	if !ok {
		return false
	}

	if cmd.AdminOnly() && !ctx.IsAdmin() {
		ctx.Reply("You don't have permission to perform this action.")
		return true
	}

	sc.Execute(ctx)
	return true
}

// DispatchTurn executes a matching command (or default fallback) within a leased turn.
// Conversation commands require turn.Conversation != nil; stateless commands are also supported.
func (r *Registry) DispatchTurn(turn *core.Turn) bool {
	cmdName := turn.GetCommand()

	cmd, ok := r.commands[cmdName]
	if !ok {
		if r.defaultCommand != nil {
			r.execute(r.defaultCommand, turn)
			return true
		}
		return false
	}

	if cmd.AdminOnly() && !turn.IsAdmin() {
		turn.Reply("You don't have permission to perform this action.")
		return true
	}

	r.execute(cmd, turn)
	return true
}

// Dispatch is an alias for DispatchTurn for callers that already hold a leased Turn.
func (r *Registry) Dispatch(turn *core.Turn) bool {
	return r.DispatchTurn(turn)
}

func (r *Registry) execute(cmd Command, turn *core.Turn) {
	switch c := cmd.(type) {
	case ConversationCommand:
		c.ExecuteTurn(turn)
	case StatelessCommand:
		c.Execute(turn)
	}
}

// All returns all registered commands (excluding default).
func (r *Registry) All() []Command {
	cmds := make([]Command, 0, len(r.commands))
	for _, cmd := range r.commands {
		cmds = append(cmds, cmd)
	}
	return cmds
}
