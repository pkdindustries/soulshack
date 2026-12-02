package llm

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	polly "github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/subagent"
	"github.com/alexschlessinger/pollytool/tools"
	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
	mocktest "pkdindustries/soulshack/internal/testutil"
)

type completionFunc func(context.Context, *polly.CompletionRequest) messages.ChatMessage

func (f completionFunc) ChatCompletionStream(ctx context.Context, req *polly.CompletionRequest, processor polly.EventStreamProcessor) <-chan *messages.StreamEvent {
	input := make(chan messages.ChatMessage, 1)
	input <- f(ctx, req)
	close(input)
	return processor.ProcessMessagesToEvents(ctx, input)
}

// The summary marker names read_transcript, which the agent must offer.
func TestCompletionSummaryRecommendsOfferedTools(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	sys.Memory.SetBudget(3000)
	// Prompt plus old exchange exceed the budget, forcing a summary.
	mocktest.SetConfig(t, sys, func(c *config.Configuration) { c.Bot.Prompt = strings.Repeat("a", 6000) })
	ctx := mocktest.NewMockContext().WithSystem(sys)
	modelCalls, summarized := 0, 0
	sys.LLM = &PollyLLM{client: completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
		modelCalls++
		offered := map[string]bool{}
		for _, tool := range req.Tools {
			offered[tool.GetName()] = true
		}
		recommended := map[string]bool{}
		transcript := ""
		for _, msg := range req.Messages {
			transcript += msg.Content
		}
		if isSummaryRequest(req) {
			return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "a summary of the old exchange", StopReason: messages.StopReasonEndTurn}
		}
		if strings.Contains(transcript, "call read_transcript") {
			summarized++
		}
		for _, msg := range req.Messages {
			for _, name := range polly.BuiltinToolNames() {
				if strings.Contains(msg.Content, name) {
					recommended[name] = true
				}
			}
		}
		for name := range recommended {
			if !offered[name] {
				t.Errorf("the summary recommends %s, which the request does not offer", name)
			}
		}
		return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "done", StopReason: messages.StopReasonEndTurn}
	})}
	core.WithConversation(ctx, "seed", func(turn *core.Turn) {
		turn.Conversation.Append([]messages.ChatMessage{
			{Role: messages.MessageRoleUser, Content: strings.Repeat("old", 1600)},
			{Role: messages.MessageRoleAssistant, Content: "old answer"},
		})
	}, nil)
	for i := range 2 {
		ctx.Actions = nil
		core.WithConversation(ctx, "complete", func(turn *core.Turn) {
			for range Complete(turn, "new question").Chunks {
			}
			usage, ok := turn.Conversation.Usage()
			if !ok || !usage.Compacted {
				t.Fatalf("usage = %+v, recorded=%v", usage, ok)
			}
		}, nil)
		if i == 0 {
			if len(ctx.Actions) != 1 || ctx.Actions[0] != "Model input compacted: older exchanges are now a summary" {
				t.Fatalf("compaction notice = %v", ctx.Actions)
			}
		} else if len(ctx.Actions) != 0 {
			t.Fatalf("compaction notice repeated: %v", ctx.Actions)
		}
	}
	if summarized == 0 {
		t.Error("no request carried a summary pointing at read_transcript")
	}
	// Two turns plus one summary.
	if modelCalls != 3 {
		t.Fatalf("model calls = %d, want 3", modelCalls)
	}
}

// isSummaryRequest matches either of polly's summarize requests.
func isSummaryRequest(req *polly.CompletionRequest) bool {
	for _, msg := range req.Messages {
		if strings.Contains(msg.Content, "Summarize the conversation above") {
			return true
		}
	}
	return false
}

// Dropping builtins must not disturb the caller's tools.
func TestCreateAgentWithoutAStoreDropsPollyBuiltins(t *testing.T) {
	registry := tools.NewToolRegistry([]tools.Tool{}, tools.WithUnsafeNoSandbox())
	registry.Register(&tools.Func{
		Name: "irc__action",
		Desc: "send an action",
		Run:  func(context.Context, tools.Args) (string, error) { return "ok", nil },
	})

	var offered []tools.Tool
	client := completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
		offered = req.Tools
		return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "done", StopReason: messages.StopReasonEndTurn}
	})
	agent := CreateAgent(client, registry, polly.AgentConfig{MaxIterations: turnMaxIterations, ToolTimeout: time.Second})
	defer agent.Close()
	if _, err := agent.Run(context.Background(), &polly.CompletionRequest{Messages: messages.User("hello")}, nil); err != nil {
		t.Fatal(err)
	}

	names := make(map[string]bool, len(offered))
	for _, tool := range offered {
		names[tool.GetName()] = true
	}
	for _, builtin := range polly.BuiltinToolNames() {
		if names[builtin] {
			t.Errorf("agent offered polly built-in %s", builtin)
		}
	}
	if !names["irc__action"] {
		t.Errorf("agent did not offer the caller's tools; got %v", names)
	}
	if _, ok := registry.Get("irc__action"); !ok {
		t.Error("agent removed a tool from the shared registry")
	}
}

func TestCreateAgentWithAStoreOffersPollyBuiltins(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	var offered []tools.Tool
	client := completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
		offered = req.Tools
		return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "done", StopReason: messages.StopReasonEndTurn}
	})
	conversation := sys.Conversation(t, "#chan")
	agent := CreateAgent(client, sys.ToolRegistry, polly.AgentConfig{MaxIterations: turnMaxIterations, ArtifactStore: conversation.Artifacts()})
	defer agent.Close()
	if _, err := agent.Run(context.Background(), &polly.CompletionRequest{Messages: messages.User("hello")}, nil); err != nil {
		t.Fatal(err)
	}

	names := make(map[string]bool, len(offered))
	for _, tool := range offered {
		names[tool.GetName()] = true
	}
	for _, builtin := range polly.ReadOnlyBuiltinNames() {
		if !names[builtin] {
			t.Errorf("agent did not offer polly built-in %s; got %v", builtin, names)
		}
	}
	if names[polly.BuiltinRestoreArtifact] {
		t.Errorf("agent must never offer %s by default; got %v", polly.BuiltinRestoreArtifact, names)
	}
}

func TestPollyCompactsOldestExchangesButKeepsThemStored(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	ctx := mocktest.NewMockContext().WithSystem(sys)
	const budget = 2000
	sys.Memory.SetBudget(budget)
	modelCalls := 0
	sys.LLM = &PollyLLM{client: completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
		modelCalls++
		if isSummaryRequest(req) {
			return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "a summary of the old exchanges", StopReason: messages.StopReasonEndTurn}
		}
		for _, msg := range req.Messages {
			if strings.Contains(msg.Content, "OLDEST_PRIVATE_HISTORY") {
				t.Error("oldest exchange was still sent verbatim to the provider")
			}
		}
		return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "final reply", StopReason: messages.StopReasonEndTurn}
	})}

	core.WithConversation(ctx, "complete", func(turn *core.Turn) {
		for i := 0; i < 8; i++ {
			content := strings.Repeat("word ", 1000)
			if i == 0 {
				content = "OLDEST_PRIVATE_HISTORY " + content
			}
			turn.Conversation.Append([]messages.ChatMessage{
				{Role: messages.MessageRoleUser, Content: content},
				{Role: messages.MessageRoleAssistant, Content: "old reply"},
			})
		}
		for range Complete(turn, "new question").Chunks {
		}
	}, nil)

	conversation := sys.Conversation(t, ctx.GetConversationKey())
	history := conversation.Messages()
	// 16 seeded, question, usage record, summary marker, reply.
	if len(history) != 20 || history[len(history)-1].Content != "final reply" {
		t.Fatalf("stored transcript = %d messages, want 20 ending in the final reply", len(history))
	}
	if !strings.Contains(history[0].Content, "OLDEST_PRIVATE_HISTORY") {
		t.Fatal("the oldest exchange was dropped from the stored transcript")
	}
	// The question is stored once.
	questions, summaries := 0, 0
	for _, msg := range history {
		if msg.Content == "new question" {
			questions++
		}
		if c, ok := msg.Compaction(); ok && c.Summary != "" {
			summaries++
		}
	}
	if questions != 1 {
		t.Fatalf("user message written %d times", questions)
	}
	if summaries != 1 {
		t.Fatalf("stored %d summary markers, want the one the turn compacted into", summaries)
	}

	usage, ok := conversation.Usage()
	if !ok || usage.Budget != budget || usage.EstimatedTokens <= 0 || usage.EstimatedTokens > budget {
		t.Fatalf("recorded usage = %+v, found=%v", usage, ok)
	}
	if !usage.Compacted {
		t.Fatalf("request fit the budget without compacting: %+v", usage)
	}
	// Summary, then answer.
	if modelCalls != 2 {
		t.Fatalf("model calls = %d, want 2", modelCalls)
	}
}

// irc__action stays unannounced: announcing it would echo its own message.
func TestToolActionsAnnounceSpawningButNotActions(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	mocktest.SetConfig(t, sys, func(c *config.Configuration) { c.Bot.ShowToolActions = true })
	ctx := mocktest.NewMockContext().WithSystem(sys)

	core.WithConversation(ctx, "tools", func(turn *core.Turn) {
		handler := newCallbackHandler(turn, turn.NewChunkWriter(make(chan string, 1)), turn.GetConfig())
		handler.build().OnToolStart([]messages.ChatMessageToolCall{
			{Name: "irc__action"},
			{Name: subagent.ToolName},
			{Name: "irc__names"},
		})
	}, nil)

	actions := ctx.AllActions()
	if len(actions) != 1 || actions[0] != "calling "+subagent.ToolName+", names" {
		t.Fatalf("unexpected announcement: %q", actions)
	}
}

type errorStreamClient struct {
	err error
}

func (c errorStreamClient) ChatCompletionStream(_ context.Context, _ *polly.CompletionRequest, _ polly.EventStreamProcessor) <-chan *messages.StreamEvent {
	ch := make(chan *messages.StreamEvent, 1)
	ch <- &messages.StreamEvent{Type: messages.EventTypeError, Error: c.err}
	close(ch)
	return ch
}

func TestUnreportedAgentErrorsEmitSingleLine(t *testing.T) {
	t.Run("deadline exceeded emits single timeout line", func(t *testing.T) {
		sys := mocktest.NewMockSystem(t)
		sys.LLM = &PollyLLM{client: slowCancelClient{}}
		timedCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		ctx := mocktest.NewMockContext().WithContext(timedCtx).WithSystem(sys)

		var chunks []string
		var doneErr error
		core.WithConversation(ctx, "timeout", func(turn *core.Turn) {
			stream := Complete(turn, "hello")
			for chunk := range stream.Chunks {
				chunks = append(chunks, chunk)
			}
			doneErr = <-stream.Done
		}, nil)
		if !errors.Is(doneErr, context.DeadlineExceeded) {
			t.Fatalf("doneErr = %v, want context.DeadlineExceeded", doneErr)
		}
		if len(chunks) != 1 || chunks[0] != "Error: request timed out" {
			t.Fatalf("chunks = %q, want single timeout error", chunks)
		}
	})

	t.Run("context canceled stays silent", func(t *testing.T) {
		sys := mocktest.NewMockSystem(t)
		sys.LLM = &PollyLLM{client: slowCancelClient{}}
		cancelCtx, cancel := context.WithCancel(context.Background())
		ctx := mocktest.NewMockContext().WithContext(cancelCtx).WithSystem(sys)

		var chunks []string
		var doneErr error
		core.WithConversation(ctx, "cancel", func(turn *core.Turn) {
			stream := Complete(turn, "hello")
			cancel()
			for chunk := range stream.Chunks {
				chunks = append(chunks, chunk)
			}
			doneErr = <-stream.Done
		}, nil)
		if !errors.Is(doneErr, context.Canceled) {
			t.Fatalf("doneErr = %v, want context.Canceled", doneErr)
		}
		if len(chunks) != 0 {
			t.Fatalf("canceled turn emitted %q, want silence", chunks)
		}
	})

	t.Run("reported provider error is not duplicated", func(t *testing.T) {
		sys := mocktest.NewMockSystem(t)
		sys.LLM = &PollyLLM{client: errorStreamClient{err: errors.New("upstream 500")}}
		ctx := mocktest.NewMockContext().WithSystem(sys)

		var chunks []string
		var doneErr error
		core.WithConversation(ctx, "provider-err", func(turn *core.Turn) {
			stream := Complete(turn, "hello")
			for chunk := range stream.Chunks {
				chunks = append(chunks, chunk)
			}
			doneErr = <-stream.Done
		}, nil)
		if doneErr == nil {
			t.Fatal("expected error from provider failure")
		}
		if len(chunks) != 1 || chunks[0] != "Error: LLM request failed" {
			t.Fatalf("chunks = %q, want single provider error line", chunks)
		}
	})

	t.Run("formatTurnError uses Stopped prefix for wrapped context errors", func(t *testing.T) {
		wrappedOverflow := errors.Join(&polly.ContextOverflowError{Window: 8192}, context.DeadlineExceeded)
		if got := formatTurnError(wrappedOverflow); got != "Stopped: this does not fit the model's 8192-token context window" {
			t.Fatalf("formatTurnError(wrappedOverflow) = %q", got)
		}
		wrappedLimit := errors.Join(&polly.ContextLimitError{EstimatedTokens: 5000, Limit: 4000}, context.DeadlineExceeded)
		if got := formatTurnError(wrappedLimit); got != "Stopped: this needs about 5000 tokens of context and only 4000 fit" {
			t.Fatalf("formatTurnError(wrappedLimit) = %q", got)
		}
	})
}
