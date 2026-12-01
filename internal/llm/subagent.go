package llm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/subagent"
	"github.com/alexschlessinger/pollytool/tools"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
)

// childMaxIterations is below turnMaxIterations: a child past it is looping.
const childMaxIterations = 8

// childPrompt replaces, not extends, the bot's prompt.
const childPrompt = `You are a subagent of %s, an IRC bot. You were given one task and you have no other context; the conversation you were spawned from is not visible to you.

Do the task and report the result. Your reply goes to the coordinating agent, not to the channel: write plain prose, no IRC formatting, no greeting, no sign-off. Lead with the answer. Say plainly what you could not determine rather than guessing.`

// ValidateSubagentTools checks whether allow resolves cleanly against parent after
// dropping subagent-forbidden and channel-write tools, so callers can reject bad
// tool requests synchronously before admitting or announcing a child agent.
func ValidateSubagentTools(parent *tools.ToolRegistry, allow []string) error {
	return ValidateSubagentToolsRestricted(parent, allow, false)
}

// ValidateSubagentToolsRestricted validates allow against parent with optional
// fail-closed restriction: when restrict is true and allow is empty, zero tools
// are offered (always valid); when allow is non-empty, every pattern must be valid
// and match at least one child-safe parent tool.
func ValidateSubagentToolsRestricted(parent *tools.ToolRegistry, allow []string, restrict bool) error {
	_, _, release, err := childRegistryRestricted(parent, allow, restrict)
	if err != nil {
		return err
	}
	release()
	return nil
}

// RunSubagent runs one child agent to completion on a narrowed standalone snapshot registry.
// It blocks; pass a context not tied to the turn.
func (p *PollyLLM) RunSubagent(ctx context.Context, spec core.SubagentSpec) (result core.SubagentResult, err error) {
	cfg := spec.Config
	if cfg == nil {
		return core.SubagentResult{}, errors.New("subagent has no configuration")
	}
	if spec.Registry == nil && !(spec.RestrictTools && len(spec.Tools) == 0) {
		return core.SubagentResult{}, errors.New("subagent has no tool registry")
	}
	if spec.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, spec.Timeout)
		defer cancel()
	}

	logger := subagentLogger(ctx, spec.Label)
	defer func() {
		if r := recover(); r != nil {
			logger.Error("subagent_panic", "panic", r, "stack", string(debug.Stack()))
			result = core.SubagentResult{}
			err = fmt.Errorf("subagent panic: %v", r)
		}
	}()

	registry, disableTools, release, err := childRegistryRestricted(spec.Registry, spec.Tools, spec.RestrictTools)
	if err != nil {
		return core.SubagentResult{}, err
	}
	defer release()

	// Disable private polly built-ins whenever tools are disabled or explicitly allowlisted.
	disableBuiltins := disableTools || len(spec.Tools) > 0
	agentCfg := llm.AgentConfig{
		MaxIterations: childMaxIterations,
		ToolTimeout:   cfg.API.Timeout,
		DisableTools:  disableTools,
	}
	if disableBuiltins {
		agentCfg.Builtins = []string{}
	} else {
		agentCfg.ArtifactStore = spec.Artifacts
		agentCfg.Builtins = readOnlyBuiltins()
	}

	agent := CreateAgent(p.client, registry, agentCfg)
	defer agent.Close()

	prompt := strings.TrimSpace(spec.Prompt)
	if prompt == "" {
		nick := ""
		if cfg.Server != nil {
			nick = cfg.Server.Nick
		}
		prompt = fmt.Sprintf(childPrompt, nick)
	}

	var offeredTools []tools.Tool
	if !disableTools {
		offeredTools = registry.All()
	}
	includeBuiltins := !disableBuiltins && spec.Artifacts != nil

	resolvedModel := ""
	if cfg.Model != nil {
		resolvedModel = cfg.Model.Model
	}
	if model := childModel(spec); model != "" {
		resolvedModel = model
	}

	share := messageShare(cfg.Session.MaxContext, contextFloorWith(prompt, offeredTools, includeBuiltins, resolvedModel, ""))
	task, err := boundMessageFor(ctx, spec.Artifacts, messages.ChatMessage{Role: messages.MessageRoleUser, Content: spec.Task}, share, includeBuiltins)
	if err != nil {
		return core.SubagentResult{}, err
	}

	reqMsgs := make([]messages.ChatMessage, 0, len(spec.History)+2)
	reqMsgs = append(reqMsgs, messages.ChatMessage{Role: messages.MessageRoleSystem, Content: prompt})
	history := spec.History
	if disableTools {
		history = zeroToolView(history)
	}
	reqMsgs = append(reqMsgs, history...)
	reqMsgs = append(reqMsgs, task)

	req := NewCompletionRequest(cfg, reqMsgs, cfg.Session.MaxContext, offeredTools)
	if resolvedModel != "" {
		req.Model = resolvedModel
	}
	// Sampling controls are tuned to the parent's model. A child running on a
	// different model starts at provider defaults unless it explicitly overrides
	// sampling controls (matching polly's swarm and compaction rules).
	if cfg.Model != nil && req.Model != cfg.Model.Model {
		req.Sampling = llm.Sampling{}
	}
	if strings.TrimSpace(spec.ThinkingEffort) != "" {
		effort, err := llm.ParseThinkingEffort(spec.ThinkingEffort)
		if err != nil {
			return core.SubagentResult{}, fmt.Errorf("invalid subagent thinking effort: %w", err)
		}
		req.ThinkingEffort = effort
	}
	if spec.MaxTokens < 0 {
		return core.SubagentResult{}, fmt.Errorf("invalid subagent max_tokens: %w", config.ValidateMaxTokens(spec.MaxTokens))
	}
	maxTokens := 0
	if cfg.Model != nil {
		maxTokens = cfg.Model.MaxTokens
	}
	if spec.MaxTokens > 0 {
		maxTokens = spec.MaxTokens
	}
	req.MaxTokens = effectiveMaxTokens(req.Model, maxTokens)
	if spec.Temperature != nil {
		if err := config.ValidateTemperature(float64(*spec.Temperature)); err != nil {
			return core.SubagentResult{}, fmt.Errorf("invalid subagent temperature: %w", err)
		}
		req.Temperature = llm.Float32Ptr(*spec.Temperature)
	}
	if spec.TopP != nil {
		if err := config.ValidateTopP(*spec.TopP); err != nil {
			return core.SubagentResult{}, fmt.Errorf("invalid subagent top_p: %w", err)
		}
		req.Sampling.TopP = *spec.TopP
	}
	if spec.TopK != nil {
		if err := config.ValidateTopK(*spec.TopK); err != nil {
			return core.SubagentResult{}, fmt.Errorf("invalid subagent top_k: %w", err)
		}
		req.Sampling.TopK = *spec.TopK
	}
	if spec.MinP != nil {
		if err := config.ValidateMinP(*spec.MinP); err != nil {
			return core.SubagentResult{}, fmt.Errorf("invalid subagent min_p: %w", err)
		}
		req.Sampling.MinP = *spec.MinP
	}
	if spec.PresencePenalty != nil {
		if err := config.ValidatePresencePenalty(*spec.PresencePenalty); err != nil {
			return core.SubagentResult{}, fmt.Errorf("invalid subagent presence_penalty: %w", err)
		}
		req.Sampling.PresencePenalty = *spec.PresencePenalty
	}
	req.BaseURL = baseURLForModel(req.Model, cfg.API)

	resp, err := agent.Run(ctx, req, subagentCallbacks(logger, cfg.Bot.Verbose))
	if err != nil {
		return core.SubagentResult{}, err
	}
	if resp == nil || resp.Message == nil {
		return core.SubagentResult{}, errors.New("agent returned no reply")
	}

	result = core.SubagentResult{Text: strings.TrimSpace(resp.Message.GetContent())}
	usage := resp.TokenUsage()
	result.InputTokens, result.OutputTokens = usage.TotalInput, usage.TotalOutput
	return result, nil
}

func subagentLogger(ctx context.Context, label string) *slog.Logger {
	logger := core.GetLogger()
	if chat, ok := core.ChatFromContext(ctx); ok && chat.GetLogger() != nil {
		logger = chat.GetLogger()
	}
	if label != "" {
		return logger.With("agent", label)
	}
	return logger
}

func subagentCallbacks(logger *slog.Logger, verbose bool) *llm.AgentCallbacks {
	startTime := time.Now()
	var toolCount atomic.Int64

	return &llm.AgentCallbacks{
		OnAdaptation: func(note llm.RequestAdaptation) {
			logger.Info("subagent_request_adapted",
				"feature", note.Feature,
				"count", note.Count,
				"message", note.Message,
			)
		},
		OnToolStart: func(calls []messages.ChatMessageToolCall) {
			toolCount.Add(int64(len(calls)))
			for _, tc := range calls {
				logger.Info("subagent_tool_started", "tool", tc.Name)
			}
		},
		OnToolEnd: func(tc messages.ChatMessageToolCall, result string, duration time.Duration, toolErr error) {
			if toolErr != nil {
				logger.Error("subagent_tool_failed",
					"tool", tc.Name,
					"duration_ms", duration.Milliseconds(),
					"error", toolErr.Error(),
				)
				return
			}
			preview := result
			if !verbose {
				preview = truncatePreview(preview, 60)
			}
			logger.Info("subagent_tool_completed",
				"tool", tc.Name,
				"duration_ms", duration.Milliseconds(),
				"result_size", len(result),
				"preview", preview,
			)
		},
		OnRetry: func(ev llm.RetryEvent) {
			if !ev.Waiting {
				return
			}
			fields := []any{
				"retry_count", ev.RetryCount,
				"delay_ms", ev.Delay.Milliseconds(),
				"source", ev.Source,
			}
			if ev.Err != nil {
				fields = append(fields, "error", ev.Err.Error())
			}
			logger.Warn("subagent_retry", fields...)
		},
		OnError: func(err error) {
			if errors.Is(err, context.Canceled) {
				logger.Info("subagent_stream_canceled")
				return
			}
			logger.Error("subagent_stream_error", "error", err.Error())
		},
		OnComplete: func(response *messages.ChatMessage) {
			fields := []any{"duration_ms", time.Since(startTime).Milliseconds()}
			if response != nil {
				in, out := response.GetInputTokens(), response.GetOutputTokens()
				if in > 0 || out > 0 {
					fields = append(fields, "input_tokens", in, "output_tokens", out)
				}
			}
			if n := toolCount.Load(); n > 0 {
				fields = append(fields, "tool_count", n)
			}
			logger.Info("subagent_request_complete", fields...)
		},
	}
}

// childModel returns spec.Model if set, else cfg.Bot.SubagentModel, else "" (inherit bot model).
func childModel(spec core.SubagentSpec) string {
	if model := strings.TrimSpace(spec.Model); model != "" {
		return model
	}
	if spec.Config != nil && spec.Config.Bot != nil {
		return spec.Config.Bot.SubagentModel
	}
	return ""
}

// childRegistry builds an unrestricted child registry (empty allow inherits child-safe tools).
func childRegistry(parent *tools.ToolRegistry, allow []string) (*tools.ToolRegistry, func(), error) {
	reg, _, release, err := childRegistryRestricted(parent, allow, false)
	return reg, release, err
}

// childRegistryRestricted builds a standalone snapshot registry for a child agent:
//   - when restrict is true and allow is empty, fails closed to an empty registry with disableTools=true;
//   - otherwise drops polly's subagent-forbidden tools and all channel-write tools, applies allow when
//     non-empty (still excluding forbidden/channel-write tools even on "*"), and snapshots matching tools
//     into a standalone ToolRegistry so closing it never closes parent MCP clients and mid-run /tools add
//     or native built-in markers cannot leak into the child.
func childRegistryRestricted(parent *tools.ToolRegistry, allow []string, restrict bool) (*tools.ToolRegistry, bool, func(), error) {
	if restrict && len(allow) == 0 {
		empty := tools.NewToolRegistry(nil)
		return empty, true, func() { _ = empty.Close() }, nil
	}
	if parent == nil {
		return nil, false, nil, errors.New("subagent has no tool registry")
	}
	for _, pattern := range allow {
		if err := config.ValidateToolPattern(pattern); err != nil {
			return nil, false, nil, err
		}
	}

	inherited := subagent.ChildRegistry(parent, nil)
	defer inherited.Close()

	var allowedTools []tools.Tool
	for _, tool := range inherited.All() {
		if tool == nil {
			continue
		}
		name := tool.GetName()
		if name == subagent.ToolName || core.IsChannelWriteTool(tool) {
			continue
		}
		if len(allow) > 0 && !matchesAnyToolPattern(allow, name) {
			continue
		}
		allowedTools = append(allowedTools, tool)
	}

	snapshot := tools.NewToolRegistry(allowedTools)
	release := func() { _ = snapshot.Close() }

	if len(allow) > 0 {
		if err := subagent.CheckChildTools(allow, snapshot, []string{}); err != nil {
			release()
			return nil, false, nil, err
		}
	}
	return snapshot, false, release, nil
}
