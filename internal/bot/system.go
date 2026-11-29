package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/irc"
	"pkdindustries/soulshack/internal/llm"
	"pkdindustries/soulshack/internal/memory"
	"pkdindustries/soulshack/internal/subagents"
)

type llmHolder struct {
	llm core.LLM
}

type SystemImpl struct {
	Memory *memory.Memory
	Tools  *tools.ToolRegistry
	Config *config.Store
	Agents core.Agents
	llm    atomic.Pointer[llmHolder]

	toolMu sync.Mutex

	lifeMu    sync.Mutex
	runCtx    context.Context
	runCancel context.CancelFunc
	closing   bool
	wg        sync.WaitGroup
	closeOnce sync.Once
	closeErr  error
}

var _ core.System = (*SystemImpl)(nil)

func (s *SystemImpl) GetConfig() *config.Configuration {
	return s.Config.Snapshot()
}

// UpdateConfig validates and publishes a config change, synchronizing dependent runtime
// state (Memory budget/TTL and the LLM client) atomically under the config write lock.
func (s *SystemImpl) UpdateConfig(fn func(*config.Configuration) error) error {
	return s.Config.Update(func(candidate *config.Configuration) error {
		prev := s.Config.Snapshot()
		if err := fn(candidate); err != nil {
			return err
		}
		s.syncRuntimeLocked(prev, candidate)
		return nil
	})
}

func (s *SystemImpl) syncRuntimeLocked(prev, next *config.Configuration) {
	if s.Memory != nil && next.Session != nil {
		if prev.Session == nil || prev.Session.MaxContext != next.Session.MaxContext {
			s.Memory.SetBudget(next.Session.MaxContext)
		}
		if prev.Session == nil || prev.Session.TTL != next.Session.TTL {
			s.Memory.SetTTL(next.Session.TTL)
		}
	}
	if next.API != nil && (prev.API == nil || *prev.API != *next.API) {
		slog.Info("llm_updating")
		s.setLLM(llm.NewPollyLLM(*next.API))
	}
}

func (s *SystemImpl) AddTool(spec string, check func(*config.Configuration, *tools.ToolRegistry) error) (tools.LoadResult, error) {
	if check == nil {
		check = llm.CheckContextBudget
	}
	return core.AddToolWithStore(&s.toolMu, s.Tools, s.Config, spec, check)
}

func (s *SystemImpl) RemoveTool(pattern string) ([]string, bool, string) {
	return core.RemoveToolWithStore(&s.toolMu, s.Tools, s.Config, pattern)
}

func (s *SystemImpl) GetToolRegistry() *tools.ToolRegistry {
	return s.Tools
}

func (s *SystemImpl) GetMemory() *memory.Memory {
	return s.Memory
}

func (s *SystemImpl) GetAgents() core.Agents {
	return s.Agents
}

func (s *SystemImpl) GetLLM() core.LLM {
	if h := s.llm.Load(); h != nil {
		return h.llm
	}
	return nil
}

func (s *SystemImpl) setLLM(client core.LLM) {
	s.llm.Store(&llmHolder{llm: client})
}

func (s *SystemImpl) Go(fn func(context.Context)) bool {
	s.lifeMu.Lock()
	if s.closing {
		s.lifeMu.Unlock()
		return false
	}
	if s.runCtx == nil {
		s.runCtx, s.runCancel = context.WithCancel(context.Background())
	}
	ctx := s.runCtx
	s.wg.Add(1)
	s.lifeMu.Unlock()

	go func() {
		defer s.wg.Done()
		fn(ctx)
	}()
	return true
}

func (s *SystemImpl) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.closeOnce.Do(func() {
		s.lifeMu.Lock()
		s.closing = true
		cancel := s.runCancel
		s.lifeMu.Unlock()

		if cancel != nil {
			cancel()
		}

		done := make(chan struct{})
		go func() {
			s.wg.Wait()
			close(done)
		}()

		var errs []error
		select {
		case <-done:
		case <-ctx.Done():
			errs = append(errs, fmt.Errorf("shutdown timed out waiting for background tasks: %w", ctx.Err()))
		}

		if s.Tools != nil {
			if err := s.Tools.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close tools: %w", err))
			}
		}
		if s.Memory != nil {
			s.Memory.Close()
		}
		s.closeErr = errors.Join(errs...)
	})
	return s.closeErr
}

// newSandbox is a hook for tests to simulate sandbox setup failure.
var newSandbox = sandbox.New

func NewSystem(c *config.Configuration) (core.System, error) {
	runCtx, runCancel := context.WithCancel(context.Background())
	s := &SystemImpl{
		Config:    config.NewStore(c),
		runCtx:    runCtx,
		runCancel: runCancel,
	}

	// Optionally enable platform sandboxing for shell/bash/MCP tools.
	regOpts := []tools.RegistryOption{tools.WithNativeTools()}
	if c.Bot.Sandbox {
		baseCfg := sandbox.DefaultConfig()
		if _, err := newSandbox(baseCfg); err != nil {
			runCancel()
			return nil, fmt.Errorf("initialize sandbox: %w", err)
		}
		regOpts = append(regOpts, tools.WithSandboxFactory(newSandbox, baseCfg))
		slog.Info("sandbox_enabled")
	} else {
		regOpts = append(regOpts, tools.WithUnsafeNoSandbox())
	}
	s.Tools = tools.NewToolRegistry([]tools.Tool{}, regOpts...)
	// WithNativeTools auto-registers view_image; remove it so all native tools are opt-in via --tool.
	s.Tools.Remove("view_image")

	// Register native IRC tools with polly's registry (opt-in via --tool)
	irc.RegisterIRCTools(s.Tools)

	// Fixed at startup: a tool can't be withdrawn from a running turn.
	if c.Bot.Subagents {
		tracker := subagents.NewTracker()
		s.Agents = tracker
		subagents.Register(s.Tools, tracker)
		slog.Info("subagents_enabled",
			"model", c.Bot.SubagentModel,
			"timeout", c.Bot.SubagentTimeout,
			"max", c.Bot.SubagentMax,
			"max_per_chat", c.Bot.SubagentMaxPerChat,
		)
	}

	// Load all tools from configuration (polly now handles native, shell, and MCP tools)
	toolErrors := 0
	if len(c.Bot.Tools) > 0 {
		for _, toolSpec := range c.Bot.Tools {
			if _, err := s.Tools.LoadToolAuto(toolSpec); err != nil {
				slog.Warn("tool_load_failed", "tool", toolSpec, "error", err)
				toolErrors++
				continue
			}
		}
	}

	// Fail fast on a maxcontext that can't fit the prompt and tools.
	if err := llm.CheckContextBudget(c, s.Tools); err != nil {
		_ = s.Tools.Close()
		runCancel()
		return nil, err
	}

	mem, err := memory.New(memory.Config{
		Budget: c.Session.MaxContext,
		TTL:    c.Session.TTL,
		Path:   c.Session.Path,
	})
	if err != nil {
		_ = s.Tools.Close()
		runCancel()
		return nil, err
	}
	s.Memory = mem

	// Initialize LLM
	s.setLLM(llm.NewPollyLLM(*c.API))

	// Log startup summary
	fields := []any{
		"model", c.Model.Model,
		"tools_loaded", len(s.Tools.All()),
		"max_context", c.Session.MaxContext,
		"session_db", c.Session.Path,
		"session_ttl", c.Session.TTL,
	}
	if toolErrors > 0 {
		fields = append(fields, "tool_errors", toolErrors)
	}
	slog.Info("system_initialized", fields...)

	return s, nil
}
