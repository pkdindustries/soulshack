package config

import (
	"errors"
	"fmt"
	"math"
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
	if err := ValidateTopP(float64(c.Model.TopP)); err != nil {
		errs = append(errs, fmt.Errorf("invalid top_p: %w", err))
	}
	if err := ValidateThinkingEffort(c.Model.ThinkingEffort); err != nil {
		errs = append(errs, fmt.Errorf("invalid thinkingeffort: %w", err))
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

	return errors.Join(errs...)
}

// ValidatePort ensures port is in the valid TCP range [1, 65535].
func ValidatePort(port int) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("must be between 1 and 65535, got %d", port)
	}
	return nil
}

// ValidateAdminMask accepts nick!user@host masks, wildcards and cloaks included.
func ValidateAdminMask(mask string) error {
	if strings.Count(mask, "!") != 1 || strings.Count(mask, "@") != 1 {
		return errors.New("admin mask must use nick!user@host format")
	}
	nick, rest, _ := strings.Cut(mask, "!")
	user, host, _ := strings.Cut(rest, "@")
	if nick == "" || user == "" || host == "" || strings.Contains(nick, "@") {
		return errors.New("admin mask must have a non-empty nick, user, and host")
	}
	if hasSpaceOrControl(mask) {
		return errors.New("admin mask cannot contain whitespace or control characters")
	}
	return nil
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

// ValidateMaxTokens checks that maxtokens is non-negative.
func ValidateMaxTokens(n int) error {
	if n < 0 {
		return fmt.Errorf("provide an integer of at least 0, got %d", n)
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

// ValidateTopP checks that top_p is finite and in [0, 1].
func ValidateTopP(v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return errors.New("must be a finite number between 0 and 1")
	}
	if v < 0 || v > 1 {
		return fmt.Errorf("provide a float between 0 and 1, got %g", v)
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

// ValidateMaxContext checks that maxcontext is non-negative (0 = unlimited).
func ValidateMaxContext(n int) error {
	if n < 0 {
		return fmt.Errorf("provide an integer of at least 0, got %d", n)
	}
	return nil
}

// ValidateSessionDuration checks that sessionduration is non-negative (0 = no expiry).
func ValidateSessionDuration(d time.Duration) error {
	if d < 0 {
		return errors.New("provide a non-negative duration, such as 10m or 0")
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

func hasSpaceOrControl(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) >= 0
}
