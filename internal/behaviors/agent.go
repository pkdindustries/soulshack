package behaviors

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lrstanley/girc"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/irc"
	"pkdindustries/soulshack/internal/subagents"
)

const (
	defaultAgentMaxConcurrent = 4
	defaultAgentRateBurst     = 4
	defaultAgentRateInterval  = 2 * time.Second
)

type compiledTrigger struct {
	cfg      config.AgentTriggerConfig
	eventCmd string
	matchRe  *regexp.Regexp
}

type triggerMatch struct {
	task            string
	fallthroughFlag bool
	// explicit marks a run someone asked for (a command trigger or an addressed message),
	// as opposed to a passive match on channel traffic.
	explicit bool
}

// AgentBehavior dispatches a YAML-configured agent when an IRC event matches one
// of its triggers. Each matched event launches an unprivileged background run
// via subagents.Launch, bounded by a per-agent semaphore and token-bucket rate limiter.
type AgentBehavior struct {
	agent    config.AgentConfig
	tracker  *subagents.Tracker
	triggers []compiledTrigger
	events   []string

	now func() time.Time

	mu       sync.Mutex
	active   int
	tokens   float64
	lastTick time.Time
	inited   bool
}

var (
	_ Behavior            = (*AgentBehavior)(nil)
	_ FallthroughBehavior = (*AgentBehavior)(nil)
)

// NewAgentBehavior constructs an AgentBehavior for a YAML agent configuration,
// precompiling all trigger regular expressions once.
func NewAgentBehavior(agent config.AgentConfig, tracker *subagents.Tracker) (*AgentBehavior, error) {
	cloned := agent.Clone()
	if strings.TrimSpace(cloned.Name) == "" {
		return nil, errors.New("agent name cannot be empty")
	}

	compiled := make([]compiledTrigger, 0, len(cloned.Triggers))
	seenEvents := make(map[string]bool, len(cloned.Triggers))
	events := make([]string, 0, len(cloned.Triggers))

	for i, trig := range cloned.Triggers {
		eventCmd, err := gircEventForTrigger(trig.EffectiveEvent())
		if err != nil {
			return nil, fmt.Errorf("agent %q trigger[%d]: %w", cloned.Name, i, err)
		}
		var re *regexp.Regexp
		if trig.Match != "" {
			re, err = regexp.Compile(trig.Match)
			if err != nil {
				return nil, fmt.Errorf("agent %q trigger[%d]: invalid match regexp %q: %w", cloned.Name, i, trig.Match, err)
			}
		}
		compiled = append(compiled, compiledTrigger{
			cfg:      trig,
			eventCmd: eventCmd,
			matchRe:  re,
		})
		if !seenEvents[eventCmd] {
			seenEvents[eventCmd] = true
			events = append(events, eventCmd)
		}
	}

	return &AgentBehavior{
		agent:    cloned,
		tracker:  tracker,
		triggers: compiled,
		events:   events,
	}, nil
}

func gircEventForTrigger(event string) (string, error) {
	switch event {
	case "privmsg":
		return girc.PRIVMSG, nil
	case "join":
		return girc.JOIN, nil
	case "mode":
		return girc.MODE, nil
	case "topic":
		return girc.TOPIC, nil
	default:
		return "", fmt.Errorf("unsupported trigger event %q", event)
	}
}

func (b *AgentBehavior) Name() string {
	return "agent:" + b.agent.Name
}

func (b *AgentBehavior) Events() []string {
	return slices.Clone(b.events)
}

func (b *AgentBehavior) Check(ctx irc.ChatContextInterface, event *girc.Event) bool {
	_, ok := b.matchTrigger(ctx, event)
	return ok
}

func (b *AgentBehavior) ShouldFallthrough(ctx irc.ChatContextInterface, event *girc.Event) bool {
	m, ok := b.matchTrigger(ctx, event)
	return ok && m.fallthroughFlag
}

func (b *AgentBehavior) Execute(ctx irc.ChatContextInterface, event *girc.Event) {
	b.execute(ctx, event)
}

// execute evaluates triggers purely against (ctx, event), enforces per-agent
// concurrency and rate limits, and launches the agent via subagents.Launch.
// The returned channel closes when the background agent finishes (or immediately
// if the event did not match, was dropped, or failed to launch).
func (b *AgentBehavior) execute(ctx irc.ChatContextInterface, event *girc.Event) <-chan struct{} {
	done := make(chan struct{})
	match, ok := b.matchTrigger(ctx, event)
	if !ok {
		close(done)
		return done
	}

	if acquired, reason := b.tryAcquire(); !acquired {
		ctx.GetLogger().Warn("agent_trigger_dropped", "agent", b.agent.Name, "reason", reason)
		b.notifyRefused(ctx, match)
		close(done)
		return done
	}

	res, err := subagents.Launch(ctx, b.tracker, subagents.LaunchRequest{
		Task:           match.task,
		Label:          b.agent.Name,
		Model:          b.agent.Model,
		Prompt:         b.agent.Prompt,
		ThinkingEffort:  b.agent.ThinkingEffort,
		MaxTokens:       b.agent.MaxTokens,
		Temperature:     b.agent.Temperature,
		TopP:            b.agent.TopP,
		TopK:            b.agent.TopK,
		MinP:            b.agent.MinP,
		PresencePenalty: b.agent.PresencePenalty,
		Tools:           b.agent.Tools,
		RestrictTools:  true,
		Registry:       ctx.GetSystem().GetAgentToolRegistry(b.agent.Name),
		Timeout:        b.agent.Timeout,
		Memory:         b.agent.EffectiveMemory(),
		Reply:          b.agent.EffectiveReply(),
		Announce:       false,
		OnFinish:       b.release,
	})
	if err != nil {
		ctx.GetLogger().Warn("agent_trigger_failed", "agent", b.agent.Name, "error", err)
		b.notifyRefused(ctx, match)
		close(done)
		return done
	}
	if res.Done != nil {
		return res.Done
	}
	close(done)
	return done
}

// notifyRefused tells the requester their run did not start. Only explicit requests
// are answered: a passive trigger that matches ordinary chatter must not turn a
// rate limit into a line per message, and silent agents never speak.
func (b *AgentBehavior) notifyRefused(ctx irc.ChatContextInterface, match triggerMatch) {
	if !match.explicit || b.agent.EffectiveReply() == "silent" {
		return
	}
	ctx.Reply(fmt.Sprintf("%s is busy right now; try again shortly.", b.agent.Name))
}

func (b *AgentBehavior) tryAcquire() (ok bool, reason string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	maxConcurrent := b.agent.MaxConcurrent
	if maxConcurrent <= 0 {
		maxConcurrent = defaultAgentMaxConcurrent
	}
	burst := b.agent.RateBurst
	if burst <= 0 {
		burst = defaultAgentRateBurst
	}
	interval := b.agent.RateInterval
	if interval <= 0 {
		interval = defaultAgentRateInterval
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

func (b *AgentBehavior) release() {
	b.mu.Lock()
	if b.active > 0 {
		b.active--
	}
	b.mu.Unlock()
}

// matchTrigger is pure and stateless: it never mutates b and is safe to call
// concurrently from Check, Execute, and ShouldFallthrough across events.
func (b *AgentBehavior) matchTrigger(ctx irc.ChatContextInterface, event *girc.Event) (triggerMatch, bool) {
	if ctx == nil || event == nil {
		return triggerMatch{}, false
	}
	for _, ct := range b.triggers {
		if task, ok := matchSingleTrigger(ct, ctx, event); ok {
			return triggerMatch{
				task:            task,
				fallthroughFlag: ct.cfg.Fallthrough,
				explicit:        ct.eventCmd == girc.PRIVMSG && (ct.cfg.Command != "" || ctx.IsAddressed()),
			}, true
		}
	}
	return triggerMatch{}, false
}

func matchSingleTrigger(ct compiledTrigger, ctx irc.ChatContextInterface, event *girc.Event) (string, bool) {
	if event.Command != ct.eventCmd {
		return "", false
	}

	// Private policy: private messages are rejected unless explicitly allowed;
	// explicit Private matches the exact boolean value.
	if ct.cfg.Private != nil {
		if ctx.IsPrivate() != *ct.cfg.Private {
			return "", false
		}
	} else if ctx.IsPrivate() {
		return "", false
	}

	caseMapping := serverOption(ctx, "CASEMAPPING", "rfc1459")

	// Channel allowlist (case-folded).
	if len(ct.cfg.Channels) > 0 {
		if ctx.IsPrivate() {
			return "", false
		}
		channel := eventChannel(ctx, event)
		if channel == "" {
			return "", false
		}
		folded := irc.FoldNick(channel, caseMapping)
		matchedChannel := false
		for _, allowed := range ct.cfg.Channels {
			if irc.FoldNick(allowed, caseMapping) == folded {
				matchedChannel = true
				break
			}
		}
		if !matchedChannel {
			return "", false
		}
	}

	// Sender hostmask allowlist (fail-closed when non-empty).
	if len(ct.cfg.From) > 0 {
		if event.Source == nil {
			return "", false
		}
		if !irc.CheckAdmin(event.Source.String(), ct.cfg.From) {
			return "", false
		}
	}

	// Addressed filter.
	if ct.cfg.Addressed != nil && ctx.IsAddressed() != *ct.cfg.Addressed {
		return "", false
	}

	source := ctx.GetSource()
	if source == "" && event.Source != nil {
		source = event.Source.Name
	}

	switch ct.eventCmd {
	case girc.PRIVMSG:
		rawMsg := event.Last()
		if ct.cfg.Command != "" {
			cmdText := strings.TrimSpace(rawMsg)
			if ctx.IsAddressed() {
				if rest, ok := irc.StripAddressed(cmdText, ctx.GetBotNick(), caseMapping); ok {
					cmdText = rest
				}
			}
			argText, ok := matchCommandPrefix(cmdText, ct.cfg.Command)
			if !ok {
				return "", false
			}
			if ct.matchRe != nil && !ct.matchRe.MatchString(argText) {
				return "", false
			}
			if argText == "" {
				return ct.cfg.Command, true
			}
			return argText, true
		}

		matchTarget := rawMsg
		if ct.cfg.Addressed != nil && *ct.cfg.Addressed {
			if rest, ok := irc.StripAddressed(rawMsg, ctx.GetBotNick(), caseMapping); ok {
				matchTarget = rest
			}
		}
		if ct.matchRe != nil && !ct.matchRe.MatchString(matchTarget) {
			return "", false
		}
		if strings.TrimSpace(rawMsg) == "" {
			return "", false
		}
		if source != "" {
			return fmt.Sprintf("(nick:%s) %s", source, rawMsg), true
		}
		return rawMsg, true

	case girc.TOPIC:
		if len(event.Params) < 2 || !girc.IsValidChannel(event.Params[0]) {
			return "", false
		}
		if ct.matchRe != nil && !ct.matchRe.MatchString(event.Last()) {
			return "", false
		}
		if source != "" {
			return fmt.Sprintf("(nick:%s) TOPIC %s", source, strings.Join(event.Params, " ")), true
		}
		return fmt.Sprintf("TOPIC %s", strings.Join(event.Params, " ")), true

	case girc.JOIN:
		if len(event.Params) < 1 || !girc.IsValidChannel(event.Params[0]) {
			return "", false
		}
		if ct.cfg.TargetSelf {
			if event.Source == nil {
				return "", false
			}
			botNick := ctx.GetBotNick()
			if botNick == "" {
				return "", false
			}
			if irc.FoldNick(event.Source.Name, caseMapping) != irc.FoldNick(botNick, caseMapping) {
				return "", false
			}
		}
		if source != "" {
			return fmt.Sprintf("(nick:%s) JOIN %s", source, strings.Join(event.Params, " ")), true
		}
		return fmt.Sprintf("JOIN %s", strings.Join(event.Params, " ")), true

	case girc.MODE:
		if len(event.Params) < 2 || !girc.IsValidChannel(event.Params[0]) {
			return "", false
		}
		if !matchModeTrigger(ctx, event, ct.cfg.Mode, ct.cfg.TargetSelf, caseMapping) {
			return "", false
		}
		if source != "" {
			return fmt.Sprintf("(nick:%s) MODE %s", source, strings.Join(event.Params, " ")), true
		}
		return fmt.Sprintf("MODE %s", strings.Join(event.Params, " ")), true

	default:
		return "", false
	}
}

func eventChannel(ctx irc.ChatContextInterface, event *girc.Event) string {
	if event != nil && len(event.Params) > 0 && girc.IsValidChannel(event.Params[0]) {
		return event.Params[0]
	}
	if ctx != nil {
		if key := ctx.GetConversationKey(); girc.IsValidChannel(key) {
			return key
		}
	}
	return ""
}

func matchCommandPrefix(text, cmd string) (string, bool) {
	if cmd == "" || len(text) < len(cmd) {
		return "", false
	}
	if !strings.EqualFold(text[:len(cmd)], cmd) {
		return "", false
	}
	rest := text[len(cmd):]
	if rest != "" {
		r, _ := utf8.DecodeRuneInString(rest)
		if !unicode.IsSpace(r) {
			return "", false
		}
	}
	return strings.TrimSpace(rest), true
}

func matchModeTrigger(ctx irc.ChatContextInterface, event *girc.Event, modeFilter string, targetSelf bool, caseMapping string) bool {
	if modeFilter == "" && !targetSelf {
		return true
	}

	channelModes := girc.NewCModes(
		serverOption(ctx, "CHANMODES", girc.ModeDefaults),
		serverOption(ctx, "PREFIX", girc.DefaultPrefixes),
	)
	parsed := channelModes.Parse(event.Params[1], event.Params[2:])
	if len(parsed) == 0 {
		return false
	}

	var foldedBot string
	if targetSelf {
		botNick := ctx.GetBotNick()
		if botNick == "" {
			return false
		}
		foldedBot = irc.FoldNick(botNick, caseMapping)
	}

	if modeFilter == "" {
		for _, m := range parsed {
			if _, target, ok := strings.Cut(m.String(), " "); ok && irc.FoldNick(target, caseMapping) == foldedBot {
				return true
			}
		}
		return false
	}

	sign := modeFilter[:1]
	wantFlags := make([]string, 0, len(modeFilter)-1)
	for i := 1; i < len(modeFilter); i++ {
		wantFlags = append(wantFlags, sign+modeFilter[i:i+1])
	}

	for _, want := range wantFlags {
		found := false
		for _, m := range parsed {
			if m.Short() != want {
				continue
			}
			if targetSelf {
				_, target, ok := strings.Cut(m.String(), " ")
				if !ok || irc.FoldNick(target, caseMapping) != foldedBot {
					continue
				}
			}
			found = true
			break
		}
		if !found {
			return false
		}
	}
	return true
}
