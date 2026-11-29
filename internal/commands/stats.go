package commands

import (
	"fmt"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/messages"

	"pkdindustries/soulshack/internal/core"
)

// StatsCommand reports conversation statistics without leasing a turn or allocating a session.
type StatsCommand struct{}

var _ StatelessCommand = (*StatsCommand)(nil)

func (c *StatsCommand) Name() string    { return "/stats" }
func (c *StatsCommand) AdminOnly() bool { return false }

func (c *StatsCommand) Execute(ctx core.ChatContextInterface) {
	snap, err := core.InspectConversation(ctx)
	if err != nil {
		ctx.GetLogger().Error("stats_inspect_failed", "error", err)
		ctx.Reply("Failed to read conversation statistics.")
		return
	}

	// Calculate token breakdown
	totalInputTokens := 0
	totalOutputTokens := 0

	// Track participants (IRC-specific)
	participants := make(map[string]bool)
	counts := make(map[string]int)
	storedMessages := 0

	for _, msg := range snap.Messages {
		// Token counting (including any internal usage-only records)
		input := msg.GetInputTokens()
		output := msg.GetOutputTokens()

		if input > 0 || output > 0 {
			totalInputTokens += input
			totalOutputTokens += output
		}

		if msg.Role == messages.MessageRoleInternal {
			continue
		}
		storedMessages++
		counts[string(msg.Role)]++

		// Track participants from user messages
		if msg.Role == messages.MessageRoleUser {
			// Extract nick from content if present
			// Format: "(nick:username) message"
			if strings.HasPrefix(msg.Content, "(nick:") {
				end := strings.Index(msg.Content, ")")
				if end > 6 {
					parts := strings.SplitN(msg.Content[6:end], ":", 2)
					if len(parts) > 0 {
						nick := parts[0]
						participants[nick] = true
					}
				}
			}
		}
	}

	ttlStr := "disabled"
	if ttl := ctx.GetSystem().GetMemory().TTL(); ttl > 0 {
		ttlStr = fmt.Sprintf("after %s idle", formatDuration(ttl))
	}

	usage, hasUsage := snap.Usage, snap.HasUsage
	if !hasUsage && snap.Exists && len(snap.Messages) > 0 {
		usage, hasUsage = core.PeekConversationUsage(ctx)
	}
	compacted := snap.Compacted

	contextStr := "no completed request"
	if hasUsage {
		contextStr = fmt.Sprintf("~%d tokens (no configured limit)", usage.EstimatedTokens)
		if usage.Budget > 0 {
			contextStr = fmt.Sprintf("~%d/%d tokens", usage.EstimatedTokens, usage.Budget)
		}
		if usage.Compacted || compacted {
			contextStr += " (older exchanges compacted)"
		}
	} else if compacted {
		contextStr = "no completed request (older exchanges compacted)"
	}

	// Build response in simple format
	response := fmt.Sprintf(
		"total token input: %d, "+
			"total token output: %d, "+
			"last completed input: %s, "+
			"stored messages: %d (user: %d, assistant: %d, tool: %d), "+
			"participants: %d, "+
			"idle expiry: %s",
		totalInputTokens,
		totalOutputTokens,
		contextStr,
		storedMessages,
		counts[string(messages.MessageRoleUser)],
		counts[string(messages.MessageRoleAssistant)],
		counts[string(messages.MessageRoleTool)],
		len(participants),
		ttlStr,
	)

	ctx.Reply(response)
}

// formatDuration formats a duration into a human-readable string
func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.0fs", d.Seconds())
	} else if d < time.Hour {
		return fmt.Sprintf("%.0fm", d.Minutes())
	} else {
		hours := int(d.Hours())
		minutes := int(d.Minutes()) % 60
		if minutes > 0 {
			return fmt.Sprintf("%dh %dm", hours, minutes)
		}
		return fmt.Sprintf("%dh", hours)
	}
}
