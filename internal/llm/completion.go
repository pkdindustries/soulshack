package llm

import (
	"fmt"
	"path"
	"strings"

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
	var allTools []tools.Tool
	if registry := turn.GetSystem().GetToolRegistry(); registry != nil {
		allTools = registry.All()
	}
	return completeWithOptions(turn, msg, allTools, turnOptions{})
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

// BoundForStorage bounds a message appended to turn's conversation outside a completion
// (an agent's report recorded as channel memory) against the channel's live main-turn
// floor: over its share, it is stored as an artifact and cut to head and tail.
func BoundForStorage(turn *core.Turn, msg messages.ChatMessage) messages.ChatMessage {
	cfg := turn.GetConfig()
	prompt, model := "", ""
	if cfg != nil {
		if cfg.Bot != nil {
			prompt = cfg.Bot.Prompt
		}
		if cfg.Model != nil {
			model = cfg.Model.Model
		}
	}
	live := turn.GetSystem().GetToolRegistry()
	budget := turn.GetSystem().GetMemory().Budget()
	share := messageShare(budget, contextFloorForRegistry(live, prompt, true, false, model))
	store := turn.Conversation.Artifacts()
	bounded, err := llm.BoundMessage(turn, store, msg, share, store != nil)
	if err != nil {
		loggerFor(turn).Error("message_bound_failed", "error", err)
		return msg
	}
	return bounded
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

func completeWithOptions(turn *core.Turn, msg string, offeredTools []tools.Tool, opts turnOptions) core.CompletionStream {
	cfg := turn.GetConfig()
	history := turn.Conversation.Messages()

	if opts.disableTools {
		offeredTools = nil
	}
	includeBuiltins := !opts.disableTools && !opts.disableBuiltins

	prompt, model := "", ""
	if cfg != nil {
		if cfg.Bot != nil {
			prompt = cfg.Bot.Prompt
		}
		if cfg.Model != nil {
			model = cfg.Model.Model
		}
	}

	budget := turn.GetSystem().GetMemory().Budget()
	var floor int
	if opts.disableTools {
		floor = contextFloorForRegistry(nil, prompt, false, true, model)
	} else {
		floorReg, release := offeredRegistry(turn.GetSystem().GetToolRegistry(), offeredTools, opts.denied, opts.restricted)
		floor = contextFloorForRegistry(floorReg, prompt, includeBuiltins, false, model)
		release()
	}
	share := messageShare(budget, floor)
	// Every turn bounds its incoming message, zero-tool turns included: a relayed child
	// report is the largest message a conversation ever receives.
	cmsg, err := llm.BoundMessage(turn, turn.Conversation.Artifacts(), messages.ChatMessage{
		Role:    messages.MessageRoleUser,
		Content: msg,
	}, share, includeBuiltins)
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
	if trimmed := strings.TrimSpace(prompt); trimmed != "" {
		request = append(request, messages.ChatMessage{Role: messages.MessageRoleSystem, Content: trimmed})
	}
	request = append(request, history...)
	request = append(request, cmsg)

	req := NewCompletionRequest(cfg, request, budget, offeredTools)
	if pollyLLM, ok := turn.GetSystem().GetLLM().(*PollyLLM); ok {
		return pollyLLM.chatCompletionStream(turn, req, cfg, opts)
	}
	return turn.GetSystem().GetLLM().ChatCompletionStream(turn, req)
}
