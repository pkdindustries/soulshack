// Package subagents runs background child agents whose reports arrive as later turns.
package subagents

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"pkdindustries/soulshack/internal/core"
)

type runningAgent struct {
	info     core.AgentInfo
	cancel   context.CancelFunc
	canceled bool
	// capped runs (spawn_agent) count against the subagent caps; trigger-launched
	// YAML agents are bounded by their own limiter instead and do not.
	capped bool
}

// Tracker holds the process-wide set of running children.
type Tracker struct {
	mu      sync.Mutex
	next    uint64
	running map[uint64]*runningAgent
	// limiters holds each YAML agent's shared concurrency and rate limiter, by lowercased name.
	limiters map[string]*Limiter
}

var _ core.Agents = (*Tracker)(nil)

// NewTracker returns an empty Tracker.
func NewTracker() *Tracker {
	return &Tracker{running: make(map[uint64]*runningAgent)}
}

// List returns the running children, oldest first.
func (t *Tracker) List() []core.AgentInfo {
	t.mu.Lock()
	defer t.mu.Unlock()

	agents := make([]core.AgentInfo, 0, len(t.running))
	for _, entry := range t.running {
		agents = append(agents, entry.info)
	}
	sort.Slice(agents, func(i, j int) bool { return agents[i].Started.Before(agents[j].Started) })
	return agents
}

// CancelSession cancels all active subagents belonging to session (e.g. on /clear)
// and returns the number of subagents canceled.
func (t *Tracker) CancelSession(session string) int {
	t.mu.Lock()
	var cancels []context.CancelFunc
	for _, entry := range t.running {
		if entry.info.Conversation == session && !entry.canceled {
			entry.canceled = true
			if entry.cancel != nil {
				cancels = append(cancels, entry.cancel)
			}
		}
	}
	t.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	return len(cancels)
}

// CancelAll cancels every active subagent across all sessions and returns
// the number of subagents canceled.
func (t *Tracker) CancelAll() int {
	t.mu.Lock()
	var cancels []context.CancelFunc
	for _, entry := range t.running {
		if !entry.canceled {
			entry.canceled = true
			if entry.cancel != nil {
				cancels = append(cancels, entry.cancel)
			}
		}
	}
	t.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	return len(cancels)
}

// admit atomically checks the caps and records a child with its cancel func. Caps <= 0 are
// unlimited. Only capped children are checked against, or counted toward, the caps.
func (t *Tracker) admit(info core.AgentInfo, capped bool, max, maxPerChat int, cancel context.CancelFunc) (uint64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if capped {
		total, here := 0, 0
		for _, other := range t.running {
			if !other.capped {
				continue
			}
			total++
			if other.info.Conversation == info.Conversation {
				here++
			}
		}
		if max > 0 && total >= max {
			return 0, fmt.Errorf("%d agents are already running, which is the limit; wait for one to report back", max)
		}
		if maxPerChat > 0 && here >= maxPerChat {
			return 0, fmt.Errorf("%d agents are already running for this conversation, which is the limit; wait for one to report back", maxPerChat)
		}
	}

	id := t.next
	t.next++
	t.running[id] = &runningAgent{info: info, cancel: cancel, capped: capped}
	return id, nil
}

func (t *Tracker) forget(id uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.running, id)
}

// Report describes the children running for conversation. Other conversations'
// children are only counted, never described.
func Report(agents core.Agents, conversation string, now time.Time) string {
	var here []string
	elsewhere := 0
	if agents != nil {
		for _, info := range agents.List() {
			if info.Conversation != conversation {
				elsewhere++
				continue
			}
			here = append(here, fmt.Sprintf("%s (for %s, %s)",
				info.Label, info.Source, now.Sub(info.Started).Round(time.Second)))
		}
	}

	others := ""
	switch {
	case elsewhere == 1:
		others = " 1 agent is working for another conversation."
	case elsewhere > 1:
		others = fmt.Sprintf(" %d agents are working for other conversations.", elsewhere)
	}

	if len(here) == 0 {
		return strings.TrimSpace("No agents are working for this conversation." + others)
	}
	return strings.TrimSpace(fmt.Sprintf("%d working: %s.%s", len(here), strings.Join(here, "; "), others))
}
