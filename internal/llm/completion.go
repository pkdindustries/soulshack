package llm

import (
	"fmt"
	"path"
	"strings"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/subagent"
	"github.com/alexschlessinger/pollytool/tools"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/memory"
)

type CompletionRequest = llm.CompletionRequest

// summarized reports whether msgs include a compaction summary; cleared tool results don't count.
func summarized(msgs []messages.ChatMessage) bool {
	for _, msg := range msgs {
		if c, ok := msg.Compaction(); ok && c.Summary != "" {
			return true
		}
	}
	return false
}

// checkContextUsage warns from the request polly sent, not the transcript or billing.
func checkContextUsage(turn *core.Turn, usage memory.ContextUsage) {
	previous, _ := turn.Conversation.Usage()
	if usage.Compacted && !previous.Compacted {
		turn.ReplyAction("Model input compacted: older exchanges are now a summary")
		return
	}
	level := func(u memory.ContextUsage) int {
		if u.Budget <= 0 {
			return 0
		}
		percentage := float64(u.EstimatedTokens) / float64(u.Budget) * 100
		if percentage >= 90 {
			return 90
		}
		if percentage >= 75 {
			return 75
		}
		return 0
	}
	if current := level(usage); current > level(previous) {
		turn.ReplyAction(fmt.Sprintf("Model input reached %d%% of its context budget", current))
	}
}

func NewCompletionRequest(config *config.Configuration, history []messages.ChatMessage, budget int, tools []tools.Tool) *CompletionRequest {
	// Parse thinking effort - validated at config load time
	thinkingEffort, _ := llm.ParseThinkingEffort(config.Model.ThinkingEffort)

	req := &CompletionRequest{
		// BaseURL is set per provider at dispatch.
		Timeout:   config.API.Timeout,
		Model:     config.Model.Model,
		MaxTokens: config.Model.MaxTokens,
		Messages:  history,
		// Polly compacts the request, not the stored transcript, to this.
		MaxContextTokens: budget,
		Temperature:      llm.Float32Ptr(config.Model.Temperature),
		Sampling: llm.Sampling{
			TopP:            config.Model.TopP,
			TopK:            config.Model.TopK,
			MinP:            config.Model.MinP,
			PresencePenalty: config.Model.PresencePenalty,
		},
		Tools:          tools,
		ThinkingEffort: thinkingEffort,
	}

	if !config.Model.Stream {
		req.StreamMode = llm.Buffered
	}

	return req
}

// Complete appends msg and streams the reply. Callers must drain the stream so the turn is saved.
func Complete(turn *core.Turn, msg string) core.CompletionStream {
	return complete(turn, msg, false)
}

// CompleteWithoutDelegating is Complete without the spawn tool or channel-write
// tools, for turns nobody interactively requested (child reports, passive URL/op/join turns).
func CompleteWithoutDelegating(turn *core.Turn, msg string) core.CompletionStream {
	return complete(turn, msg, true, subagent.ToolName)
}

// CompleteWithoutTools appends msg and streams a reply with zero tools enabled:
// empty CompletionRequest.Tools, an empty standalone registry, DisableTools=true,
// and no private built-in tools.
func CompleteWithoutTools(turn *core.Turn, msg string) core.CompletionStream {
	return completeWithOptions(turn, msg, nil, turnOptions{
		restricted:      true,
		disableTools:    true,
		disableBuiltins: true,
	})
}

// CompleteWithAllowedTools appends msg and streams a reply offering only tools in
// the registry matching allowPatterns (via path.Match), unconditionally excluding
// spawn_agent and channel-write tools even when "*" is passed. It fails closed to
// zero tools (DisableTools=true) when allowPatterns is empty or matches nothing.
func CompleteWithAllowedTools(turn *core.Turn, msg string, allowPatterns []string) core.CompletionStream {
	allowed := filterAllowedTools(turn.GetSystem().GetToolRegistry(), allowPatterns)
	if len(allowed) == 0 {
		return CompleteWithoutTools(turn, msg)
	}
	return completeWithOptions(turn, msg, allowed, turnOptions{
		restricted:      true,
		disableBuiltins: true,
	})
}

// matchesAnyToolPattern reports whether name matches any non-empty path.Match pattern.
func matchesAnyToolPattern(patterns []string, name string) bool {
	for _, pattern := range patterns {
		if pattern == "" {
			continue
		}
		if matched, err := path.Match(pattern, name); err == nil && matched {
			return true
		}
	}
	return false
}

// filterAllowedTools selects only registry tools matching allowPatterns while
// unconditionally excluding spawn_agent and channel-write tools.
func filterAllowedTools(registry *tools.ToolRegistry, allowPatterns []string) []tools.Tool {
	if registry == nil || len(allowPatterns) == 0 {
		return nil
	}
	var allowed []tools.Tool
	for _, tool := range registry.All() {
		if tool == nil {
			continue
		}
		name := tool.GetName()
		if name == subagent.ToolName || core.IsChannelWriteTool(tool) {
			continue
		}
		if matchesAnyToolPattern(allowPatterns, name) {
			allowed = append(allowed, tool)
		}
	}
	return allowed
}

// withoutToolBlocks rewrites tool calls and tool results as plain text, for a request that
// offers no tools. Some providers refuse tool_use/tool_result blocks when the request defines
// no tools, and a zero-tool turn (relay, op, join, tool-less child) usually follows history
// that has them. Only the request is rewritten; the stored transcript keeps the originals.
func withoutToolBlocks(msgs []messages.ChatMessage) []messages.ChatMessage {
	flattened := false
	for _, msg := range msgs {
		if len(msg.ToolCalls) > 0 || msg.Role == messages.MessageRoleTool {
			flattened = true
			break
		}
	}
	if !flattened {
		return msgs
	}

	out := make([]messages.ChatMessage, 0, len(msgs))
	for _, msg := range msgs {
		switch {
		case msg.Role == messages.MessageRoleTool:
			name := msg.ToolName
			if name == "" {
				name = "tool"
			}
			flat := messages.ChatMessage{
				Role:     messages.MessageRoleUser,
				Content:  fmt.Sprintf("[%s result] %s", name, msg.GetContent()),
				Metadata: msg.Metadata,
			}
			for _, part := range msg.Parts {
				if part.Type != "text" {
					flat.Parts = append(flat.Parts, part)
				}
			}
			out = append(out, flat)
		case len(msg.ToolCalls) > 0:
			flat := msg
			var calls []string
			for _, tc := range msg.ToolCalls {
				calls = append(calls, fmt.Sprintf("[called %s %s]", tc.Name, truncatePreview(tc.Arguments, 200)))
			}
			flat.ToolCalls = nil
			if flat.StopReason == messages.StopReasonToolUse {
				flat.StopReason = ""
			}
			note := strings.Join(calls, "\n")
			if text := flat.GetContent(); strings.TrimSpace(text) != "" {
				note = text + "\n" + note
			}
			flat.Content = note
			flat.TextBlocks = nil
			var parts []messages.ContentPart
			for _, part := range msg.Parts {
				if part.Type != "text" {
					parts = append(parts, part)
				}
			}
			flat.Parts = parts
			out = append(out, flat)
		default:
			out = append(out, msg)
		}
	}
	return out
}

// Drain replies with every chunk and reports whether the run succeeded with a nonempty reply.
func Drain(stream core.CompletionStream, reply func(string)) bool {
	answered := false
	for chunk := range stream.Chunks {
		answered = answered || strings.TrimSpace(chunk) != ""
		reply(chunk)
	}
	return <-stream.Done == nil && answered
}

func complete(turn *core.Turn, msg string, denyChannelWrites bool, without ...string) core.CompletionStream {
	denyChannelWrites = denyChannelWrites || turn.Silent

	denied := make(map[string]bool, len(without))
	deniedList := make([]string, 0, len(without))
	addDenied := func(name string) {
		if name == "" || denied[name] {
			return
		}
		denied[name] = true
		deniedList = append(deniedList, name)
	}
	for _, name := range without {
		addDenied(name)
	}

	var allTools []tools.Tool
	if registry := turn.GetSystem().GetToolRegistry(); registry != nil {
		if denyChannelWrites {
			for _, name := range core.ChannelWriteTools(registry) {
				addDenied(name)
			}
		}
		for _, tool := range registry.All() {
			if denied[tool.GetName()] {
				continue
			}
			if denyChannelWrites && core.IsChannelWriteTool(tool) {
				addDenied(tool.GetName())
				continue
			}
			allTools = append(allTools, tool)
		}
	}

	restricted := denyChannelWrites || len(deniedList) > 0
	return completeWithOptions(turn, msg, allTools, turnOptions{
		denied:     deniedList,
		restricted: restricted,
	})
}

func completeWithOptions(turn *core.Turn, msg string, offeredTools []tools.Tool, opts turnOptions) core.CompletionStream {
	cfg := turn.GetConfig()
	history := turn.Conversation.Messages()

	if opts.disableTools {
		offeredTools = nil
	}
	includeBuiltins := !opts.disableTools && !opts.disableBuiltins

	budget := turn.GetSystem().GetMemory().Budget()
	share := messageShare(budget, contextFloorFor(cfg.Bot.Prompt, offeredTools, includeBuiltins))
	var store artifacts.Store
	if includeBuiltins {
		store = turn.Conversation.Artifacts()
	}
	cmsg, err := boundMessage(turn, store, messages.ChatMessage{
		Role:    messages.MessageRoleUser,
		Content: msg,
	}, share)
	if err != nil {
		// Send it unbounded; it may still fit.
		loggerFor(turn).Error("message_bound_failed", "error", err)
	}
	loggerFor(turn).Info("message_received", "message", truncatePreview(msg, 100))
	if err := turn.Conversation.Append([]messages.ChatMessage{cmsg}); err != nil {
		loggerFor(turn).Error("conversation_append_failed", "error", err)
	}

	// Prompt is rebuilt per request, not stored, so /set prompt applies at once.
	request := make([]messages.ChatMessage, 0, len(history)+2)
	if prompt := strings.TrimSpace(cfg.Bot.Prompt); prompt != "" {
		request = append(request, messages.ChatMessage{Role: messages.MessageRoleSystem, Content: prompt})
	}
	if opts.disableTools {
		history = withoutToolBlocks(history)
	}
	request = append(request, history...)
	request = append(request, cmsg)

	req := NewCompletionRequest(cfg, request, budget, offeredTools)
	if pollyLLM, ok := turn.GetSystem().GetLLM().(*PollyLLM); ok {
		return pollyLLM.chatCompletionStream(turn, req, cfg, opts)
	}
	return turn.GetSystem().GetLLM().ChatCompletionStream(turn, req)
}
