package bot

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/alexschlessinger/pollytool/tools"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
)

type loadedSpec struct {
	spec  string
	names []string
}

// loadToolSpec loads a tool spec the same way /tools add does.
func loadToolSpec(registry *tools.ToolRegistry, spec string) (tools.LoadResult, error) {
	return core.LoadToolSpec(registry, spec)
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

func recordLoadedSpec(index map[string]loadedSpec, spec string, res tools.LoadResult) {
	names := loadResultToolNames(res)
	if len(names) == 0 {
		return
	}
	entry := loadedSpec{spec: spec, names: names}
	keys := []string{spec}
	if res.Type != "native" {
		keys = toolSpecKeys(spec)
	}
	for _, key := range keys {
		if _, ok := index[key]; ok {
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

// agentKey normalizes an agent name for the per-agent registry map.
func agentKey(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// agentRegistry returns the named agent's private registry, deriving it from the
// main registry on first use. Tools loaded into it are visible to that agent only.
func (s *SystemImpl) agentRegistry(key string) *tools.ToolRegistry {
	if reg, ok := s.agentRegistries[key]; ok {
		return reg
	}
	if s.agentRegistries == nil {
		s.agentRegistries = make(map[string]*tools.ToolRegistry)
	}
	reg := s.Tools.Derive()
	s.agentRegistries[key] = reg
	return reg
}

// closeAgentRegistries closes every per-agent registry, returning the first error per agent.
func (s *SystemImpl) closeAgentRegistries() []error {
	var errs []error
	for name, reg := range s.agentRegistries {
		if err := reg.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close agent %q tools: %w", name, err))
		}
	}
	return errs
}

// resolveAgentTools resolves any file paths in agents' tool allowlists to the
// namespaced tool names registered by pollytool. Paths already loaded for the
// main bot reuse those loaded tools; paths declared only on an agent are loaded
// into that agent's own derived registry, which neither the main bot nor any
// other agent can see, so globs and same-named tools never cross agents.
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
		type toolSource struct {
			spec    string
			private bool
		}
		resolved := make([]string, 0, len(agents[i].Tools))
		// source maps each resolved name to the spec that produced it, to catch collisions.
		source := make(map[string]toolSource, len(agents[i].Tools))
		recordCollision := func(name string, incoming toolSource) {
			other, ok := source[name]
			if !ok || other.spec == incoming.spec {
				return
			}
			// A collision occurs whenever a private tool shadows another spec, regardless of order.
			if !incoming.private && !other.private {
				return
			}
			winner, replaced := incoming.spec, other.spec
			if !incoming.private && other.private {
				winner, replaced = other.spec, incoming.spec
			}
			slog.Warn("agent_tool_name_collision",
				"agent", agents[i].Name, "tool_name", name, "tool", winner, "replaces", replaced)
			toolErrors++
		}
		appendUnique := func(src toolSource, items ...string) {
			for _, item := range items {
				if item == "" {
					continue
				}
				if _, ok := source[item]; ok {
					recordCollision(item, src)
					if src.private {
						source[item] = src
					}
					continue
				}
				source[item] = src
				resolved = append(resolved, item)
			}
		}

		key := agentKey(agents[i].Name)
		private := make(map[string]loadedSpec)
		for _, spec := range agents[i].Tools {
			if entry, ok := lookupLoadedSpec(loaded, spec); ok {
				appendUnique(toolSource{spec: entry.spec}, entry.names...)
				continue
			}
			if entry, ok := lookupLoadedSpec(private, spec); ok {
				appendUnique(toolSource{spec: entry.spec, private: true}, entry.names...)
				continue
			}

			if !isToolPathSpec(s.Tools, spec) {
				appendUnique(toolSource{spec: spec}, spec)
				continue
			}

			if lookupFailedSpec(failed, spec) {
				appendUnique(toolSource{spec: spec}, spec)
				continue
			}

			res, err := loadToolSpec(s.agentRegistry(key), spec)
			if err != nil {
				slog.Warn("agent_tool_load_failed", "agent", agents[i].Name, "tool", spec, "error", err)
				recordFailedSpec(failed, spec)
				toolErrors++
				appendUnique(toolSource{spec: spec}, spec)
				continue
			}

			names := loadResultToolNames(res)
			if len(names) == 0 {
				slog.Warn("agent_tool_empty", "agent", agents[i].Name, "tool", spec)
				appendUnique(toolSource{spec: spec}, spec)
				continue
			}

			recordLoadedSpec(private, spec, res)
			appendUnique(toolSource{spec: spec, private: true}, names...)
		}
		agents[i].Tools = resolved
	}
	return toolErrors
}
