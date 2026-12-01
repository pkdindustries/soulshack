package llm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/memory"
)

// turnMaxIterations bounds one turn's tool loop.
const turnMaxIterations = 10

// PollyLLM wraps pollytool's MultiPass and Agent to implement soulshack's LLM interface
type PollyLLM struct {
	client llm.LLM
}

// NewPollyLLM creates a new pollytool-based LLM client
func NewPollyLLM(config config.APIConfig) *PollyLLM {
	apiKeys := map[string]string{
		"openai":      config.OpenAIKey,
		"anthropic":   config.AnthropicKey,
		"gemini":      config.GeminiKey,
		"ollama":      config.OllamaKey,
		"deepseek":    config.DeepSeekKey,
		"openrouter":  config.OpenRouterKey,
		"huggingface": config.HuggingFaceKey,
	}
	return &PollyLLM{client: llm.NewMultiPass(apiKeys)}
}

// turnOptions configures tool isolation and built-in visibility for a single turn.
type turnOptions struct {
	denied          []string
	restricted      bool
	disableTools    bool
	disableBuiltins bool
}

// ChatCompletionStream returns IRC output and the completion's final outcome.
func (p *PollyLLM) ChatCompletionStream(turn *core.Turn, req *CompletionRequest) core.CompletionStream {
	return p.chatCompletionStream(turn, req, turn.GetConfig(), turnOptions{})
}

func (p *PollyLLM) chatCompletionStream(
	turn *core.Turn,
	req *CompletionRequest,
	cfg *config.Configuration,
	opts turnOptions,
) core.CompletionStream {
	if cfg == nil {
		cfg = turn.GetConfig()
	}
	req.BaseURL = baseURLForModel(req.Model, cfg.API)
	if opts.disableTools {
		req.Tools = nil
	}

	output := make(chan string, 10)
	done := make(chan error, 1)

	go func() {
		var runErr error
		framer := turn.NewChunkWriter(output)
		defer func() {
			if r := recover(); r != nil {
				loggerFor(turn).Error("agent_panic",
					"panic", r,
					"stack", string(debug.Stack()),
				)
				runErr = fmt.Errorf("agent panic: %v", r)
				framer.Write("Error: internal error while generating response")
				framer.Flush()
			}
			close(output)
			done <- runErr
			close(done)
		}()

		var registry *tools.ToolRegistry
		var release func()
		live := turn.GetSystem().GetToolRegistry()
		if opts.disableTools {
			empty := tools.NewToolRegistry(nil)
			registry, release = empty, func() { _ = empty.Close() }
		} else {
			registry, release = offeredRegistry(live, req.Tools, opts.denied, opts.restricted)
		}
		defer release()

		agentCfg := llm.AgentConfig{
			MaxIterations: turnMaxIterations,
			ToolTimeout:   cfg.API.Timeout,
			DisableTools:  opts.disableTools,
		}
		if opts.disableTools || opts.disableBuiltins {
			agentCfg.Builtins = []string{}
		} else {
			agentCfg.ArtifactStore = turn.Conversation.Artifacts()
			agentCfg.Builtins = readOnlyBuiltins()
		}

		agent := CreateAgent(p.client, registry, agentCfg)
		defer agent.Close()

		cb := newCallbackHandler(turn, framer, cfg)

		var resp *llm.AgentResponse
		resp, runErr = agent.Run(turn, req, cb.build())

		framer.Flush()

		// Keep partial output on error: the tool calls happened, and polly ends it at a valid boundary.
		if resp != nil {
			if appendErr := turn.Conversation.Append(resp.AllMessages); appendErr != nil {
				loggerFor(turn).Error("conversation_append_failed", "error", appendErr)
			}
		}
		if runErr != nil {
			if errors.Is(runErr, context.Canceled) {
				loggerFor(turn).Info("agent_canceled")
			} else {
				loggerFor(turn).Error("agent_error", "error", runErr.Error())
				// polly returns context errors (a turn past its apitimeout) without
				// calling OnError; the channel is still owed its error line.
				if !cb.reported.Load() {
					framer.Write(formatTurnError(runErr))
					framer.Flush()
				}
			}
			return
		}
		// Compacted is sticky: once summarized, later requests keep the summary.
		tokens := resp.Projection.RequestEstimatedTokens
		if resp.Projection.Counted {
			tokens = resp.Projection.CountedTokens
		}
		previous, hadUsage := turn.Conversation.Usage()
		usage := memory.ContextUsage{
			EstimatedTokens: tokens,
			Budget:          req.MaxContextTokens,
			Compacted:       previous.Compacted || summarized(resp.AllMessages),
		}
		// A zero-tool turn (relay, greeting) sends no tool schemas, so its request is
		// smaller than a normal turn's over the same history. Letting it become the
		// baseline would make the next normal turn cross a threshold again and repeat
		// the warning; it only carries the sticky Compacted bit (and any new compaction
		// notice) forward.
		if opts.disableTools && hadUsage {
			if usage.Compacted && !previous.Compacted {
				checkContextUsage(turn, usage)
			}
			previous.Compacted = usage.Compacted
			previous.Budget = req.MaxContextTokens
			turn.Conversation.SetUsage(previous)
			return
		}
		checkContextUsage(turn, usage)
		turn.Conversation.SetUsage(usage)
	}()

	return core.CompletionStream{Chunks: output, Done: done}
}

func loggerFor(ctx core.RuntimeContext) *slog.Logger {
	if ctx != nil {
		if l := ctx.GetLogger(); l != nil {
			return l
		}
	}
	return core.GetLogger()
}

// SanitizeError maps raw Go, network, and provider errors to concise, IRC-safe descriptions
// so internal endpoints, credentials, and raw transport errors never leak to chat.
func SanitizeError(err error) string {
	if err == nil {
		return ""
	}
	var limit *llm.ContextLimitError
	if errors.As(err, &limit) {
		return fmt.Sprintf("this needs about %d tokens of context and only %d fit", limit.EstimatedTokens, limit.Limit)
	}
	var overflow *llm.ContextOverflowError
	if errors.As(err, &overflow) {
		if overflow.Window > 0 {
			return fmt.Sprintf("this does not fit the model's %d-token context window", overflow.Window)
		}
		return "this does not fit the model's context window"
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "request timed out"
	case errors.Is(err, context.Canceled):
		return "request canceled"
	case errors.Is(err, llm.ErrMaxIterations):
		return "reached tool call limit"
	case errors.Is(err, llm.ErrNotSignedIn):
		return "provider authentication required"
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		if errors.Is(urlErr, context.DeadlineExceeded) {
			return "request timed out"
		}
		return "could not reach LLM provider"
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return "request timed out"
		}
		return "could not reach LLM provider"
	}
	return "LLM request failed"
}

// baseURLForModel returns the endpoint override for the model's provider, or "" for polly's default.
func baseURLForModel(model string, api *config.APIConfig) string {
	provider, _, ok := strings.Cut(model, "/")
	if !ok {
		return ""
	}
	// Polly routes case-insensitively; the model name itself may be case-sensitive.
	switch strings.ToLower(provider) {
	case "ollama":
		return api.OllamaURL
	case "openai":
		return api.OpenAIURL
	}
	return ""
}

// callbackHandler organizes callback construction
type callbackHandler struct {
	turn             *core.Turn
	framer           core.ChunkWriter
	cfg              *config.Configuration
	now              func() time.Time
	startTime        time.Time
	reasoningStart   time.Time
	lastThinkingTime time.Time
	toolCount        int
	// reported is set once onError has handled the run's error, so the caller
	// does not post a second line for it.
	reported atomic.Bool
}

func newCallbackHandler(turn *core.Turn, framer core.ChunkWriter, cfg *config.Configuration) *callbackHandler {
	return &callbackHandler{
		turn:      turn,
		framer:    framer,
		cfg:       cfg,
		now:       time.Now,
		startTime: time.Now(),
	}
}

func (h *callbackHandler) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

func (h *callbackHandler) build() *llm.AgentCallbacks {
	return &llm.AgentCallbacks{
		OnAdaptation: h.onAdaptation,
		OnReasoning:  h.onReasoning,
		OnContent:    h.onContent,
		OnToolStart:  h.onToolStart,
		OnToolEnd:    h.onToolEnd,
		OnComplete:   h.onComplete,
		OnError:      h.onError,
	}
}

func (h *callbackHandler) onAdaptation(note llm.RequestAdaptation) {
	loggerFor(h.turn).Info("request_adapted",
		"feature", note.Feature,
		"count", note.Count,
		"message", note.Message,
	)
}

func (h *callbackHandler) onComplete(response *messages.ChatMessage) {
	duration := h.clock().Sub(h.startTime)
	inputTokens := response.GetInputTokens()
	outputTokens := response.GetOutputTokens()

	fields := []any{"duration_ms", duration.Milliseconds()}
	if inputTokens > 0 || outputTokens > 0 {
		fields = append(fields, "input_tokens", inputTokens, "output_tokens", outputTokens)
	}
	if h.toolCount > 0 {
		fields = append(fields, "tool_count", h.toolCount)
	}
	loggerFor(h.turn).Info("request_complete", fields...)
}

func (h *callbackHandler) onReasoning(content string) {
	loggerFor(h.turn).Debug("reasoning_chunk", "content", content)

	if !h.cfg.Bot.ShowThinkingAction {
		return
	}

	now := h.clock()
	if h.reasoningStart.IsZero() {
		h.reasoningStart = now
	}
	if now.Sub(h.reasoningStart) > 30*time.Second {
		if h.lastThinkingTime.IsZero() || now.Sub(h.lastThinkingTime) > 30*time.Second {
			elapsed := now.Sub(h.reasoningStart).Round(time.Second)
			h.turn.ReplyAction(fmt.Sprintf("is thinking... (%s)", elapsed))
			h.lastThinkingTime = now
		}
	}
}

func (h *callbackHandler) onContent(content string) {
	h.reasoningStart = time.Time{}
	h.lastThinkingTime = time.Time{}

	loggerFor(h.turn).Debug("oncontent_callback",
		"content", content,
		"content_len", len(content),
	)
	h.framer.Write(content)
}

func (h *callbackHandler) onToolStart(calls []messages.ChatMessageToolCall) {
	h.reasoningStart = time.Time{}
	h.lastThinkingTime = time.Time{}
	h.framer.Flush()

	h.toolCount += len(calls)

	// Log each tool
	for _, tc := range calls {
		loggerFor(h.turn).Info("tool_started", "tool", tc.Name)
	}

	if !h.cfg.Bot.ShowToolActions || len(calls) == 0 {
		return
	}

	// Filter and format tool names
	var names []string
	for _, tc := range calls {
		if tc.Name == "irc__action" {
			continue
		}
		displayName := tc.Name
		if idx := strings.Index(displayName, "__"); idx != -1 {
			displayName = displayName[idx+2:]
		}
		names = append(names, displayName)
	}

	if len(names) > 0 {
		h.turn.ReplyAction(fmt.Sprintf("calling %s", strings.Join(names, ", ")))
	}
}

func (h *callbackHandler) onToolEnd(tc messages.ChatMessageToolCall, result string, duration time.Duration, toolErr error) {
	if toolErr != nil {
		loggerFor(h.turn).Error("tool_failed",
			"tool", tc.Name,
			"duration_ms", duration.Milliseconds(),
			"error", toolErr.Error(),
		)
		return
	}

	preview := result
	if !h.cfg.Bot.Verbose {
		preview = truncatePreview(preview, 60)
	}
	loggerFor(h.turn).Info("tool_completed",
		"tool", tc.Name,
		"duration_ms", duration.Milliseconds(),
		"result_size", len(result),
		"preview", preview,
	)
}

func formatTurnError(err error) string {
	// Context limits that survive compaction are reported plainly, not as faults.
	var limit *llm.ContextLimitError
	if errors.As(err, &limit) {
		return fmt.Sprintf("Stopped: this needs about %d tokens of context and only %d fit", limit.EstimatedTokens, limit.Limit)
	}
	var overflow *llm.ContextOverflowError
	if errors.As(err, &overflow) {
		if overflow.Window > 0 {
			return fmt.Sprintf("Stopped: this does not fit the model's %d-token context window", overflow.Window)
		}
		return "Stopped: this does not fit the model's context window"
	}
	return "Error: " + SanitizeError(err)
}

func (h *callbackHandler) onError(err error) {
	h.reported.Store(true)
	if errors.Is(err, context.Canceled) {
		loggerFor(h.turn).Info("stream_canceled")
		return
	}
	loggerFor(h.turn).Error("stream_error", "error", err.Error())
	h.framer.Write(formatTurnError(err))
}

// CreateAgent builds an agent over the caller-owned registry. Polly's read-only builtins
// are installed only with an artifact store and enabled tools; restore_artifact is never
// installed by default because it writes to the host filesystem.
func CreateAgent(client llm.LLM, registry *tools.ToolRegistry, config llm.AgentConfig) *llm.Agent {
	if config.ArtifactStore == nil || config.DisableTools {
		config.Builtins = []string{}
	} else if config.Builtins == nil {
		config.Builtins = readOnlyBuiltins()
	}
	return llm.NewAgent(client, registry, config)
}

// readOnlyBuiltins lists the polly built-ins soulshack installs when artifacts are enabled.
// restore_artifact writes to the host filesystem, so soulshack omits it on every turn
// (main turns, restricted/withheld snapshots, subagents, and nil-registry turns).
func readOnlyBuiltins() []string {
	return []string{llm.BuiltinListArtifacts, llm.BuiltinReadArtifact, llm.BuiltinReadTranscript}
}

// offeredRegistry narrows registry to the offered tools, since the agent runs by registry, not request.
// Whenever a turn has restrictions (Silent, explicit denied tools, or withheld tools), it returns
// a standalone snapshot registry (no parent link, no inherited native built-in markers) so closing
// it never touches parent MCP clients and concurrent /tools add cannot bypass turn-level restrictions.
// release closes only the standalone snapshot.
func offeredRegistry(registry *tools.ToolRegistry, offered []tools.Tool, denied []string, restricted bool) (*tools.ToolRegistry, func()) {
	nothing := func() {}
	if registry == nil {
		if restricted {
			empty := tools.NewToolRegistry(nil)
			return empty, func() { _ = empty.Close() }
		}
		return nil, nothing
	}

	deniedSet := make(map[string]bool, len(denied))
	for _, name := range denied {
		if name != "" {
			deniedSet[name] = true
		}
	}

	present := make(map[string]bool, len(offered))
	allowedTools := make([]tools.Tool, 0, len(offered))
	for _, tool := range offered {
		if tool == nil {
			continue
		}
		name := tool.GetName()
		if deniedSet[name] || present[name] {
			continue
		}
		present[name] = true
		allowedTools = append(allowedTools, tool)
	}

	withheld := false
	for _, tool := range registry.All() {
		if !present[tool.GetName()] {
			withheld = true
			break
		}
	}

	if !restricted && len(deniedSet) == 0 && !withheld {
		return registry, nothing
	}

	snapshot := tools.NewToolRegistry(allowedTools)
	return snapshot, func() { _ = snapshot.Close() }
}
