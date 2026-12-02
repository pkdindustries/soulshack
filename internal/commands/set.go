package commands

import (
	"fmt"
	"strings"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/llm"
)

// SetCommand handles the /set command for configuration changes.
type SetCommand struct{}

func (c *SetCommand) Name() string    { return "/set" }
func (c *SetCommand) AdminOnly() bool { return true }

func (c *SetCommand) Execute(turn core.ChatContextInterface) {
	system := turn.GetSystem()
	keys := configKeysFor(system)
	if len(turn.GetArgs()) < 3 {
		turn.Reply(fmt.Sprintf("Usage: /set <key> <value>. Available keys: %s", strings.Join(keys, ", ")))
		return
	}

	param, v := turn.GetArgs()[1], turn.GetArgs()[2:]
	value := strings.Join(v, " ")

	field, ok := lookupConfigField(system, param)
	loggedValue := value
	if (ok && field.secret) || looksSensitiveParam(param) {
		loggedValue = "[redacted]"
	}
	turn.GetLogger().Debug("config_change_requested", "param", param, "value", loggedValue)

	if !ok {
		turn.Reply(fmt.Sprintf("Unknown key. Available keys: %s", strings.Join(keys, ", ")))
		return
	}

	if err := system.UpdateConfig(func(candidate *config.Configuration) error {
		if err := field.setter(candidate, value); err != nil {
			return err
		}
		if err := llm.CheckContextBudgetFor(candidate, system.GetToolRegistry(), system.GetAgentToolRegistry); err != nil {
			return err
		}
		if field.apply != nil {
			field.apply(candidate, system)
		}
		return nil
	}); err != nil {
		turn.Reply(fmt.Sprintf("invalid value for %s: %s", param, err))
		return
	}

	cfg := system.GetConfig()
	turn.Reply(fmt.Sprintf("%s set to: %s", param, field.getter(cfg)))
}

func looksSensitiveParam(param string) bool {
	lower := strings.ToLower(param)
	return strings.Contains(lower, "key") ||
		strings.Contains(lower, "secret") ||
		strings.Contains(lower, "pass") ||
		strings.Contains(lower, "token")
}
