package core

import (
	"context"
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

// AddToolWithStore stages spec via polly's LoadToolAutoChecked, verifies context
// budget via check (when non-nil) before mutating registry or retiring any live MCP
// clients, commits on success, and records spec in store's Bot.Tools.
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

	var budgetErr error
	result, err := registry.LoadToolAutoChecked(context.Background(), spec, func(preview *tools.ToolRegistry) error {
		if check != nil && store != nil {
			if err := check(store.Snapshot(), preview); err != nil {
				budgetErr = err
				return err
			}
		}
		return nil
	})
	if budgetErr != nil {
		return tools.LoadResult{}, &toolBudgetError{err: budgetErr}
	}
	if err != nil {
		return tools.LoadResult{}, err
	}

	if store != nil {
		_ = store.Update(func(live *config.Configuration) error {
			if live.Bot != nil && !slices.Contains(live.Bot.Tools, spec) {
				live.Bot.Tools = append(live.Bot.Tools, spec)
			}
			return nil
		})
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
