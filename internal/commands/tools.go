package commands

import (
	"errors"
	"fmt"
	"strings"

	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/llm"

	"github.com/alexschlessinger/pollytool/tools"
)

// ToolsCommand handles the /tools command for managing tools.
type ToolsCommand struct{}

func (c *ToolsCommand) Name() string    { return "/tools" }
func (c *ToolsCommand) AdminOnly() bool { return false } // We handle permissions internally

func (c *ToolsCommand) Execute(turn core.ChatContextInterface) {
	args := turn.GetArgs()

	// If no arguments, list tools (equivalent to old /get tools)
	if len(args) < 2 {
		c.listTools(turn)
		return
	}

	subcommand := args[1]
	rest := ""
	if len(args) > 2 {
		rest = strings.Join(args[2:], " ")
	}

	// Handle non-admin subcommands first
	if subcommand == "list" {
		c.listNamespace(turn, rest)
		return
	}

	// Other subcommands require admin privileges
	if !turn.IsAdmin() {
		turn.Reply("You don't have permission to perform this action.")
		return
	}

	switch subcommand {
	case "load", "add":
		c.addTool(turn, rest)
	case "rm", "remove":
		c.removeTool(turn, rest)
	default:
		turn.Reply("Usage: /tools [list|load|rm] <args>")
	}
}

func (c *ToolsCommand) listTools(turn core.ChatContextInterface) {
	registry := turn.GetSystem().GetToolRegistry()
	allTools := registry.All()

	if len(allTools) == 0 {
		turn.Reply("No tools loaded")
		return
	}

	var toolNames []string
	for _, tool := range allTools {
		toolNames = append(toolNames, tool.GetName())
	}

	message := formatToolList(toolNames)
	turn.Reply(truncateMessage(message, turn.GetConfig().Session.ChunkMax))
}

func (c *ToolsCommand) listNamespace(turn core.ChatContextInterface, namespace string) {
	if namespace == "" {
		c.listTools(turn)
		return
	}

	registry := turn.GetSystem().GetToolRegistry()
	allTools := registry.All()

	var toolNames []string
	for _, tool := range allTools {
		name := tool.GetName()
		if ns, _ := parseToolName(name); ns == namespace {
			toolNames = append(toolNames, name)
		}
	}

	if len(toolNames) == 0 {
		turn.Reply(fmt.Sprintf("No tools in namespace: %s", namespace))
		return
	}

	message := strings.Join(toolNames, ", ")
	turn.Reply(truncateMessage(message, turn.GetConfig().Session.ChunkMax))
}

// parseToolName extracts namespace and bare name from a tool name
// e.g., "git__status" -> ("git", "status")
// e.g., "irc__op" -> ("irc", "op")
func parseToolName(name string) (namespace, bareName string) {
	if idx := strings.Index(name, "__"); idx != -1 {
		return name[:idx], name[idx+2:]
	}
	return "other", name
}

func (c *ToolsCommand) addTool(turn core.ChatContextInterface, toolPath string) {
	if toolPath == "" {
		turn.Reply("Usage: /tools add <path>")
		return
	}

	result, err := turn.GetSystem().AddTool(toolPath, llm.CheckContextBudget)
	if err != nil {
		if errors.Is(err, core.ErrToolBudgetRejected) {
			turn.Reply(fmt.Sprintf("Not added: %v", err))
			return
		}
		turn.Reply(fmt.Sprintf("Failed: %v", err))
		return
	}

	turn.Reply(formatLoadResult(result))
}

// formatLoadResult creates a compact message for all loaded tools
func formatLoadResult(result tools.LoadResult) string {
	if len(result.Servers) == 0 {
		return "No tools loaded"
	}

	groups := make(map[string]int)
	var order []string
	for _, server := range result.Servers {
		groups[server.Name] = len(server.ToolNames)
		order = append(order, server.Name)
	}
	return fmt.Sprintf("Added: %s", formatGroupedSummary(groups, order))
}

func (c *ToolsCommand) removeTool(turn core.ChatContextInterface, pattern string) {
	if pattern == "" {
		turn.Reply("Usage: /tools remove <name or pattern>")
		return
	}

	removed, isNamespaceRemoval, namespace := turn.GetSystem().RemoveTool(pattern)
	if len(removed) == 0 {
		if !strings.Contains(pattern, "*") && strings.Contains(pattern, "__") {
			turn.Reply(fmt.Sprintf("Not found: %s", pattern))
			return
		}
		turn.Reply(fmt.Sprintf("No tools matched: %s", pattern))
		return
	}

	if !strings.Contains(pattern, "*") && len(removed) == 1 && removed[0] == pattern {
		_, bareName := parseToolName(pattern)
		turn.Reply(fmt.Sprintf("Removed: %s", bareName))
		return
	}
	if isNamespaceRemoval {
		turn.Reply(fmt.Sprintf("Removed: %s", namespace))
	} else {
		turn.Reply(fmt.Sprintf("Removed: %s", formatToolList(removed)))
	}
}

// formatToolList formats a list of tool names in grouped format
func formatToolList(toolNames []string) string {
	groups := make(map[string]int)
	var order []string

	for _, name := range toolNames {
		namespace, _ := parseToolName(name)
		if _, exists := groups[namespace]; !exists {
			order = append(order, namespace)
		}
		groups[namespace]++
	}

	return formatGroupedSummary(groups, order)
}

// formatGroupedSummary formats namespace counts as "ns1 (N tools), ns2 (M tools)"
func formatGroupedSummary(groups map[string]int, order []string) string {
	var parts []string
	for _, ns := range order {
		count := groups[ns]
		if count == 1 {
			parts = append(parts, fmt.Sprintf("%s (1 tool)", ns))
		} else {
			parts = append(parts, fmt.Sprintf("%s (%d tools)", ns, count))
		}
	}
	return strings.Join(parts, ", ")
}

// truncateMessage truncates a message to maxLen with ellipsis
func truncateMessage(message string, maxLen int) string {
	if maxLen <= 0 {
		maxLen = 350
	}
	if len(message) > maxLen {
		return message[:maxLen-3] + "..."
	}
	return message
}
