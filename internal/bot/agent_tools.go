package bot

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/alexschlessinger/pollytool/tools"

	"pkdindustries/soulshack/internal/config"
)

type loadedSpec struct {
	names     []string
	agentOnly bool
}

// loadToolSpec loads a tool spec into registry, routing multi-server MCP specs
// (path.json#servername) through LoadMCPServer and everything else through LoadToolAuto.
func loadToolSpec(registry *tools.ToolRegistry, spec string) (tools.LoadResult, error) {
	if _, serverName := tools.ParseServerSpec(spec); serverName != "" {
		return registry.LoadMCPServer(spec)
	}
	return registry.LoadToolAuto(spec)
}

func loadResultToolNames(res tools.LoadResult) []string {
	var names []string
	seen := make(map[string]bool)
	for _, srv := range res.Servers {
		for _, name := range srv.ToolNames {
			if name == "" || seen[name] {
				continue
			}
			seen[name] = true
			names = append(names, name)
		}
	}
	return names
}

// toolSpecKeys returns canonical lookup keys for a tool path spec (raw, cleaned,
// absolute, and symlink-resolved), preserving any MCP #servername fragment.
func toolSpecKeys(spec string) []string {
	filePart, serverName := tools.ParseServerSpec(spec)
	suffix := ""
	if serverName != "" {
		suffix = "#" + serverName
	}

	var keys []string
	add := func(k string) {
		if k == "" {
			return
		}
		for _, existing := range keys {
			if existing == k {
				return
			}
		}
		keys = append(keys, k)
	}

	add(spec)
	if cleaned := filepath.Clean(filePart); cleaned != "" {
		add(cleaned + suffix)
	}
	if abs, err := filepath.Abs(filePart); err == nil {
		add(abs + suffix)
		if realPath, err := filepath.EvalSymlinks(abs); err == nil {
			add(realPath + suffix)
		}
	}
	return keys
}

func recordLoadedSpec(index map[string]loadedSpec, spec string, res tools.LoadResult, agentOnly bool) {
	names := loadResultToolNames(res)
	if len(names) == 0 {
		return
	}
	entry := loadedSpec{names: names, agentOnly: agentOnly}
	keys := []string{spec}
	if res.Type != "native" {
		keys = toolSpecKeys(spec)
	}
	for _, key := range keys {
		if existing, ok := index[key]; ok && !existing.agentOnly {
			continue
		}
		index[key] = entry
	}
}

func lookupLoadedSpec(index map[string]loadedSpec, spec string) (loadedSpec, bool) {
	if strings.ContainsAny(spec, "*?[") {
		return loadedSpec{}, false
	}
	if entry, ok := index[spec]; ok {
		return entry, true
	}
	for _, key := range toolSpecKeys(spec) {
		if entry, ok := index[key]; ok {
			return entry, true
		}
	}
	return loadedSpec{}, false
}

func recordFailedSpec(failed map[string]bool, spec string) {
	for _, key := range toolSpecKeys(spec) {
		failed[key] = true
	}
}

func lookupFailedSpec(failed map[string]bool, spec string) bool {
	if strings.ContainsAny(spec, "*?[") {
		return false
	}
	for _, key := range toolSpecKeys(spec) {
		if failed[key] {
			return true
		}
	}
	return false
}

// isToolPathSpec reports whether spec should be treated as a filesystem path
// (executable shell tool or MCP JSON config) rather than a registered tool name or glob.
func isToolPathSpec(registry *tools.ToolRegistry, spec string) bool {
	if spec == "" || strings.ContainsAny(spec, "*?[") {
		return false
	}
	filePart, serverName := tools.ParseServerSpec(spec)
	if serverName != "" {
		return true
	}
	if strings.ContainsRune(filePart, '/') || strings.ContainsRune(filePart, filepath.Separator) {
		return true
	}
	if strings.HasSuffix(strings.ToLower(filePart), ".json") {
		return true
	}
	if registry != nil {
		if registry.HasNativeTool(spec) {
			return false
		}
		if _, exists := registry.Get(spec); exists {
			return false
		}
	}
	info, err := os.Stat(filePart)
	return err == nil && !info.IsDir()
}

// resolveAgentTools resolves any file paths in agents' tool allowlists to the
// namespaced tool names registered by pollytool. Paths already loaded for the
// main bot reuse those loaded tools; paths declared only on agents are loaded
// into a derived registry that is not exposed to the main bot.
func (s *SystemImpl) resolveAgentTools(
	agents []config.AgentConfig,
	loaded map[string]loadedSpec,
	failed map[string]bool,
) int {
	toolErrors := 0
	for i := range agents {
		if len(agents[i].Tools) == 0 {
			continue
		}
		resolved := make([]string, 0, len(agents[i].Tools))
		seen := make(map[string]bool, len(agents[i].Tools))
		appendUnique := func(items ...string) {
			for _, item := range items {
				if item == "" || seen[item] {
					continue
				}
				seen[item] = true
				resolved = append(resolved, item)
			}
		}

		agentKey := strings.ToLower(strings.TrimSpace(agents[i].Name))
		for _, spec := range agents[i].Tools {
			if entry, ok := lookupLoadedSpec(loaded, spec); ok {
				appendUnique(entry.names...)
				if entry.agentOnly {
					if s.agentPrivateTools == nil {
						s.agentPrivateTools = make(map[string]bool)
					}
					s.agentPrivateTools[agentKey] = true
				}
				continue
			}

			if !isToolPathSpec(s.Tools, spec) {
				appendUnique(spec)
				continue
			}

			if lookupFailedSpec(failed, spec) {
				appendUnique(spec)
				continue
			}

			if s.AgentTools == nil {
				s.AgentTools = s.Tools.Derive()
			}
			res, err := loadToolSpec(s.AgentTools, spec)
			if err != nil {
				slog.Warn("agent_tool_load_failed", "agent", agents[i].Name, "tool", spec, "error", err)
				recordFailedSpec(failed, spec)
				toolErrors++
				appendUnique(spec)
				continue
			}

			names := loadResultToolNames(res)
			if len(names) == 0 {
				slog.Warn("agent_tool_empty", "agent", agents[i].Name, "tool", spec)
				appendUnique(spec)
				continue
			}

			recordLoadedSpec(loaded, spec, res, true)
			if s.agentPrivateTools == nil {
				s.agentPrivateTools = make(map[string]bool)
			}
			s.agentPrivateTools[agentKey] = true
			appendUnique(names...)
		}
		agents[i].Tools = resolved
	}
	return toolErrors
}
