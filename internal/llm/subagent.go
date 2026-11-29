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
	if parent == nil {
		return errors.New("subagent has no tool registry")
	}
	_, release, err := childRegistry(parent, allow)
	if err != nil {
		return err
	}
	release()
	return nil
}

// RunSubagent runs one child agent to completion on a narrowed registry. It blocks; pass a context not tied to the turn.
func (p *PollyLLM) RunSubagent(ctx context.Context, spec core.SubagentSpec) (result core.SubagentResult, err error) {
	cfg := spec.Config
	if cfg == nil {
		return core.SubagentResult{}, errors.New("subagent has no configuration")
	}
	if spec.Registry == nil {
		return core.SubagentResult{}, errors.New("subagent has no tool registry")
	}

	logger := subagentLogger(ctx, spec.Label)
	defer func() {
		if r := recover(); r != nil {
			logger.Error("subagent_panic", "panic", r, "stack", string(debug.Stack()))
			result = core.SubagentResult{}
			err = fmt.Errorf("subagent panic: %v", r)
		}
	}()

	registry, release, err := childRegistry(spec.Registry, spec.Tools)
	if err != nil {
		return core.SubagentResult{}, err
	}
	defer release()

	agent := CreateAgent(p.client, registry, llm.AgentConfig{
		MaxIterations: childMaxIterations,
		ToolTimeout:   cfg.API.Timeout,
		ArtifactStore: spec.Artifacts,
	})
	defer agent.Close()

	prompt := fmt.Sprintf(childPrompt, cfg.Server.Nick)
	share := messageShare(cfg.Session.MaxContext, contextFloor(prompt, registry.All()))
	task, err := boundMessage(ctx, spec.Artifacts, messages.ChatMessage{Role: messages.MessageRoleUser, Content: spec.Task}, share)
	if err != nil {
		return core.SubagentResult{}, err
	}
	req := NewCompletionRequest(cfg, []messages.ChatMessage{
		{Role: messages.MessageRoleSystem, Content: prompt},
		task,
	}, cfg.Session.MaxContext, registry.All())
	if model := childModel(spec); model != "" {
		req.Model = model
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

// childModel returns the configured subagent model; "" inherits the bot's model.
func childModel(spec core.SubagentSpec) string {
	return spec.Config.Bot.SubagentModel
}

// childRegistry derives a child's tools: polly drops spawn/coordination, we drop channel writes
// and snapshot the allowed tool set so mid-run /tools add cannot expose new channel-write tools.
// release leaves the parent and its MCP connections open.
func childRegistry(parent *tools.ToolRegistry, allow []string) (*tools.ToolRegistry, func(), error) {
	inherited := subagent.ChildRegistry(parent, allow)
	// Children may read the channel, never write to it.
	channelWrites := core.ChannelWriteTools(inherited)
	denied := make(map[string]bool, len(channelWrites))
	for _, name := range channelWrites {
		denied[name] = true
	}
	var allowedNames []string
	for _, tool := range inherited.All() {
		if denied[tool.GetName()] || core.IsChannelWriteTool(tool) {
			continue
		}
		allowedNames = append(allowedNames, tool.GetName())
	}
	var opts []tools.DeriveOption
	if len(allowedNames) == 0 {
		opts = append(opts, tools.DenyTools("*"))
	} else {
		opts = append(opts, tools.AllowTools(allowedNames...))
		if len(channelWrites) > 0 {
			opts = append(opts, tools.DenyTools(channelWrites...))
		}
	}
	child := inherited.Derive(opts...)
	release := func() {
		child.Close()
		inherited.Close()
	}
	if err := subagent.CheckChildTools(allow, child); err != nil {
		release()
		return nil, nil, err
	}
	return child, release, nil
}
