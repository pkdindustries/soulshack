package testutil

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/tools"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/memory"
)

// MockLLM implements core.LLM for testing.
// Concurrent calls to ChatCompletionStream and RunSubagent are race-free.
type MockLLM struct {
	mu          sync.Mutex
	Responses   []string               // Chunks to send
	Delay       time.Duration          // Delay between chunks (0 = immediate)
	Error       error                  // Error to return (sent as final chunk)
	LastRequest *llm.CompletionRequest // Captured by ChatCompletionStream; use GetLastRequest() concurrently

	// Subagent backs RunSubagent; nil returns a fixed reply.
	Subagent         func(context.Context, core.SubagentSpec) (core.SubagentResult, error)
	lastSubagentSpec *core.SubagentSpec
}

// GetLastRequest returns the most recently captured CompletionRequest safely.
func (m *MockLLM) GetLastRequest() *llm.CompletionRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.LastRequest
}

// GetLastSubagentSpec returns the most recently captured SubagentSpec safely.
func (m *MockLLM) GetLastSubagentSpec() (core.SubagentSpec, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lastSubagentSpec == nil {
		return core.SubagentSpec{}, false
	}
	return *m.lastSubagentSpec, true
}

// RunSubagent implements core.LLM.
func (m *MockLLM) RunSubagent(ctx context.Context, spec core.SubagentSpec) (core.SubagentResult, error) {
	m.mu.Lock()
	cp := spec
	m.lastSubagentSpec = &cp
	fn := m.Subagent
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, spec)
	}
	return core.SubagentResult{Text: "mock agent reply"}, nil
}

// ChatCompletionStream implements core.LLM.
func (m *MockLLM) ChatCompletionStream(turn *core.Turn, req *llm.CompletionRequest) core.CompletionStream {
	m.mu.Lock()
	m.LastRequest = req
	responses := slices.Clone(m.Responses)
	delay := m.Delay
	errVal := m.Error
	m.mu.Unlock()

	ch := make(chan string, len(responses)+1)
	done := make(chan error, 1)
	go func() {
		err := errVal
		defer func() {
			close(ch)
			done <- err
			close(done)
		}()
		for _, resp := range responses {
			if delay > 0 {
				select {
				case <-time.After(delay):
				case <-turn.Done():
					err = turn.Err()
					return
				}
			}
			select {
			case <-turn.Done():
				err = turn.Err()
				return
			case ch <- resp:
			}
		}
		if err != nil {
			ch <- "Error: " + err.Error()
		}
	}()
	return core.CompletionStream{Chunks: ch, Done: done}
}

// Verify MockLLM implements core.LLM.
var _ core.LLM = (*MockLLM)(nil)

// MockSystem implements core.System for testing.
type MockSystem struct {
	mu                sync.Mutex
	toolMu            sync.Mutex
	ToolRegistry      *tools.ToolRegistry
	AgentToolRegistry *tools.ToolRegistry
	Memory            *memory.Memory
	Config       *config.Store
	LLM          core.LLM
	// Agents is nil unless a test enables subagents.
	Agents core.Agents

	llmUpdates int
	lastAPICfg config.APIConfig

	lifeMu    sync.Mutex
	runCtx    context.Context
	runCancel context.CancelFunc
	closing   bool
	wg        sync.WaitGroup
	closeOnce sync.Once
	closeErr  error
}

// NewMockSystem creates a MockSystem with sensible defaults and registers cleanup.
func NewMockSystem(t testing.TB) *MockSystem {
	mem, err := memory.New(memory.Config{
		Budget: 100000,
		TTL:    time.Minute * 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, runCancel := context.WithCancel(context.Background())
	sys := &MockSystem{
		ToolRegistry: tools.NewToolRegistry([]tools.Tool{}),
		Memory:       mem,
		Config:       config.NewStore(DefaultTestConfig()),
		LLM: &MockLLM{
			Responses: []string{"Hello from mock LLM"},
		},
		runCtx:    runCtx,
		runCancel: runCancel,
	}
	t.Cleanup(func() { _ = sys.Close(context.Background()) })
	return sys
}

// SetLLM swaps the mock LLM safely under mu.
func (m *MockSystem) SetLLM(l core.LLM) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.LLM = l
}

// SetAgents swaps the mock agent tracker safely under mu.
func (m *MockSystem) SetAgents(a core.Agents) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Agents = a
}

// LLMUpdateCount returns how many times UpdateConfig observed an API config change.
func (m *MockSystem) LLMUpdateCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.llmUpdates
}

// LastAPIConfig returns the most recent APIConfig committed via UpdateConfig.
func (m *MockSystem) LastAPIConfig() config.APIConfig {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastAPICfg
}

// GetToolRegistry implements core.System.
func (m *MockSystem) GetToolRegistry() *tools.ToolRegistry {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ToolRegistry
}

// GetAgentToolRegistry implements core.System.
func (m *MockSystem) GetAgentToolRegistry(_ string) *tools.ToolRegistry {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.AgentToolRegistry != nil {
		return m.AgentToolRegistry
	}
	return m.ToolRegistry
}

// GetMemory implements core.System.
func (m *MockSystem) GetMemory() *memory.Memory {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Memory
}

// GetConfig implements core.System.
func (m *MockSystem) GetConfig() *config.Configuration {
	return m.Config.Snapshot()
}

// UpdateConfig implements core.System, synchronizing Memory budget/TTL and tracking API changes.
func (m *MockSystem) UpdateConfig(fn func(*config.Configuration) error) error {
	return m.Config.Update(func(candidate *config.Configuration) error {
		prev := m.Config.Snapshot()
		if err := fn(candidate); err != nil {
			return err
		}
		if mem := m.GetMemory(); mem != nil && candidate.Session != nil {
			if prev.Session == nil || prev.Session.MaxContext != candidate.Session.MaxContext {
				mem.SetBudget(candidate.Session.MaxContext)
			}
			if prev.Session == nil || prev.Session.TTL != candidate.Session.TTL {
				mem.SetTTL(candidate.Session.TTL)
			}
		}
		if candidate.API != nil && (prev.API == nil || *prev.API != *candidate.API) {
			m.mu.Lock()
			m.llmUpdates++
			m.lastAPICfg = *candidate.API
			m.mu.Unlock()
		}
		return nil
	})
}

// AddTool implements core.System.
func (m *MockSystem) AddTool(spec string, check func(*config.Configuration, *tools.ToolRegistry) error) (tools.LoadResult, error) {
	return core.AddToolWithStore(&m.toolMu, m.GetToolRegistry(), m.Config, spec, check)
}

// RemoveTool implements core.System.
func (m *MockSystem) RemoveTool(pattern string) ([]string, bool, string) {
	return core.RemoveToolWithStore(&m.toolMu, m.GetToolRegistry(), m.Config, pattern)
}

// GetLLM implements core.System.
func (m *MockSystem) GetLLM() core.LLM {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.LLM
}

// GetAgents implements core.System.
func (m *MockSystem) GetAgents() core.Agents {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Agents
}

// Go implements core.System.
func (m *MockSystem) Go(fn func(context.Context)) bool {
	m.lifeMu.Lock()
	if m.closing {
		m.lifeMu.Unlock()
		return false
	}
	if m.runCtx == nil {
		m.runCtx, m.runCancel = context.WithCancel(context.Background())
	}
	ctx := m.runCtx
	m.wg.Add(1)
	m.lifeMu.Unlock()

	go func() {
		defer m.wg.Done()
		fn(ctx)
	}()
	return true
}

// Close implements core.System.
func (m *MockSystem) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.closeOnce.Do(func() {
		m.lifeMu.Lock()
		m.closing = true
		cancel := m.runCancel
		m.lifeMu.Unlock()

		if cancel != nil {
			cancel()
		}

		done := make(chan struct{})
		go func() {
			m.wg.Wait()
			close(done)
		}()

		var errs []error
		select {
		case <-done:
		case <-ctx.Done():
			errs = append(errs, fmt.Errorf("shutdown timed out waiting for background tasks: %w", ctx.Err()))
		}

		m.mu.Lock()
		agentReg := m.AgentToolRegistry
		m.mu.Unlock()
		if agentReg != nil {
			if err := agentReg.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		if reg := m.GetToolRegistry(); reg != nil {
			if err := reg.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		if mem := m.GetMemory(); mem != nil {
			mem.Close()
		}
		m.closeErr = errors.Join(errs...)
	})
	return m.closeErr
}

// Verify MockSystem implements core.System.
var _ core.System = (*MockSystem)(nil)

// SetConfig updates sys's settings, as /set does.
func SetConfig(t testing.TB, sys *MockSystem, fn func(*config.Configuration)) {
	t.Helper()
	if err := sys.UpdateConfig(func(c *config.Configuration) error {
		fn(c)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// NewTurnContext returns a context with a conversation for key, ready for ExecuteTurn.
func NewTurnContext(t testing.TB, sys *MockSystem, key string) *MockChatContext {
	t.Helper()
	return NewMockContext().WithSystem(sys).WithConversation(sys.Conversation(t, key))
}

// Conversation opens key's conversation and holds it until test cleanup, so a
// second turn on the same key must go through core.WithConversation.
func (m *MockSystem) Conversation(t testing.TB, key string) *memory.Conversation {
	t.Helper()
	opened := make(chan *memory.Conversation, 1)
	release := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		finished <- m.Memory.With(context.Background(), key, func(c *memory.Conversation) {
			opened <- c
			<-release
		})
	}()
	select {
	case conversation := <-opened:
		t.Cleanup(func() {
			close(release)
			<-finished
		})
		return conversation
	case err := <-finished:
		t.Fatalf("failed to open test conversation: %v", err)
		return nil
	}
}
