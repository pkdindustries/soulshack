package commands

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/subagent"
	"github.com/alexschlessinger/pollytool/tools"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/llm"
)

// protectedBuiltinTools cannot be deleted via /tools remove.
var protectedBuiltinTools = map[string]bool{
	subagent.ToolName: true, // "spawn_agent"
	"list_agents":     true,
}

// ToolsCommand handles the /tools command for managing tools.
type ToolsCommand struct {
	// AllowedDirs optionally specifies filesystem directories, in addition to the
	// configured --tooldir list, from which /tools add may load new tool scripts or MCP
	// configs. When both are empty, /tools add only allows registered native tools and
	// already-configured or active tool specs.
	AllowedDirs []string
}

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
	toolPath = strings.TrimSpace(toolPath)
	if toolPath == "" {
		turn.Reply("Usage: /tools add <path>")
		return
	}

	sys := turn.GetSystem()
	cfg := sys.GetConfig()
	allowedDirs := slices.Clone(c.AllowedDirs)
	if cfg != nil && cfg.Bot != nil {
		allowedDirs = append(allowedDirs, cfg.Bot.ToolDirs...)
	}
	if err := validateToolAddSpec(toolPath, cfg, sys.GetToolRegistry(), allowedDirs); err != nil {
		turn.Reply(fmt.Sprintf("Not allowed: %v", err))
		return
	}

	// The floor must count each YAML agent's own registry, private tools included,
	// overlaid on the trial candidate so a rejected reload never closes a live MCP client.
	live := sys.GetToolRegistry()
	check := func(cfg *config.Configuration, registry *tools.ToolRegistry) error {
		return llm.CheckContextBudgetFor(cfg, registry, llm.AgentRegistryForTrial(live, registry, sys.GetAgentToolRegistry))
	}
	result, err := sys.AddTool(toolPath, check)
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

// validateToolAddSpec restricts /tools add to registered native tools, already-configured or
// currently-loaded tool specs, or canonicalized paths inside allowedDirs without traversal.
func validateToolAddSpec(spec string, cfg *config.Configuration, registry *tools.ToolRegistry, allowedDirs []string) error {
	if spec == "" {
		return errors.New("tool path cannot be empty")
	}
	if strings.IndexFunc(spec, func(r rune) bool { return r == 0 || unicode.IsControl(r) }) >= 0 {
		return errors.New("tool path contains invalid control characters")
	}
	if hasPathTraversalSegment(spec) {
		return errors.New("path traversal ('..') is not allowed")
	}

	// 1. Registered native tool (no path separators).
	if !strings.ContainsAny(spec, `/\`) && registry != nil && registry.HasNativeTool(spec) {
		return nil
	}

	// 2. Exact match (or canonicalized realpath match) against startup-configured or active tools.
	// Strip any MCP multi-server #servername suffix before resolving filesystem paths.
	specPath, specServer := tools.ParseServerSpec(spec)
	specReal, specRealErr := canonicalPath(specPath)
	matchesAllowedSpec := func(existing string) bool {
		if existing == "" {
			return false
		}
		if existing == spec {
			return true
		}
		if specRealErr == nil {
			existingPath, existingServer := tools.ParseServerSpec(existing)
			if existingServer != "" && existingServer != specServer {
				return false
			}
			if existingReal, err := canonicalPath(existingPath); err == nil && existingReal == specReal {
				return true
			}
		}
		return false
	}

	if cfg != nil && cfg.Bot != nil {
		for _, configured := range cfg.Bot.Tools {
			if matchesAllowedSpec(configured) {
				return nil
			}
		}
	}
	if registry != nil {
		for _, loader := range registry.GetActiveToolLoaders() {
			if matchesAllowedSpec(loader.Source) {
				return nil
			}
		}
		for _, tool := range registry.All() {
			if matchesAllowedSpec(tool.GetSource()) {
				return nil
			}
		}
	}

	// 3. Filesystem path strictly inside an explicitly configured allowed directory.
	if len(allowedDirs) > 0 && specRealErr == nil {
		for _, dir := range allowedDirs {
			if strings.TrimSpace(dir) == "" {
				continue
			}
			dirReal, err := canonicalPath(dir)
			if err != nil {
				continue
			}
			rel, err := filepath.Rel(dirReal, specReal)
			if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return nil
			}
		}
	}

	return errors.New("tool must be a registered native tool, an already-configured tool, or inside a directory allowed with --tooldir")
}

func hasPathTraversalSegment(p string) bool {
	normalized := strings.ReplaceAll(p, `\`, "/")
	for _, seg := range strings.Split(normalized, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func canonicalPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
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
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		turn.Reply("Usage: /tools remove <name or pattern>")
		return
	}

	if protected := matchedProtectedTools(pattern, turn.GetSystem().GetToolRegistry()); len(protected) > 0 {
		turn.Reply(fmt.Sprintf("Cannot remove built-in tool: %s", strings.Join(protected, ", ")))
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

func matchedProtectedTools(pattern string, registry *tools.ToolRegistry) []string {
	if protectedBuiltinTools[pattern] {
		return []string{pattern}
	}
	if !strings.Contains(pattern, "*") || registry == nil {
		return nil
	}
	var matched []string
	for _, tool := range registry.All() {
		name := tool.GetName()
		if !protectedBuiltinTools[name] {
			continue
		}
		if ok, _ := path.Match(pattern, name); ok {
			matched = append(matched, name)
		}
	}
	slices.Sort(matched)
	return matched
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

// truncateMessage truncates a message to maxLen bytes (UTF-8 safe), appending "..."
// when maxLen >= 4.
func truncateMessage(message string, maxLen int) string {
	if maxLen <= 0 {
		maxLen = 350
	}
	if len(message) <= maxLen {
		return message
	}
	if maxLen < 4 {
		return truncateUTF8(message, maxLen)
	}
	return truncateUTF8(message, maxLen-3) + "..."
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	n := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		n = i
	}
	// If the rune starting at n fits within maxBytes, include it.
	if n < len(s) {
		_, size := utf8.DecodeRuneInString(s[n:])
		if n+size <= maxBytes {
			n += size
		}
	}
	return s[:n]
}
