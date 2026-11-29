package behaviors

import (
	"github.com/lrstanley/girc"

	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/irc"
)

// JoinBehavior sends a greeting when the bot joins a channel.
type JoinBehavior struct {
	// BotNick is used only as a fallback when ctx.GetBotNick() is empty.
	BotNick string
}

func (b *JoinBehavior) Name() string {
	return "join"
}

func (b *JoinBehavior) Events() []string {
	return []string{girc.JOIN}
}

func (b *JoinBehavior) Check(ctx irc.ChatContextInterface, event *girc.Event) bool {
	if event == nil || event.Source == nil {
		return false
	}
	botNick := ctx.GetBotNick()
	if botNick == "" {
		botNick = b.BotNick
	}
	if botNick == "" {
		return false
	}
	caseMapping := serverOption(ctx, "CASEMAPPING", "rfc1459")
	cfg := ctx.GetConfig()
	return irc.FoldNick(event.Source.Name, caseMapping) == irc.FoldNick(botNick, caseMapping) && cfg.Bot.Greeting != ""
}

func (b *JoinBehavior) Execute(ctx irc.ChatContextInterface, event *girc.Event) {
	unpriv := ctx.WithoutAdmin()
	_ = core.WithConversation(unpriv, "join", func(turn *core.Turn) {
		// Skip greeting when resuming an existing persisted conversation.
		if turn.Conversation.Len() > 0 {
			return
		}
		observeWithoutTools(turn, turn.GetConfig().Bot.Greeting, false)
	}, nil)
}
