package subagents

import (
	"strings"
	"sync"
	"time"

	"pkdindustries/soulshack/internal/config"
)

// Defaults for a YAML agent that sets no max_concurrent or rate_limit.
const (
	DefaultAgentMaxConcurrent = 4
	DefaultAgentRateBurst     = 4
	DefaultAgentRateInterval  = 2 * time.Second
)

// Limiter enforces one YAML agent's max_concurrent and rate_limit. Every way of
// starting that agent (an IRC trigger or spawn_agent with agent=name) acquires the
// same Limiter, so the limits bound the agent rather than one entry point.
type Limiter struct {
	maxConcurrent int
	burst         int
	interval      time.Duration

	mu       sync.Mutex
	active   int
	tokens   float64
	lastTick time.Time
	inited   bool
}

// NewLimiter builds a Limiter from agent's limits, applying defaults for unset ones.
func NewLimiter(agent config.AgentConfig) *Limiter {
	l := &Limiter{
		maxConcurrent: agent.MaxConcurrent,
		burst:         agent.RateBurst,
		interval:      agent.RateInterval,
	}
	if l.maxConcurrent <= 0 {
		l.maxConcurrent = DefaultAgentMaxConcurrent
	}
	if l.burst <= 0 {
		l.burst = DefaultAgentRateBurst
	}
	if l.interval <= 0 {
		l.interval = DefaultAgentRateInterval
	}
	return l
}

// TryAcquire takes one concurrency slot and one rate token at now. On refusal it
// takes neither and reports "concurrency_limit" or "rate_limit". Every successful
// TryAcquire must be paired with one Release.
func (l *Limiter) TryAcquire(now time.Time) (ok bool, reason string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if !l.inited {
		l.tokens = float64(l.burst)
		l.lastTick = now
		l.inited = true
	} else if elapsed := now.Sub(l.lastTick); elapsed > 0 {
		l.tokens += float64(elapsed) / float64(l.interval)
		if l.tokens > float64(l.burst) {
			l.tokens = float64(l.burst)
		}
		l.lastTick = now
	}

	if l.active >= l.maxConcurrent {
		return false, "concurrency_limit"
	}
	if l.tokens < 1.0 {
		return false, "rate_limit"
	}
	l.tokens -= 1.0
	l.active++
	return true, ""
}

// Release frees the concurrency slot taken by a successful TryAcquire.
func (l *Limiter) Release() {
	l.mu.Lock()
	if l.active > 0 {
		l.active--
	}
	l.mu.Unlock()
}

// ReleaseUnused frees the concurrency slot and refunds the rate token taken by a
// TryAcquire whose launch was rejected before starting the agent.
func (l *Limiter) ReleaseUnused() {
	l.mu.Lock()
	if l.active > 0 {
		l.active--
	}
	if l.inited {
		l.tokens += 1.0
		if l.tokens > float64(l.burst) {
			l.tokens = float64(l.burst)
		}
	}
	l.mu.Unlock()
}

// Active returns the number of runs currently holding a slot.
func (l *Limiter) Active() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.active
}

// LimiterFor returns the shared Limiter for agent, creating it from agent's limits on
// first use. Agents are keyed by case-insensitive name. A nil Tracker has nowhere to
// share one, so it returns a fresh Limiter each call.
func (t *Tracker) LimiterFor(agent config.AgentConfig) *Limiter {
	if t == nil {
		return NewLimiter(agent)
	}
	key := strings.ToLower(strings.TrimSpace(agent.Name))
	t.mu.Lock()
	defer t.mu.Unlock()
	if l, ok := t.limiters[key]; ok {
		return l
	}
	if t.limiters == nil {
		t.limiters = make(map[string]*Limiter)
	}
	l := NewLimiter(agent)
	t.limiters[key] = l
	return l
}
