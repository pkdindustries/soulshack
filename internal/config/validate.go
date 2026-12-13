package config

import (
	"errors"
	"fmt"
	"math"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode"

	pollyllm "github.com/alexschlessinger/pollytool/llm"
)

// MinChunkMax is the smallest positive chunkmax safe for IRC framing and ellipsis truncation.
const MinChunkMax = 4

// Validate checks that c is structurally complete and all fields hold valid values.
func (c *Configuration) Validate() error {
	if c == nil {
		return errors.New("configuration is nil")
	}
	if c.Server == nil {
		return errors.New("server configuration is missing")
	}
	if c.Bot == nil {
		return errors.New("bot configuration is missing")
	}
	if c.Model == nil {
		return errors.New("model configuration is missing")
	}
	if c.Session == nil {
		return errors.New("session configuration is missing")
	}
	if c.API == nil {
		return errors.New("api configuration is missing")
	}

	var errs []error

	// Server validation
	if c.Server.Server != "" || c.Server.Port != 0 {
		if err := ValidatePort(c.Server.Port); err != nil {
			errs = append(errs, fmt.Errorf("invalid port: %w", err))
		}
	}
	if c.Server.Server != "" {
		// "soulshack" instead of "#soulshack" is refused by the server (403) and would
		// leave the bot connected in no channel; spaces/commas/control chars are also
		// invalid in IRC channel names.
		if c.Server.Channel != "" {
			if err := ValidateChannel(c.Server.Channel); err != nil {
				errs = append(errs, fmt.Errorf("invalid channel %q: %w", c.Server.Channel, err))
			}
		}
		if strings.TrimSpace(c.Server.Nick) == "" {
			errs = append(errs, errors.New("invalid nick: cannot be empty"))
		} else if hasSpaceOrControl(c.Server.Nick) {
			errs = append(errs, errors.New("invalid nick: cannot contain whitespace or control characters"))
		}
	}

	// Bot validation
	if err := ValidateLogLevel(c.Bot.LogLevel); err != nil {
		errs = append(errs, fmt.Errorf("invalid loglevel: %w", err))
	}
	if err := ValidateLogFormat(c.Bot.LogFormat); err != nil {
		errs = append(errs, fmt.Errorf("invalid logformat: %w", err))
	}
	for _, mask := range c.Bot.Admins {
		if err := ValidateAdminMask(mask); err != nil {
			errs = append(errs, fmt.Errorf("invalid admin hostmask %q: %w", mask, err))
		}
	}
	for _, tool := range c.Bot.Tools {
		if strings.TrimSpace(tool) == "" {
			errs = append(errs, errors.New("invalid tool: entries cannot be empty (check for a trailing comma or unset variable)"))
			break
		}
	}
	for _, dir := range c.Bot.ToolDirs {
		// A blank entry would resolve to the working directory and open /tools add to all of it.
		if strings.TrimSpace(dir) == "" {
			errs = append(errs, errors.New("invalid tooldir: entries cannot be empty (check for a trailing comma or unset variable)"))
			break
		}
	}
	if c.Bot.SubagentTimeout < 0 || (c.Bot.Subagents && c.Bot.SubagentTimeout <= 0) {
		if err := ValidateSubagentTimeout(c.Bot.SubagentTimeout); err != nil {
			errs = append(errs, fmt.Errorf("invalid subagenttimeout: %w", err))
		}
	}
	if err := ValidateSubagentMax(c.Bot.SubagentMax); err != nil {
		errs = append(errs, fmt.Errorf("invalid subagentmax: %w", err))
	}
	if err := ValidateSubagentMaxPerChat(c.Bot.SubagentMaxPerChat); err != nil {
		errs = append(errs, fmt.Errorf("invalid subagentmaxperchat: %w", err))
	}

	// Model validation
	if err := ValidateMaxTokens(c.Model.MaxTokens); err != nil {
		errs = append(errs, fmt.Errorf("invalid maxtokens: %w", err))
	}
	if err := ValidateTemperature(float64(c.Model.Temperature)); err != nil {
		errs = append(errs, fmt.Errorf("invalid temperature: %w", err))
	}
	if err := ValidateTopP(c.Model.TopP); err != nil {
		errs = append(errs, fmt.Errorf("invalid topp: %w", err))
	}
	if err := ValidateTopK(c.Model.TopK); err != nil {
		errs = append(errs, fmt.Errorf("invalid topk: %w", err))
	}
	if err := ValidateMinP(c.Model.MinP); err != nil {
		errs = append(errs, fmt.Errorf("invalid minp: %w", err))
	}
	if err := ValidatePresencePenalty(c.Model.PresencePenalty); err != nil {
		errs = append(errs, fmt.Errorf("invalid presencepenalty: %w", err))
	}
	if err := ValidateThinkingEffort(c.Model.ThinkingEffort); err != nil {
		errs = append(errs, fmt.Errorf("invalid effort: %w", err))
	}

	// Session validation
	if err := ValidateChunkMax(c.Session.ChunkMax); err != nil {
		errs = append(errs, fmt.Errorf("invalid chunkmax: %w", err))
	}
	if err := ValidateMaxContext(c.Session.MaxContext); err != nil {
		errs = append(errs, fmt.Errorf("invalid maxcontext: %w", err))
	}
	if err := ValidateSessionDuration(c.Session.TTL); err != nil {
		errs = append(errs, fmt.Errorf("invalid sessionduration: %w", err))
	}

	// API validation
	if err := ValidateAPITimeout(c.API.Timeout); err != nil {
		errs = append(errs, fmt.Errorf("invalid apitimeout: %w", err))
	}

	// Agents validation
	if err := ValidateAgents(c.Agents); err != nil {
		errs = append(errs, err)
	}

	return errors.Join(errs...)
}

// ValidateChannel checks that channel is a valid IRC channel name matching irc.IsChannel:
// a channel prefix (#, &, +, or !) followed by at least one character and containing no
// whitespace, commas, or control characters (including NUL, BEL, CR, LF).
func ValidateChannel(channel string) error {
	if channel == "" {
		return errors.New("cannot be empty")
	}
	if hasSpaceOrControl(channel) || strings.ContainsRune(channel, ',') {
		return errors.New("cannot contain whitespace, commas, or control characters")
	}
	if len(channel) < 2 || !strings.ContainsRune("#&+!", rune(channel[0])) {
		return errors.New("must start with a channel prefix (#, &, +, or !) followed by a channel name")
	}
	return nil
}

// ValidatePort ensures port is in the valid TCP range [1, 65535].
func ValidatePort(port int) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("must be between 1 and 65535, got %d", port)
	}
	return nil
}

// ValidateHostmask accepts nick!user@host masks, wildcards and cloaks included.
func ValidateHostmask(mask string) error {
	if strings.Count(mask, "!") != 1 || strings.Count(mask, "@") != 1 {
		return errors.New("hostmask must use nick!user@host format")
	}
	nick, rest, _ := strings.Cut(mask, "!")
	user, host, _ := strings.Cut(rest, "@")
	if nick == "" || user == "" || host == "" || strings.Contains(nick, "@") {
		return errors.New("hostmask must have a non-empty nick, user, and host")
	}
	if hasSpaceOrControl(mask) {
		return errors.New("hostmask cannot contain whitespace or control characters")
	}
	return nil
}

// ValidateAdminMask accepts nick!user@host masks, wildcards and cloaks included.
func ValidateAdminMask(mask string) error {
	return ValidateHostmask(mask)
}

// ValidateLogLevel checks that level is empty or one of debug, info, warn, error.
func ValidateLogLevel(level string) error {
	switch level {
	case "", "debug", "info", "warn", "error":
		return nil
	default:
		return fmt.Errorf("must be one of debug, info, warn, error, got %q", level)
	}
}

// ValidateLogFormat checks that format is empty or one of text, json.
func ValidateLogFormat(format string) error {
	switch format {
	case "", "text", "json":
		return nil
	default:
		return fmt.Errorf("must be one of text, json, got %q", format)
	}
}

// ValidateMaxTokens checks that maxtokens is non-negative (off/default/0 = provider default).
func ValidateMaxTokens(n int) error {
	if n < 0 {
		return fmt.Errorf("provide an integer of at least 0 (off/default/0 = provider default), got %d", n)
	}
	return nil
}

// ValidateTemperature checks that temperature is finite and in [0, 2].
func ValidateTemperature(v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return errors.New("must be a finite number between 0 and 2")
	}
	if v < 0 || v > 2 {
		return fmt.Errorf("provide a float between 0 and 2, got %g", v)
	}
	return nil
}

// ValidateTopP checks that top_p is finite and in [0, 1] (off/default/0 = provider default).
func ValidateTopP(v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return errors.New("must be a finite number between 0 and 1")
	}
	if v < 0 || v > 1 {
		return fmt.Errorf("provide a float between 0 and 1 (off/default/0 = provider default), got %g", v)
	}
	return nil
}

// ValidateTopK checks that top_k is non-negative (off/default/0 = provider default).
func ValidateTopK(n int) error {
	if n < 0 {
		return fmt.Errorf("provide a non-negative integer (off/default/0 = provider default), got %d", n)
	}
	return nil
}

// ValidateMinP checks that min_p is finite and in [0, 1] (off/default/0 = provider default).
func ValidateMinP(v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return errors.New("must be a finite number between 0 and 1")
	}
	if v < 0 || v > 1 {
		return fmt.Errorf("provide a float between 0 and 1 (off/default/0 = provider default), got %g", v)
	}
	return nil
}

// ValidatePresencePenalty checks that presence_penalty is finite and in [-2, 2] (off/default/0 = provider default).
func ValidatePresencePenalty(v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return errors.New("must be a finite number between -2 and 2")
	}
	if v < -2 || v > 2 {
		return fmt.Errorf("provide a float between -2 and 2 (off/default/0 = provider default), got %g", v)
	}
	return nil
}

// ValidateThinkingEffort delegates to pollytool's effort parser.
func ValidateThinkingEffort(v string) error {
	_, err := pollyllm.ParseThinkingEffort(v)
	return err
}

// ValidateChunkMax accepts 0 (default) or any integer >= MinChunkMax.
func ValidateChunkMax(n int) error {
	if n == 0 {
		return nil
	}
	if n < MinChunkMax {
		return fmt.Errorf("must be 0 or at least %d, got %d", MinChunkMax, n)
	}
	return nil
}

// ValidateMaxContext checks that maxcontext is strictly positive.
func ValidateMaxContext(n int) error {
	if n <= 0 {
		return fmt.Errorf("provide a positive integer, got %d", n)
	}
	return nil
}

// ValidateSessionDuration checks that sessionduration is non-negative (off/0 = no expiry).
func ValidateSessionDuration(d time.Duration) error {
	if d < 0 {
		return errors.New("provide a non-negative duration, such as 10m or off")
	}
	return nil
}

// ValidateAPITimeout checks that apitimeout is strictly positive.
func ValidateAPITimeout(d time.Duration) error {
	if d <= 0 {
		return errors.New("provide a positive duration, such as 5m")
	}
	return nil
}

// ValidateSubagentTimeout checks that subagenttimeout is strictly positive.
func ValidateSubagentTimeout(d time.Duration) error {
	if d <= 0 {
		return errors.New("provide a positive duration, such as 15m")
	}
	return nil
}

// ValidateSubagentMax checks that subagentmax is non-negative (0 = unlimited).
func ValidateSubagentMax(n int) error {
	if n < 0 {
		return fmt.Errorf("provide an integer of at least 0, got %d", n)
	}
	return nil
}

// ValidateSubagentMaxPerChat checks that subagentmaxperchat is non-negative (0 = unlimited).
func ValidateSubagentMaxPerChat(n int) error {
	if n < 0 {
		return fmt.Errorf("provide an integer of at least 0, got %d", n)
	}
	return nil
}

// ValidateAgentName checks that name is non-empty and contains only [a-zA-Z0-9_-].
func ValidateAgentName(name string) error {
	if name == "" {
		return errors.New("agent name cannot be empty")
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if !isLetter && !isDigit && c != '_' && c != '-' {
			return fmt.Errorf("agent name %q must match [a-zA-Z0-9_-]+", name)
		}
	}
	return nil
}

// ValidateToolPattern checks that pattern is a non-empty, whitespace/control-free path.Match glob.
func ValidateToolPattern(pattern string) error {
	if pattern == "" {
		return errors.New("tool pattern cannot be empty")
	}
	if hasSpaceOrControl(pattern) {
		return fmt.Errorf("tool pattern %q cannot contain whitespace or control characters", pattern)
	}
	if _, err := path.Match(pattern, ""); err != nil {
		return fmt.Errorf("invalid tool glob pattern %q: %w", pattern, err)
	}
	return nil
}

// ValidateRateLimit checks that burst and interval are either both zero (unset:
// the default 4 per 2s applies; there is no way to disable the limit) or both strictly positive.
func ValidateRateLimit(burst int, interval time.Duration) error {
	if burst < 0 {
		return fmt.Errorf("rate_burst must be positive (or omit both rate_burst and rate_interval for the default 4 per 2s), got %d", burst)
	}
	if interval < 0 {
		return fmt.Errorf("rate_interval must be positive (or omit both rate_burst and rate_interval for the default 4 per 2s), got %s", interval)
	}
	if (burst == 0) != (interval == 0) {
		return errors.New("rate_burst and rate_interval must be set together, both positive; omit both for the default 4 per 2s")
	}
	return nil
}

// ValidateAgentMemory checks that memory is empty, "scratch", or "channel".
func ValidateAgentMemory(memory string) error {
	switch memory {
	case "", "scratch", "channel":
		return nil
	default:
		return fmt.Errorf("must be one of scratch, channel, got %q", memory)
	}
}

// ValidateAgentReply checks that reply is empty, "relay", "direct", or "silent".
func ValidateAgentReply(reply string) error {
	switch reply {
	case "", "relay", "direct", "silent":
		return nil
	default:
		return fmt.Errorf("must be one of relay, direct, silent, got %q", reply)
	}
}

// ValidateAgentTrigger validates a single trigger configuration on an agent.
func ValidateAgentTrigger(t AgentTriggerConfig) error {
	var errs []error

	event := t.EffectiveEvent()
	switch event {
	case "":
		errs = append(errs, errors.New("event is required (must be one of privmsg, join, mode, topic)"))
	case "privmsg", "join", "mode", "topic":
	default:
		errs = append(errs, fmt.Errorf("unsupported event %q (must be one of privmsg, join, mode, topic)", event))
	}

	if t.Match != "" {
		if event != "" && event != "privmsg" && event != "topic" {
			errs = append(errs, fmt.Errorf("match is only supported on privmsg and topic triggers, not %q", event))
		}
		if _, err := regexp.Compile(t.Match); err != nil {
			errs = append(errs, fmt.Errorf("invalid match regexp %q: %w", t.Match, err))
		}
	}

	if t.Command != "" {
		if event != "" && event != "privmsg" {
			errs = append(errs, fmt.Errorf("command is only supported on privmsg triggers, not %q", event))
		}
		if hasSpaceOrControl(t.Command) {
			errs = append(errs, fmt.Errorf("invalid command %q: cannot contain whitespace or control characters", t.Command))
		}
	}

	if event == "privmsg" && t.Match == "" && t.Command == "" && t.Addressed == nil {
		errs = append(errs, errors.New("privmsg trigger requires at least one of match, command, or addressed"))
	}

	if t.Mode != "" {
		if event != "" && event != "mode" {
			errs = append(errs, fmt.Errorf("mode is only supported on mode triggers, not %q", event))
		}
		if err := validateModeFilter(t.Mode); err != nil {
			errs = append(errs, fmt.Errorf("invalid mode %q: %w", t.Mode, err))
		}
	}

	if t.TargetSelf && event != "" && event != "join" && event != "mode" {
		errs = append(errs, fmt.Errorf("target_self is only supported on join and mode triggers, not %q", event))
	}

	if t.Private != nil && *t.Private {
		// join, mode and topic only ever happen in a channel.
		if event == "join" || event == "mode" || event == "topic" {
			errs = append(errs, fmt.Errorf("private: true can never match a %s trigger", event))
		}
		if len(t.Channels) > 0 {
			errs = append(errs, errors.New("private: true can never match together with channels"))
		}
	}

	for _, ch := range t.Channels {
		if err := ValidateChannel(ch); err != nil {
			errs = append(errs, fmt.Errorf("invalid channel %q: %w", ch, err))
		}
	}

	for _, mask := range t.From {
		if err := ValidateHostmask(mask); err != nil {
			errs = append(errs, fmt.Errorf("invalid from hostmask %q: %w", mask, err))
		}
	}

	return errors.Join(errs...)
}

func validateModeFilter(mode string) error {
	if hasSpaceOrControl(mode) {
		return errors.New("cannot contain whitespace or control characters")
	}
	if len(mode) < 2 || (mode[0] != '+' && mode[0] != '-') {
		return errors.New("must start with + or - followed by at least one mode flag (e.g. +o)")
	}
	for i := 1; i < len(mode); i++ {
		c := mode[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if !isLetter && !isDigit {
			return errors.New("mode flags must be ASCII letters or digits")
		}
	}
	return nil
}

// ValidateAgentConfig validates one configured agent definition.
func ValidateAgentConfig(a AgentConfig) error {
	var errs []error

	if err := ValidateAgentName(a.Name); err != nil {
		errs = append(errs, err)
	}
	if a.Model != "" && hasSpaceOrControl(a.Model) {
		errs = append(errs, fmt.Errorf("invalid model %q: cannot contain whitespace or control characters", a.Model))
	}
	if a.ThinkingEffort != "" {
		if err := ValidateThinkingEffort(a.ThinkingEffort); err != nil {
			errs = append(errs, fmt.Errorf("invalid effort: %w", err))
		}
	}
	if err := ValidateMaxTokens(a.MaxTokens); err != nil {
		errs = append(errs, fmt.Errorf("invalid max_tokens: %w", err))
	}
	if a.Temperature != nil {
		if err := ValidateTemperature(float64(*a.Temperature)); err != nil {
			errs = append(errs, fmt.Errorf("invalid temperature: %w", err))
		}
	}
	if a.TopP != nil {
		if err := ValidateTopP(*a.TopP); err != nil {
			errs = append(errs, fmt.Errorf("invalid top_p: %w", err))
		}
	}
	if a.TopK != nil {
		if err := ValidateTopK(*a.TopK); err != nil {
			errs = append(errs, fmt.Errorf("invalid top_k: %w", err))
		}
	}
	if a.MinP != nil {
		if err := ValidateMinP(*a.MinP); err != nil {
			errs = append(errs, fmt.Errorf("invalid min_p: %w", err))
		}
	}
	if a.PresencePenalty != nil {
		if err := ValidatePresencePenalty(*a.PresencePenalty); err != nil {
			errs = append(errs, fmt.Errorf("invalid presence_penalty: %w", err))
		}
	}
	for _, pattern := range a.Tools {
		if err := ValidateToolPattern(pattern); err != nil {
			errs = append(errs, fmt.Errorf("invalid tools entry: %w", err))
		}
	}
	if a.Timeout < 0 {
		errs = append(errs, fmt.Errorf("invalid timeout: must be non-negative, got %s", a.Timeout))
	}
	if a.MaxConcurrent < 0 {
		errs = append(errs, fmt.Errorf("invalid max_concurrent: must be at least 0, got %d", a.MaxConcurrent))
	}
	if err := ValidateRateLimit(a.RateBurst, a.RateInterval); err != nil {
		errs = append(errs, fmt.Errorf("invalid rate limit: %w", err))
	}
	if err := ValidateAgentMemory(a.Memory); err != nil {
		errs = append(errs, fmt.Errorf("invalid memory: %w", err))
	}
	if err := ValidateAgentReply(a.Reply); err != nil {
		errs = append(errs, fmt.Errorf("invalid reply: %w", err))
	}
	for i, trig := range a.Triggers {
		if err := ValidateAgentTrigger(trig); err != nil {
			errs = append(errs, fmt.Errorf("trigger[%d]: %w", i, err))
		}
	}

	return errors.Join(errs...)
}

// ValidateAgents validates a slice of agent configurations, including duplicate-name detection.
func ValidateAgents(agents []AgentConfig) error {
	var errs []error
	seen := make(map[string]string, len(agents))
	for i, a := range agents {
		label := a.Name
		if label == "" {
			label = fmt.Sprintf("#%d", i)
		}
		if err := ValidateAgentConfig(a); err != nil {
			errs = append(errs, fmt.Errorf("agent %q: %w", label, err))
		}
		if a.Name != "" {
			key := strings.ToLower(a.Name)
			if prev, dup := seen[key]; dup {
				errs = append(errs, fmt.Errorf("duplicate agent name %q (conflicts with %q)", a.Name, prev))
			} else {
				seen[key] = a.Name
			}
		}
	}
	return errors.Join(errs...)
}

func hasSpaceOrControl(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) >= 0
}
