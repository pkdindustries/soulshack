package behaviors

import (
	"strings"

	"github.com/lrstanley/girc"

	"pkdindustries/soulshack/internal/irc"
)

// ConnectedBehavior joins the configured channel when the bot connects.
type ConnectedBehavior struct{}

func (b *ConnectedBehavior) Name() string {
	return "connected"
}

func (b *ConnectedBehavior) Events() []string {
	return []string{girc.CONNECTED}
}

func (b *ConnectedBehavior) Check(ctx irc.ChatContextInterface, event *girc.Event) bool {
	return true
}

func (b *ConnectedBehavior) Execute(ctx irc.ChatContextInterface, event *girc.Event) {
	cfg := ctx.GetConfig()
	channel := strings.TrimSpace(cfg.Server.Channel)
	if channel == "" {
		ctx.GetLogger().Info("channel_join_skipped", "reason", "no channel configured")
		return
	}
	ctx.GetLogger().Info("channel_joining", "channel", channel)
	if cfg.Server.ChannelKey != "" {
		ctx.JoinWithKey(channel, cfg.Server.ChannelKey)
	} else {
		ctx.Join(channel)
	}
}
