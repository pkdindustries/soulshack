package behaviors

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lrstanley/girc"

	"pkdindustries/soulshack/internal/irc"
)

const defaultMaxNickRetries = 5

// NickErrorBehavior handles nick-already-in-use, nick-collision and nick-unavailable errors by attempting fallback nicks
// before escalating to a fatal error if retries are exhausted. The retry budget is
// per registration: a successful welcome (RPL_WELCOME) resets it.
type NickErrorBehavior struct {
	MaxRetries int

	mu       sync.Mutex
	attempts int
}

func (b *NickErrorBehavior) Name() string {
	return "nick_error"
}

func (b *NickErrorBehavior) Events() []string {
	// 436 (collision) and 437 (temporarily unavailable, e.g. held after a split or by
	// services) refuse the nick just like 433; unhandled, registration never completes.
	return []string{girc.ERR_NICKNAMEINUSE, girc.ERR_NICKCOLLISION, girc.ERR_UNAVAILRESOURCE, girc.RPL_WELCOME}
}

func (b *NickErrorBehavior) Check(ctx irc.ChatContextInterface, event *girc.Event) bool {
	// 437 for a channel belongs to ChannelErrorBehavior, not NickErrorBehavior.
	if event != nil && event.Command == girc.ERR_UNAVAILRESOURCE && len(event.Params) > 1 && irc.IsChannel(event.Params[1]) {
		return false
	}
	return true
}

func (b *NickErrorBehavior) Execute(ctx irc.ChatContextInterface, event *girc.Event) {
	if event != nil && event.Command == girc.RPL_WELCOME {
		b.mu.Lock()
		b.attempts = 0
		b.mu.Unlock()
		return
	}

	// 437 is also sent for a channel that is temporarily unavailable to JOIN; that is
	// not about the nick.
	if event != nil && event.Command == girc.ERR_UNAVAILRESOURCE && len(event.Params) > 1 && irc.IsChannel(event.Params[1]) {
		ctx.GetLogger().Warn("channel_unavailable", "channel", event.Params[1])
		return
	}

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

const (
	channelRejoinBaseDelay = 30 * time.Second
	channelRejoinMaxDelay  = 10 * time.Minute
)

// channelRejoinCodes are join failures that can clear on their own (a slot frees up,
// an invite or unban arrives, a channel that could not be created or was temporarily
// unavailable becomes available), so the primary channel is retried with backoff.
var channelRejoinCodes = map[string]bool{
	girc.ERR_NOSUCHCHANNEL:   true,
	girc.ERR_UNAVAILRESOURCE: true,
	girc.ERR_CHANNELISFULL:   true,
	girc.ERR_INVITEONLYCHAN:  true,
	girc.ERR_BANNEDFROMCHAN:  true,
}

// ChannelErrorBehavior handles channel join failure errors.
// Errors for non-configured channels are only logged. For the configured primary channel
// a bad key is fatal, and no-such-channel/unavailable/full/invite-only/banned failures schedule a rejoin with backoff
// so the bot does not sit connected in no channel.
type ChannelErrorBehavior struct {
	// RetryDelay overrides the rejoin backoff (attempt starts at 1), for tests.
	RetryDelay func(attempt int) time.Duration

	mu       sync.Mutex
	attempts int
	pending  bool
	lastFail time.Time
}

var channelErrorReasons = map[string]string{
	girc.ERR_NOSUCHCHANNEL:   "channel does not exist",
	girc.ERR_UNAVAILRESOURCE: "channel is temporarily unavailable",
	girc.ERR_CHANNELISFULL:   "channel is full",
	girc.ERR_INVITEONLYCHAN:  "channel is invite-only",
	girc.ERR_BANNEDFROMCHAN:  "banned from channel",
	girc.ERR_BADCHANNELKEY:   "bad channel key",
}

func (b *ChannelErrorBehavior) Name() string {
	return "channel_error"
}

func (b *ChannelErrorBehavior) Events() []string {
	return []string{
		girc.ERR_NOSUCHCHANNEL,
		girc.ERR_UNAVAILRESOURCE,
		girc.ERR_CHANNELISFULL,
		girc.ERR_INVITEONLYCHAN,
		girc.ERR_BANNEDFROMCHAN,
		girc.ERR_BADCHANNELKEY,
	}
}

func (b *ChannelErrorBehavior) Check(ctx irc.ChatContextInterface, event *girc.Event) bool {
	// 437 is shared between nicks and channels; NickErrorBehavior handles nick 437.
	if event != nil && event.Command == girc.ERR_UNAVAILRESOURCE && (len(event.Params) <= 1 || !irc.IsChannel(event.Params[1])) {
		return false
	}
	return true
}

func (b *ChannelErrorBehavior) Execute(ctx irc.ChatContextInterface, event *girc.Event) {
	if event != nil && event.Command == girc.ERR_UNAVAILRESOURCE && (len(event.Params) <= 1 || !irc.IsChannel(event.Params[1])) {
		return
	}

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

	caseMapping := serverOption(ctx, "CASEMAPPING", "rfc1459")
	isPrimary := configuredChannel != "" && irc.FoldNick(channel, caseMapping) == irc.FoldNick(configuredChannel, caseMapping)
	ctx.GetLogger().Error("channel_join_failed",
		"channel", channel,
		"code", code,
		"reason", reason,
		"primary_channel", isPrimary,
	)

	if !isPrimary {
		return
	}
	if code == girc.ERR_BADCHANNELKEY {
		ctx.FatalError(fmt.Errorf("cannot join %s: %s", channel, reason))
		return
	}
	if channelRejoinCodes[code] {
		b.scheduleRejoin(ctx, configuredChannel)
	}
}

// scheduleRejoin retries the primary channel after a backoff, one pending retry at a time.
// A failed retry produces another join error, which schedules the next one.
func (b *ChannelErrorBehavior) scheduleRejoin(ctx irc.ChatContextInterface, channel string) {
	sys := ctx.GetSystem()
	if sys == nil {
		return
	}

	b.mu.Lock()
	if b.pending {
		b.mu.Unlock()
		return
	}
	now := time.Now()
	// A long quiet spell means the last retry got in; start the backoff over.
	if !b.lastFail.IsZero() && now.Sub(b.lastFail) > channelRejoinMaxDelay+channelRejoinMaxDelay/2 {
		b.attempts = 0
	}
	b.lastFail = now
	b.attempts++
	attempt := b.attempts
	b.pending = true
	b.mu.Unlock()

	delay := channelRejoinDelay(attempt)
	if b.RetryDelay != nil {
		delay = b.RetryDelay(attempt)
	}
	logger := ctx.GetLogger()
	logger.Info("channel_rejoin_scheduled", "channel", channel, "attempt", attempt, "delay", delay.String())

	clearPending := func() {
		b.mu.Lock()
		b.pending = false
		b.mu.Unlock()
	}
	if !sys.Go(func(runCtx context.Context) {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-runCtx.Done():
			clearPending()
			return
		case <-timer.C:
		}
		clearPending()

		// Read the key fresh: the config may have changed while waiting.
		key := ""
		if cfg := sys.GetConfig(); cfg != nil && cfg.Server != nil {
			key = cfg.Server.ChannelKey
		}
		logger.Info("channel_rejoining", "channel", channel, "attempt", attempt)
		if key != "" {
			ctx.JoinWithKey(channel, key)
		} else {
			ctx.Join(channel)
		}
	}) {
		clearPending()
	}
}

func channelRejoinDelay(attempt int) time.Duration {
	delay := channelRejoinBaseDelay
	for i := 1; i < attempt; i++ {
		delay *= 2
		if delay >= channelRejoinMaxDelay {
			return channelRejoinMaxDelay
		}
	}
	return delay
}
