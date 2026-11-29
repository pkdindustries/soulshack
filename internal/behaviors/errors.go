package behaviors

import (
	"fmt"
	"strings"
	"sync"

	"github.com/lrstanley/girc"

	"pkdindustries/soulshack/internal/irc"
)

const defaultMaxNickRetries = 5

// NickErrorBehavior handles nick-already-in-use errors by attempting fallback nicks
// before escalating to a fatal error if retries are exhausted.
type NickErrorBehavior struct {
	MaxRetries int

	mu       sync.Mutex
	attempts int
}

func (b *NickErrorBehavior) Name() string {
	return "nick_error"
}

func (b *NickErrorBehavior) Events() []string {
	return []string{girc.ERR_NICKNAMEINUSE}
}

func (b *NickErrorBehavior) Check(ctx irc.ChatContextInterface, event *girc.Event) bool {
	return true
}

func (b *NickErrorBehavior) Execute(ctx irc.ChatContextInterface, event *girc.Event) {
	cfg := ctx.GetConfig()
	colliding := cfg.Server.Nick
	if event != nil && len(event.Params) > 1 && event.Params[1] != "" {
		colliding = event.Params[1]
	}

	b.mu.Lock()
	maxRetries := b.MaxRetries
	if maxRetries <= 0 {
		maxRetries = defaultMaxNickRetries
	}
	b.attempts++
	attempt := b.attempts
	b.mu.Unlock()

	if attempt > maxRetries {
		ctx.GetLogger().Error("nick_in_use_exhausted", "nick", colliding, "attempts", attempt-1)
		ctx.FatalError(fmt.Errorf("nick %q is already in use after %d fallback attempts", cfg.Server.Nick, maxRetries))
		return
	}

	fallback := colliding + "_"
	ctx.GetLogger().Warn("nick_in_use", "nick", colliding, "fallback_nick", fallback, "attempt", attempt, "max_attempts", maxRetries)
	ctx.Nick(fallback)
}

// ChannelErrorBehavior handles channel join failure errors.
// Recoverable errors and errors for non-configured channels are logged cleanly without
// terminating the process; a bad key for the configured primary channel is treated as fatal.
type ChannelErrorBehavior struct{}

var channelErrorReasons = map[string]string{
	girc.ERR_NOSUCHCHANNEL:  "channel does not exist",
	girc.ERR_CHANNELISFULL:  "channel is full",
	girc.ERR_INVITEONLYCHAN: "channel is invite-only",
	girc.ERR_BANNEDFROMCHAN: "banned from channel",
	girc.ERR_BADCHANNELKEY:  "bad channel key",
}

func (b *ChannelErrorBehavior) Name() string {
	return "channel_error"
}

func (b *ChannelErrorBehavior) Events() []string {
	return []string{
		girc.ERR_NOSUCHCHANNEL,
		girc.ERR_CHANNELISFULL,
		girc.ERR_INVITEONLYCHAN,
		girc.ERR_BANNEDFROMCHAN,
		girc.ERR_BADCHANNELKEY,
	}
}

func (b *ChannelErrorBehavior) Check(ctx irc.ChatContextInterface, event *girc.Event) bool {
	return true
}

func (b *ChannelErrorBehavior) Execute(ctx irc.ChatContextInterface, event *girc.Event) {
	cfg := ctx.GetConfig()
	configuredChannel := strings.TrimSpace(cfg.Server.Channel)
	channel := configuredChannel
	if event != nil && len(event.Params) > 1 && event.Params[1] != "" {
		channel = event.Params[1]
	}

	code := ""
	if event != nil {
		code = event.Command
	}
	reason := channelErrorReasons[code]
	if reason == "" {
		reason = "channel join error"
	}

	isPrimary := configuredChannel != "" && strings.EqualFold(channel, configuredChannel)
	ctx.GetLogger().Error("channel_join_failed",
		"channel", channel,
		"code", code,
		"reason", reason,
		"primary_channel", isPrimary,
	)

	if isPrimary && code == girc.ERR_BADCHANNELKEY {
		ctx.FatalError(fmt.Errorf("cannot join %s: %s", channel, reason))
	}
}
