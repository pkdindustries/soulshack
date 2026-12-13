package commands

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
)

type settings = config.Configuration

// configField defines how to get and set a configuration value.
type configField struct {
	setter func(*config.Configuration, string) error
	getter func(*config.Configuration) string
	// apply syncs copies held outside the config; runs under the config lock.
	apply         func(*config.Configuration, core.System)
	subagentOnly  bool
	secret        bool
	adminOnlyRead bool
}

// configFields maps parameter names to their handlers. Setter errors omit the
// key; /set adds it.
var configFields = map[string]configField{
	"addressed":          boolSetting(func(c *settings) *bool { return &c.Bot.Addressed }),
	"prompt":             adminReadSetting(stringSetting(func(c *settings) *string { return &c.Bot.Prompt })),
	"model":              stringSetting(func(c *settings) *string { return &c.Model.Model }),
	"stream":             boolSetting(func(c *settings) *bool { return &c.Model.Stream }),
	"maxtokens":          optionalIntSetting(func(c *settings) *int { return &c.Model.MaxTokens }, config.ValidateMaxTokens),
	"temperature":        floatSetting(func(c *settings) *float32 { return &c.Model.Temperature }, config.ValidateTemperature),
	"topp":               optionalFloatSetting(func(c *settings) *float64 { return &c.Model.TopP }, config.ValidateTopP),
	"topk":               optionalIntSetting(func(c *settings) *int { return &c.Model.TopK }, config.ValidateTopK),
	"minp":               optionalFloatSetting(func(c *settings) *float64 { return &c.Model.MinP }, config.ValidateMinP),
	"presencepenalty":    optionalFloatSetting(func(c *settings) *float64 { return &c.Model.PresencePenalty }, config.ValidatePresencePenalty),
	"openaiurl":          adminReadSetting(stringSetting(func(c *settings) *string { return &c.API.OpenAIURL })),
	"ollamaurl":          adminReadSetting(stringSetting(func(c *settings) *string { return &c.API.OllamaURL })),
	"ollamakey":          secretSetting(func(c *settings) *string { return &c.API.OllamaKey }),
	"openaikey":          secretSetting(func(c *settings) *string { return &c.API.OpenAIKey }),
	"anthropickey":       secretSetting(func(c *settings) *string { return &c.API.AnthropicKey }),
	"geminikey":          secretSetting(func(c *settings) *string { return &c.API.GeminiKey }),
	"deepseekkey":        secretSetting(func(c *settings) *string { return &c.API.DeepSeekKey }),
	"openrouterkey":      secretSetting(func(c *settings) *string { return &c.API.OpenRouterKey }),
	"huggingfacekey":     secretSetting(func(c *settings) *string { return &c.API.HuggingFaceKey }),
	"effort":             checkedStringSetting(func(c *settings) *string { return &c.Model.ThinkingEffort }, config.ValidateThinkingEffort),
	"showthinkingaction": boolSetting(func(c *settings) *bool { return &c.Bot.ShowThinkingAction }),
	"showtoolactions":    boolSetting(func(c *settings) *bool { return &c.Bot.ShowToolActions }),
	"apitimeout":         checkedDurationSetting(func(c *settings) *time.Duration { return &c.API.Timeout }, config.ValidateAPITimeout),
	"chunkmax":           checkedIntSetting(func(c *settings) *int { return &c.Session.ChunkMax }, config.ValidateChunkMax),

	// Read per spawn; whether the tool exists is fixed at startup.
	"subagentmodel":      subagentSetting(stringSetting(func(c *settings) *string { return &c.Bot.SubagentModel })),
	"subagenttimeout":    subagentSetting(checkedDurationSetting(func(c *settings) *time.Duration { return &c.Bot.SubagentTimeout }, config.ValidateSubagentTimeout)),
	"subagentmax":        subagentSetting(checkedIntSetting(func(c *settings) *int { return &c.Bot.SubagentMax }, config.ValidateSubagentMax)),
	"subagentmaxperchat": subagentSetting(checkedIntSetting(func(c *settings) *int { return &c.Bot.SubagentMaxPerChat }, config.ValidateSubagentMaxPerChat)),

	// Also held by the conversations.
	"maxcontext": withApply(checkedIntSetting(func(c *settings) *int { return &c.Session.MaxContext }, config.ValidateMaxContext),
		func(c *config.Configuration, sys core.System) { sys.GetMemory().SetBudget(c.Session.MaxContext) }),
	"sessionduration": withApply(optionalDurationSetting(func(c *settings) *time.Duration { return &c.Session.TTL }, config.ValidateSessionDuration),
		func(c *config.Configuration, sys core.System) { sys.GetMemory().SetTTL(c.Session.TTL) }),
}

var (
	errInteger  = errors.New("provide a valid integer")
	errBoolean  = errors.New("provide 'true' or 'false'")
	errFloat    = errors.New("provide a valid float")
	errDuration = errors.New("provide a valid duration, such as 10m, 1h, or off")
)

func valueSetting[T any](get func(*settings) *T, parse func(string) (T, error), show func(T) string) configField {
	return configField{
		setter: func(c *config.Configuration, v string) error {
			parsed, err := parse(v)
			if err != nil {
				return err
			}
			*get(c) = parsed
			return nil
		},
		getter: func(c *config.Configuration) string { return show(*get(c)) },
	}
}

func boolSetting(get func(*settings) *bool) configField {
	return valueSetting(get, func(v string) (bool, error) {
		parsed, err := strconv.ParseBool(v)
		if err != nil {
			return false, errBoolean
		}
		return parsed, nil
	}, strconv.FormatBool)
}

// intSetting rejects values below atLeast, if given.
func intSetting(get func(*settings) *int, atLeast ...int) configField {
	minimum, bounded := 0, len(atLeast) > 0
	if bounded {
		minimum = atLeast[0]
	}
	return valueSetting(get, func(v string) (int, error) {
		parsed, err := strconv.Atoi(v)
		if err != nil {
			return 0, errInteger
		}
		if bounded && parsed < minimum {
			return 0, fmt.Errorf("provide an integer of at least %d", minimum)
		}
		return parsed, nil
	}, strconv.Itoa)
}

func checkedIntSetting(get func(*settings) *int, check func(int) error) configField {
	return valueSetting(get, func(v string) (int, error) {
		parsed, err := strconv.Atoi(v)
		if err != nil {
			return 0, errInteger
		}
		if check != nil {
			if err := check(parsed); err != nil {
				return 0, err
			}
		}
		return parsed, nil
	}, strconv.Itoa)
}

func floatSetting(get func(*settings) *float32, check func(float64) error) configField {
	return valueSetting(get, func(v string) (float32, error) {
		parsed, err := strconv.ParseFloat(v, 32)
		if err != nil {
			return 0, errFloat
		}
		if math.IsNaN(parsed) || math.IsInf(parsed, 0) {
			if check != nil {
				if err := check(parsed); err != nil {
					return 0, err
				}
			}
			return 0, errFloat
		}
		if check != nil {
			if err := check(parsed); err != nil {
				return 0, err
			}
		}
		return float32(parsed), nil
	}, func(f float32) string { return strconv.FormatFloat(float64(f), 'f', 6, 32) })
}

func optionalFloatSetting(get func(*settings) *float64, check func(float64) error) configField {
	return valueSetting(get, func(v string) (float64, error) {
		parsed, err := config.ParseOptionalFloat(v)
		if err != nil {
			return 0, errFloat
		}
		if check != nil {
			if err := check(parsed); err != nil {
				return 0, err
			}
		} else if math.IsNaN(parsed) || math.IsInf(parsed, 0) {
			return 0, errFloat
		}
		return parsed, nil
	}, func(f float64) string {
		if f == 0 {
			return "default"
		}
		return strconv.FormatFloat(f, 'g', -1, 64)
	})
}

func optionalIntSetting(get func(*settings) *int, check func(int) error) configField {
	return valueSetting(get, func(v string) (int, error) {
		parsed, err := config.ParseOptionalInt(v)
		if err != nil {
			return 0, errInteger
		}
		if check != nil {
			if err := check(parsed); err != nil {
				return 0, err
			}
		}
		return parsed, nil
	}, func(n int) string {
		if n == 0 {
			return "default"
		}
		return strconv.Itoa(n)
	})
}

func optionalDurationSetting(get func(*settings) *time.Duration, check func(time.Duration) error) configField {
	return valueSetting(get, func(v string) (time.Duration, error) {
		parsed, err := config.ParseOptionalDuration(v)
		if err != nil {
			return 0, errDuration
		}
		if check != nil {
			if err := check(parsed); err != nil {
				return 0, err
			}
		}
		return parsed, nil
	}, func(d time.Duration) string {
		if d == 0 {
			return "off"
		}
		return d.String()
	})
}

func checkedDurationSetting(get func(*settings) *time.Duration, check func(time.Duration) error) configField {
	return valueSetting(get, func(v string) (time.Duration, error) {
		parsed, err := time.ParseDuration(v)
		if err != nil {
			return 0, errDuration
		}
		if check != nil {
			if err := check(parsed); err != nil {
				return 0, err
			}
		}
		return parsed, nil
	}, time.Duration.String)
}

func stringSetting(get func(*settings) *string) configField {
	return valueSetting(get, func(v string) (string, error) { return v, nil }, func(s string) string { return s })
}

func adminReadSetting(field configField) configField {
	field.adminOnlyRead = true
	return field
}

// secretSetting masks the value on read, redacts it from debug logs, and restricts /get to admins.
func secretSetting(get func(*settings) *string) configField {
	field := stringSetting(get)
	field.secret = true
	field.adminOnlyRead = true
	field.getter = func(c *config.Configuration) string { return maskAPIKey(*get(c)) }
	return field
}

func checkedStringSetting(get func(*settings) *string, check func(string) error) configField {
	field := stringSetting(get)
	field.setter = func(c *config.Configuration, v string) error {
		if err := check(v); err != nil {
			return err
		}
		*get(c) = v
		return nil
	}
	return field
}

func withApply(field configField, apply func(*config.Configuration, core.System)) configField {
	field.apply = apply
	return field
}

func subagentSetting(field configField) configField {
	field.subagentOnly = true
	return field
}

func subagentsEnabled(sys core.System) bool {
	return sys != nil && sys.GetAgents() != nil
}

var configFieldAliases = map[string]string{
	"thinkingeffort": "effort",
	"top_p":          "topp",
}

func lookupConfigField(sys core.System, name string) (configField, bool) {
	if canonical, ok := configFieldAliases[name]; ok {
		name = canonical
	}
	field, ok := configFields[name]
	if !ok || (field.subagentOnly && !subagentsEnabled(sys)) {
		return configField{}, false
	}
	return field, true
}

func configKeysFor(sys core.System) []string {
	enabled := subagentsEnabled(sys)
	keys := make([]string, 0, len(configFields))
	for key, field := range configFields {
		if field.subagentOnly && !enabled {
			continue
		}
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func readableConfigKeysFor(sys core.System, isAdmin bool) []string {
	enabled := subagentsEnabled(sys)
	keys := make([]string, 0, len(configFields))
	for key, field := range configFields {
		if field.subagentOnly && !enabled {
			continue
		}
		if field.adminOnlyRead && !isAdmin {
			continue
		}
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// maskAPIKey returns a fixed-length redaction without revealing any prefix or length.
func maskAPIKey(key string) string {
	if key == "" {
		return "(not set)"
	}
	return "[redacted]"
}
