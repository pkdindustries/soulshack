package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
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
	Memory     *memory.Memory
	Tools      *tools.ToolRegistry
	AgentTools *tools.ToolRegistry
	Config     *config.Store
	Agents     core.Agents
	llm        atomic.Pointer[llmHolder]

	agentPrivateTools map[string]bool
	toolMu            sync.Mutex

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

func (s *SystemImpl) beginOp() bool {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if s.closing {
		return false
	}
	s.wg.Add(1)
	return true
}

func (s *SystemImpl) AddTool(spec string, check func(*config.Configuration, *tools.ToolRegistry) error) (tools.LoadResult, error) {
	if !s.beginOp() {
		return tools.LoadResult{}, errors.New("system is shutting down")
	}
	defer s.wg.Done()
	if check == nil {
		check = func(cfg *config.Configuration, reg *tools.ToolRegistry) error {
			return llm.CheckContextBudgetFor(cfg, reg, s.GetAgentToolRegistry)
		}
	}
	return core.AddToolWithStore(&s.toolMu, s.Tools, s.Config, spec, check)
}

func (s *SystemImpl) RemoveTool(pattern string) ([]string, bool, string) {
	if !s.beginOp() {
		return nil, false, ""
	}
	defer s.wg.Done()
	return core.RemoveToolWithStore(&s.toolMu, s.Tools, s.Config, pattern)
}

func (s *SystemImpl) GetToolRegistry() *tools.ToolRegistry {
	return s.Tools
}

func (s *SystemImpl) GetAgentToolRegistry(agentName string) *tools.ToolRegistry {
	if s.AgentTools != nil && s.agentPrivateTools[strings.ToLower(strings.TrimSpace(agentName))] {
		return s.AgentTools
	}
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
		timedOut := false
		select {
		case <-done:
		case <-ctx.Done():
			timedOut = true
			errs = append(errs, fmt.Errorf("shutdown timed out waiting for background tasks: %w", ctx.Err()))
		}

		closeRegistries := func() {
			if s.AgentTools != nil {
				if err := s.AgentTools.Close(); err != nil {
					errs = append(errs, fmt.Errorf("close agent tools: %w", err))
				}
			}
			if s.Tools != nil {
				if err := s.Tools.Close(); err != nil {
					errs = append(errs, fmt.Errorf("close tools: %w", err))
				}
			}
		}
		if s.Tools != nil || s.AgentTools != nil {
			if !timedOut {
				s.toolMu.Lock()
				closeRegistries()
				s.toolMu.Unlock()
			} else if s.toolMu.TryLock() {
				closeRegistries()
				s.toolMu.Unlock()
			}
		}
		if s.Memory != nil {
			s.Memory.Close()
		}
		s.closeErr = errors.Join(errs...)
	})
	return s.closeErr
}

// newSandbox and probeSandbox are hooks for tests to simulate sandbox setup/probe behavior.
var (
	newSandbox   = sandbox.New
	probeSandbox = sandbox.Probe
)

// isSoulshackEnv reports whether name is a soulshack configuration environment variable.
func isSoulshackEnv(name string) bool {
	return strings.HasPrefix(strings.ToUpper(name), "SOULSHACK_")
}

// scrubSoulshackEnv removes all SOULSHACK_* environment variables from the current process
// after configuration has been loaded so neither sandboxed nor unsandboxed tool subprocesses
// can read API keys, SASL passwords, channel keys, or other bot configuration from the environment.
func scrubSoulshackEnv() []string {
	var scrubbed []string
	for _, entry := range os.Environ() {
		name, _, ok := strings.Cut(entry, "=")
		if !ok || !isSoulshackEnv(name) {
			continue
		}
		if err := os.Unsetenv(name); err != nil {
			slog.Warn("env_scrub_failed", "name", name, "error", err)
			continue
		}
		scrubbed = append(scrubbed, name)
	}
	if len(scrubbed) > 0 {
		slog.Debug("env_scrubbed", "count", len(scrubbed), "names", scrubbed)
	}
	return scrubbed
}

func NewSystem(c *config.Configuration) (core.System, error) {
	// Scrub SOULSHACK_* env vars before any probe or tool subprocess can be spawned.
	scrubSoulshackEnv()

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
		sb, err := newSandbox(baseCfg)
		if err != nil {
			runCancel()
			return nil, fmt.Errorf("initialize sandbox: %w (install the platform sandbox backend or pass --sandbox=false to run tools unsandboxed)", err)
		}
		if err := probeSandbox(sb); err != nil {
			runCancel()
			return nil, fmt.Errorf("sandbox probe failed: %w (verify the sandbox backend can execute in this environment or pass --sandbox=false to run tools unsandboxed)", err)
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
	// Instantiate the Tracker whenever either spawn_agent subagents or YAML agents are configured
	// so /agents, /clear cancellation, and shutdown draining cover all background agents.
	if c.Bot.Subagents || len(c.Agents) > 0 {
		tracker := subagents.NewTracker()
		s.Agents = tracker
		if c.Bot.Subagents {
			subagents.Register(s.Tools, tracker, c.Agents...)
			slog.Info("subagents_enabled",
				"model", c.Bot.SubagentModel,
				"timeout", c.Bot.SubagentTimeout,
				"max", c.Bot.SubagentMax,
				"max_per_chat", c.Bot.SubagentMaxPerChat,
				"configured_agents", len(c.Agents),
			)
		} else {
			slog.Info("agents_enabled",
				"configured_agents", len(c.Agents),
			)
		}
	}

	// Load all tools from configuration (polly now handles native, shell, and MCP tools)
	resolved := c.Clone()
	loadedSpecs := make(map[string]loadedSpec, len(resolved.Bot.Tools))
	failedSpecs := make(map[string]bool)
	toolErrors := 0
	if len(resolved.Bot.Tools) > 0 {
		for _, toolSpec := range resolved.Bot.Tools {
			res, err := loadToolSpec(s.Tools, toolSpec)
			if err != nil {
				slog.Warn("tool_load_failed", "tool", toolSpec, "error", err)
				recordFailedSpec(failedSpecs, toolSpec)
				toolErrors++
				continue
			}
			recordLoadedSpec(loadedSpecs, toolSpec, res, false)
		}
	}

	if len(resolved.Agents) > 0 {
		toolErrors += s.resolveAgentTools(resolved.Agents, loadedSpecs, failedSpecs)
		s.Config = config.NewStore(resolved)
	}

	closeStartupRegistries := func() {
		if s.AgentTools != nil {
			_ = s.AgentTools.Close()
		}
		_ = s.Tools.Close()
	}

	// Fail fast on a maxcontext that can't fit the prompt and tools.
	if err := llm.CheckContextBudgetFor(resolved, s.Tools, s.GetAgentToolRegistry); err != nil {
		closeStartupRegistries()
		runCancel()
		return nil, err
	}

	mem, err := memory.New(memory.Config{
		Budget: resolved.Session.MaxContext,
		TTL:    resolved.Session.TTL,
		Path:   resolved.Session.Path,
	})
	if err != nil {
		closeStartupRegistries()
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
