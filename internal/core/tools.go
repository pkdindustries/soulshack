package core

import (
	"errors"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/alexschlessinger/pollytool/tools"

	"pkdindustries/soulshack/internal/config"
)

// ErrToolBudgetRejected is matched via errors.Is when AddTool refuses a tool
// because its schema exceeds the configured context budget.
var ErrToolBudgetRejected = errors.New("tool exceeds context budget")

type toolBudgetError struct {
	err error
}

func (e *toolBudgetError) Error() string        { return e.err.Error() }
func (e *toolBudgetError) Unwrap() error        { return e.err }
func (e *toolBudgetError) Is(target error) bool { return target == ErrToolBudgetRejected }

// ChannelWriteTool is optionally implemented by tools that mutate IRC channel state
// (e.g., op, kick, ban, topic, mode, invite, action) and must be withheld from silent
// turns and background child agents.
type ChannelWriteTool interface {
	WritesChannel() bool
}

// IsChannelWriteTool reports whether tool implements ChannelWriteTool and returns true.
func IsChannelWriteTool(tool tools.Tool) bool {
	if cw, ok := tool.(ChannelWriteTool); ok {
		return cw.WritesChannel()
	}
	return false
}

// ChannelWriteTools returns the sorted names of all loaded tools in registry
// that implement ChannelWriteTool and report WritesChannel() == true.
func ChannelWriteTools(registry *tools.ToolRegistry) []string {
	if registry == nil {
		return nil
	}
	var names []string
	for _, tool := range registry.All() {
		if IsChannelWriteTool(tool) {
			names = append(names, tool.GetName())
		}
	}
	slices.Sort(names)
	return names
}

// LoadToolSpec loads a tool spec into registry, routing multi-server MCP specs
// (path.json#servername) through LoadMCPServer and everything else through LoadToolAuto,
// which would look for a file literally named "path.json#servername".
func LoadToolSpec(registry *tools.ToolRegistry, spec string) (tools.LoadResult, error) {
	if _, serverName := tools.ParseServerSpec(spec); serverName != "" {
		return registry.LoadMCPServer(spec)
	}
	return registry.LoadToolAuto(spec)
}

// AddToolWithStore trial-loads spec into a derived registry, checks context budget via check
// (when non-nil), loads spec into registry, and records spec in store's Bot.Tools.
// Tool I/O runs under toolMu without holding store's update mutex.
func AddToolWithStore(
	toolMu *sync.Mutex,
	registry *tools.ToolRegistry,
	store *config.Store,
	spec string,
	check func(*config.Configuration, *tools.ToolRegistry) error,
) (tools.LoadResult, error) {
	if registry == nil {
		return tools.LoadResult{}, errors.New("tool registry is not initialized")
	}
	if toolMu != nil {
		toolMu.Lock()
		defer toolMu.Unlock()
	}

	// Trial-load in a derived registry so a misfit can't close live MCP clients.
	candidate := registry.Derive()
	defer candidate.Close()
	if _, err := LoadToolSpec(candidate, spec); err != nil {
		return tools.LoadResult{}, err
	}

	if check != nil && store != nil {
		if err := check(store.Snapshot(), candidate); err != nil {
			return tools.LoadResult{}, &toolBudgetError{err: err}
		}
	}

	// Close the trial first to free shared resources (lock files, ports, MCP sessions)
	// before loading into the live registry.
	if err := candidate.Close(); err != nil {
		return tools.LoadResult{}, err
	}

	// Remember what each name held, so a rejected reload can put it back.
	existed := make(map[string]tools.Tool)
	for _, t := range registry.All() {
		existed[t.GetName()] = t
	}

	result, err := LoadToolSpec(registry, spec)
	if err != nil {
		return tools.LoadResult{}, err
	}

	if store != nil {
		var budgetErr error
		_ = store.Update(func(live *config.Configuration) error {
			if check != nil {
				if err := check(live, registry); err != nil {
					budgetErr = err
					return err
				}
			}
			if live.Bot != nil && !slices.Contains(live.Bot.Tools, spec) {
				live.Bot.Tools = append(live.Bot.Tools, spec)
			}
			return nil
		})
		if budgetErr != nil {
			// "Not added" must be true: drop what is new, and put back what a reload
			// replaced unless the previous tool was an MCP tool whose client was already
			// retired on replacement.
			for _, srv := range result.Servers {
				for _, name := range srv.ToolNames {
					previous, replaced := existed[name]
					registry.Remove(name)
					if replaced && previous != nil && previous.GetType() != "mcp" {
						registry.Register(previous)
					}
				}
			}
			return tools.LoadResult{}, &toolBudgetError{err: budgetErr}
		}
	}

	return result, nil
}

// RemoveToolWithStore removes tools matching pattern from registry and prunes
// matching entries from store's Bot.Tools.
func RemoveToolWithStore(
	toolMu *sync.Mutex,
	registry *tools.ToolRegistry,
	store *config.Store,
	pattern string,
) (removed []string, isNamespace bool, namespace string) {
	if registry == nil || pattern == "" {
		return nil, false, ""
	}
	if toolMu != nil {
		toolMu.Lock()
		defer toolMu.Unlock()
	}

	original := pattern
	// Exact match takes precedence so non-namespaced tools (bash, view_image, etc.)
	// can be removed by name; otherwise a bare name removes that namespace (name__*).
	if !strings.Contains(pattern, "*") {
		if _, exists := registry.Get(pattern); exists {
			registry.Remove(pattern)
			removed = []string{pattern}
		} else if strings.Contains(pattern, "__") {
			return nil, false, ""
		} else {
			pattern += "__*"
		}
	}

	if len(removed) == 0 {
		isNamespace = strings.HasSuffix(pattern, "__*")
		namespace = strings.TrimSuffix(pattern, "__*")
		for _, tool := range registry.All() {
			name := tool.GetName()
			if matched, _ := path.Match(pattern, name); matched {
				registry.Remove(name)
				removed = append(removed, name)
			}
		}
	}

	if len(removed) > 0 && store != nil {
		removedSet := make(map[string]bool, len(removed))
		for _, name := range removed {
			removedSet[name] = true
		}
		_ = store.Update(func(live *config.Configuration) error {
			if live.Bot == nil || len(live.Bot.Tools) == 0 {
				return nil
			}
			live.Bot.Tools = slices.DeleteFunc(live.Bot.Tools, func(spec string) bool {
				if spec == original || removedSet[spec] {
					return true
				}
				if matched, _ := path.Match(pattern, spec); matched {
					return true
				}
				return false
			})
			return nil
		})
	}

	return removed, isNamespace, namespace
}
