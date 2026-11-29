package commands

import (
	"fmt"
	"strings"
	"time"

	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/subagents"
)

// AgentsCommand reports the child agents working for this conversation.
type AgentsCommand struct{}

func (c *AgentsCommand) Name() string    { return "/agents" }
func (c *AgentsCommand) AdminOnly() bool { return false }

func (c *AgentsCommand) Execute(turn core.ChatContextInterface) {
	agents := turn.GetSystem().GetAgents()
	if agents == nil {
		turn.Reply("Agents are not enabled.")
		return
	}

	report := subagents.Report(agents, turn.GetConversationKey(), time.Now())
	if cfg := turn.GetConfig(); cfg != nil && len(cfg.Agents) > 0 {
		names := make([]string, len(cfg.Agents))
		for i, agent := range cfg.Agents {
			names[i] = agent.Name
		}
		report += fmt.Sprintf(" Configured: %s.", strings.Join(names, ", "))
	}
	turn.Reply(report)
}
