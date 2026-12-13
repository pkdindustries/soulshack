package config

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// AgentTriggerConfig defines an IRC event condition that invokes a configured agent.
type AgentTriggerConfig struct {
	Event       string   // "privmsg" (default if Command, Match, or Addressed set), "join", "mode", "topic"
	Match       string   // Go regexp matched against message/topic text
	Command     string   // Direct command prefix on privmsg, e.g. "!research"
	Addressed   *bool    // nil = any, false = require non-addressed, true = require addressed
	Private     *bool    // nil = default false (channel-only unless explicitly true)
	Channels    []string // optional channel allowlist
	From        []string // optional sender hostmask allowlist
	Mode        string   // for event == "mode", e.g. "+o"
	TargetSelf  bool     // for event == "mode" or "join"
	Fallthrough bool     // if true, allow subsequent behaviors/agents to also process the event
}

// EffectiveEvent returns the trigger's event type, inferring "privmsg" when
// Event is empty and at least one privmsg selector (Command, Match, or Addressed) is set.
func (t AgentTriggerConfig) EffectiveEvent() string {
	if t.Event != "" {
		return t.Event
	}
	if t.Command != "" || t.Match != "" || t.Addressed != nil {
		return "privmsg"
	}
	return ""
}

// AllowsPrivate reports whether the trigger may fire on private messages.
func (t AgentTriggerConfig) AllowsPrivate() bool {
	return t.Private != nil && *t.Private
}

// Clone returns a deep copy of t.
func (t AgentTriggerConfig) Clone() AgentTriggerConfig {
	cp := t
	if t.Addressed != nil {
		v := *t.Addressed
		cp.Addressed = &v
	}
	if t.Private != nil {
		v := *t.Private
		cp.Private = &v
	}
	cp.Channels = slices.Clone(t.Channels)
	cp.From = slices.Clone(t.From)
	return cp
}

// AgentConfig defines a YAML-configured agent that can be triggered by IRC events
// and/or delegated to via spawn_agent.
type AgentConfig struct {
	Name            string
	Description     string
	Model           string
	Prompt          string
	ThinkingEffort  string
	MaxTokens       int
	Temperature     *float32
	TopP            *float64
	TopK            *int
	MinP            *float64
	PresencePenalty *float64
	Tools           []string // explicit allowlist (tool names, path.Match globs, or tool paths); empty/omitted = ZERO tools
	Timeout        time.Duration
	MaxConcurrent  int
	RateBurst      int
	RateInterval   time.Duration
	Memory         string // "" or "scratch" (default) | "channel"
	Reply          string // "" or "relay" (default) | "direct" | "silent"
	Delegate       *bool  // nil = default true; false disables spawn_agent(agent=name)
	Triggers       []AgentTriggerConfig
}

// AllowsDelegation reports whether this agent can be spawned by name via spawn_agent.
func (a AgentConfig) AllowsDelegation() bool {
	return a.Delegate == nil || *a.Delegate
}

// EffectiveMemory returns the agent's memory mode, defaulting to "scratch".
func (a AgentConfig) EffectiveMemory() string {
	if a.Memory == "" {
		return "scratch"
	}
	return a.Memory
}

// EffectiveReply returns the agent's reply delivery mode, defaulting to "relay".
func (a AgentConfig) EffectiveReply() string {
	if a.Reply == "" {
		return "relay"
	}
	return a.Reply
}

// Clone returns a deep copy of a.
func (a AgentConfig) Clone() AgentConfig {
	cp := a
	if a.Temperature != nil {
		v := *a.Temperature
		cp.Temperature = &v
	}
	if a.TopP != nil {
		v := *a.TopP
		cp.TopP = &v
	}
	if a.TopK != nil {
		v := *a.TopK
		cp.TopK = &v
	}
	if a.MinP != nil {
		v := *a.MinP
		cp.MinP = &v
	}
	if a.PresencePenalty != nil {
		v := *a.PresencePenalty
		cp.PresencePenalty = &v
	}
	if a.Delegate != nil {
		v := *a.Delegate
		cp.Delegate = &v
	}
	cp.Tools = slices.Clone(a.Tools)
	if a.Triggers != nil {
		cp.Triggers = make([]AgentTriggerConfig, len(a.Triggers))
		for i, trig := range a.Triggers {
			cp.Triggers[i] = trig.Clone()
		}
	}
	return cp
}

func cloneAgents(agents []AgentConfig) []AgentConfig {
	if agents == nil {
		return nil
	}
	out := make([]AgentConfig, len(agents))
	for i, a := range agents {
		out[i] = a.Clone()
	}
	return out
}

// AgentByName returns a cloned copy of the named agent (case-insensitive, trimmed).
func (c *Configuration) AgentByName(name string) (*AgentConfig, bool) {
	if c == nil {
		return nil, false
	}
	target := strings.TrimSpace(name)
	if target == "" {
		return nil, false
	}
	for i := range c.Agents {
		if strings.EqualFold(c.Agents[i].Name, target) {
			cp := c.Agents[i].Clone()
			return &cp, true
		}
	}
	return nil, false
}

// ParseRateLimit parses a "<burst>/<interval>" string (e.g. "4/8s") into positive burst and interval values.
func ParseRateLimit(spec string) (int, time.Duration, error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return 0, 0, errors.New("rate_limit cannot be empty; use <burst>/<interval> (e.g. 4/8s)")
	}
	if hasSpaceOrControl(trimmed) {
		return 0, 0, fmt.Errorf("invalid rate_limit %q: cannot contain whitespace or control characters", spec)
	}
	burstStr, intervalStr, ok := strings.Cut(trimmed, "/")
	if !ok || burstStr == "" || intervalStr == "" || strings.Contains(intervalStr, "/") {
		return 0, 0, fmt.Errorf("invalid rate_limit %q: must use <burst>/<interval> format (e.g. 4/8s)", spec)
	}
	burst, err := strconv.Atoi(burstStr)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid rate_limit %q: burst must be an integer: %w", spec, err)
	}
	interval, err := time.ParseDuration(intervalStr)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid rate_limit %q: invalid interval: %w", spec, err)
	}
	if burst <= 0 {
		return 0, 0, fmt.Errorf("invalid rate_limit %q: burst must be positive, got %d", spec, burst)
	}
	if interval <= 0 {
		return 0, 0, fmt.Errorf("invalid rate_limit %q: interval must be positive, got %s", spec, interval)
	}
	return burst, interval, nil
}
