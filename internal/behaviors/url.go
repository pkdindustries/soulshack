package behaviors

import (
	"context"
	"fmt"
	"regexp"
	"sync"
	"time"

	"github.com/lrstanley/girc"

	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/irc"
)

var urlPattern = regexp.MustCompile(`^https?://[^\s]+`)

const (
	defaultURLMaxConcurrent = 4
	defaultURLRateBurst     = 4
	defaultURLRateInterval  = 2 * time.Second
)

// URLBehavior responds to non-addressed channel messages starting with a URL.
// Background observations run unprivileged, bounded by a worker semaphore and
// token-bucket rate limiter, and tracked by System.Go.
type URLBehavior struct {
	// MaxConcurrent caps simultaneous URL observations (default 4).
	MaxConcurrent int
	// RateBurst is the token bucket capacity for URL bursts (default 4).
	RateBurst int
	// RateInterval is the refill interval per token (default 2s).
	RateInterval time.Duration

	now func() time.Time

	mu       sync.Mutex
	active   int
	tokens   float64
	lastTick time.Time
	inited   bool
}

func (b *URLBehavior) Name() string {
	return "url"
}

func (b *URLBehavior) Events() []string {
	return []string{girc.PRIVMSG}
}

func (b *URLBehavior) Check(ctx irc.ChatContextInterface, event *girc.Event) bool {
	cfg := ctx.GetConfig()
	if !cfg.Bot.URLWatcher {
		return false
	}
	if ctx.IsPrivate() || ctx.IsAddressed() {
		return false
	}
	if urlPattern.MatchString(event.Last()) {
		ctx.GetLogger().Info("url_detected")
		return true
	}
	return false
}

func (b *URLBehavior) Execute(ctx irc.ChatContextInterface, event *girc.Event) {
	b.execute(ctx, event)
}

func (b *URLBehavior) tryAcquire() (ok bool, reason string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	maxConcurrent := b.MaxConcurrent
	if maxConcurrent <= 0 {
		maxConcurrent = defaultURLMaxConcurrent
	}
	burst := b.RateBurst
	if burst <= 0 {
		burst = defaultURLRateBurst
	}
	interval := b.RateInterval
	if interval <= 0 {
		interval = defaultURLRateInterval
	}
	nowFn := b.now
	if nowFn == nil {
		nowFn = time.Now
	}

	now := nowFn()
	if !b.inited {
		b.tokens = float64(burst)
		b.lastTick = now
		b.inited = true
	} else if elapsed := now.Sub(b.lastTick); elapsed > 0 {
		b.tokens += float64(elapsed) / float64(interval)
		if b.tokens > float64(burst) {
			b.tokens = float64(burst)
		}
		b.lastTick = now
	}

	if b.active >= maxConcurrent {
		return false, "concurrency_limit"
	}
	if b.tokens < 1.0 {
		return false, "rate_limit"
	}
	b.tokens -= 1.0
	b.active++
	return true, ""
}

func (b *URLBehavior) release() {
	b.mu.Lock()
	if b.active > 0 {
		b.active--
	}
	b.mu.Unlock()
}

// execute runs the observation in an unprivileged, bounded background task tracked
// by sys.Go; the returned channel closes when it finishes (or immediately if skipped).
func (b *URLBehavior) execute(ctx irc.ChatContextInterface, event *girc.Event) <-chan struct{} {
	done := make(chan struct{})
	if ctx.IsPrivate() {
		close(done)
		return done
	}

	if ok, reason := b.tryAcquire(); !ok {
		ctx.GetLogger().Warn("url_observation_dropped", "reason", reason)
		close(done)
		return done
	}

	cfg := ctx.GetConfig()
	silent := cfg.Bot.URLWatcherSilent
	withConversation := core.WithConversation
	if silent {
		withConversation = core.WithDetachedConversation
	}

	// The handler owns event; read it now.
	prompt := fmt.Sprintf("(nick:%s) %s", ctx.GetSource(), event.Last())

	background, cancel := ctx.UnprivilegedBackground(cfg.API.Timeout)
	sys := ctx.GetSystem()

	run := func(runCtx context.Context) {
		defer close(done)
		defer b.release()
		defer cancel()
		if runCtx != nil {
			stop := context.AfterFunc(runCtx, cancel)
			defer stop()
		}
		_ = withConversation(background, "url", func(turn *core.Turn) {
			observe(turn, prompt, silent)
		}, nil)
	}

	if sys != nil {
		if !sys.Go(run) {
			cancel()
			b.release()
			close(done)
		}
		return done
	}

	go run(nil)
	return done
}
