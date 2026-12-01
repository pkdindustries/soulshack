package llm

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	polly "github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
	mocktest "pkdindustries/soulshack/internal/testutil"
)

func TestComplete_ContextCancellation(t *testing.T) {
	mockSys := mocktest.NewMockSystem(t)

	// MockLLM with delay to allow cancellation mid-stream
	mockSys.LLM = &mocktest.MockLLM{
		Responses: []string{"First", "Second", "Third", "Fourth", "Fifth"},
		Delay:     50 * time.Millisecond,
	}

	// Create cancellable context
	ctx, cancel := context.WithCancel(context.Background())

	mockCtx := mocktest.NewMockContext().
		WithContext(ctx).
		WithSystem(mockSys).
		WithConversation(mockSys.Conversation(t, "test")).
		WithArgs("hello")

	// Start completion
	outch := Complete(mockCtx.Turn(), "test message").Chunks

	// Read first response
	firstResp := <-outch

	// Cancel after receiving first response
	cancel()

	// Give time for cancellation to propagate
	time.Sleep(100 * time.Millisecond)

	// Count remaining responses (should be minimal due to cancellation)
	remaining := 0
	for range outch {
		remaining++
	}

	// We should have stopped early due to cancellation
	// First response received, then cancellation should prevent most/all remaining
	if remaining >= 4 {
		t.Errorf("expected cancellation to stop stream early, got first response %q and %d more", firstResp, remaining)
	}
}

func TestComplete_Timeout(t *testing.T) {
	mockSys := mocktest.NewMockSystem(t)

	// MockLLM with long delay
	mockSys.LLM = &mocktest.MockLLM{
		Responses: []string{"Response1", "Response2", "Response3"},
		Delay:     200 * time.Millisecond,
	}

	// Create context with short timeout
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	mockCtx := mocktest.NewMockContext().
		WithContext(ctx).
		WithSystem(mockSys).
		WithConversation(mockSys.Conversation(t, "test")).
		WithArgs("hello")

	// Start completion
	outch := Complete(mockCtx.Turn(), "test message").Chunks

	// Collect all responses
	var responses []string
	for resp := range outch {
		responses = append(responses, resp)
	}

	// With 100ms timeout and 200ms delay per response, we should get 0 or 1 responses
	if len(responses) > 1 {
		t.Errorf("expected timeout to limit responses, got %d: %v", len(responses), responses)
	}
}

func TestComplete_SetsProjectionBudget(t *testing.T) {
	mockSys := mocktest.NewMockSystem(t)
	mockLLM := &mocktest.MockLLM{Responses: []string{"ok"}}
	mockSys.LLM = mockLLM

	mockCtx := mocktest.NewMockContext().
		WithSystem(mockSys).
		WithConversation(mockSys.Conversation(t, "test")).
		WithArgs("hello")

	for range Complete(mockCtx.Turn(), "test message").Chunks {
	}

	if mockLLM.LastRequest == nil {
		t.Fatal("no completion request captured")
	}
	if mockLLM.LastRequest.MaxContextTokens != 100000 {
		t.Fatalf("MaxContextTokens = %d, want 100000 (config maxcontext)",
			mockLLM.LastRequest.MaxContextTokens)
	}
}

func TestComplete_NoLeakedGoroutines(t *testing.T) {
	mockSys := mocktest.NewMockSystem(t)
	mockSys.LLM = &mocktest.MockLLM{
		Responses: []string{"Quick response"},
	}

	mockCtx := mocktest.NewMockContext().
		WithSystem(mockSys).
		WithConversation(mockSys.Conversation(t, "test")).
		WithArgs("hello")

	for range Complete(mockCtx.Turn(), "test message").Chunks {
	}

	// If we reach here without hanging, goroutines cleaned up properly
	// (This is a basic sanity check - more thorough testing would use runtime.NumGoroutine)
}

func TestComplete_PropagatesSampling(t *testing.T) {
	mockSys := mocktest.NewMockSystem(t)
	mocktest.SetConfig(t, mockSys, func(c *config.Configuration) {
		c.Model.TopP = 0.92
		c.Model.TopK = 40
		c.Model.MinP = 0.05
		c.Model.PresencePenalty = 1.25
	})
	mockLLM := &mocktest.MockLLM{Responses: []string{"ok"}}
	mockSys.LLM = mockLLM

	mockCtx := mocktest.NewMockContext().
		WithSystem(mockSys).
		WithConversation(mockSys.Conversation(t, "test")).
		WithArgs("hello")

	for range Complete(mockCtx.Turn(), "test message").Chunks {
	}

	if mockLLM.LastRequest == nil {
		t.Fatal("no completion request captured")
	}
	want := polly.Sampling{TopP: 0.92, TopK: 40, MinP: 0.05, PresencePenalty: 1.25}
	if mockLLM.LastRequest.Sampling != want {
		t.Fatalf("Sampling = %+v, want %+v", mockLLM.LastRequest.Sampling, want)
	}
}

func TestPollyLLM_LogsSamplingAdaptation(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Model.Model = "anthropic/claude-sonnet-4-5"
		c.Model.MinP = 0.05
	})
	var seen *polly.CompletionRequest
	sys.LLM = &PollyLLM{client: completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
		cp := *req
		seen = &cp
		return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "ok", StopReason: messages.StopReasonEndTurn}
	})}

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx := mocktest.NewMockContext().
		WithSystem(sys).
		WithConversation(sys.Conversation(t, "test")).
		WithLogger(logger)

	stream := Complete(ctx.Turn(), "hello")
	for range stream.Chunks {
	}
	if err := <-stream.Done; err != nil {
		t.Fatalf("Complete failed: %v", err)
	}
	if seen == nil {
		t.Fatal("model did not receive request")
	}
	if seen.Sampling.MinP != 0 {
		t.Fatalf("expected polly Prepare to omit min_p for anthropic, got %+v", seen.Sampling)
	}
	if !strings.Contains(logs.String(), "request_adapted") || !strings.Contains(logs.String(), "min_p") {
		t.Fatalf("expected request_adapted log for min_p, got:\n%s", logs.String())
	}
}

func TestOllamaZeroMaxTokensUsesUnlimitedSentinel(t *testing.T) {
	t.Run("NewCompletionRequest", func(t *testing.T) {
		for _, tc := range []struct {
			model     string
			maxTokens int
			want      int
		}{
			{"ollama/qwen3", 0, -1},
			{"Ollama/Llama3", 0, -1},
			{"ollama/qwen3", 512, 512},
			{"openai/gpt-4o", 0, 0},
			{"anthropic/claude-sonnet-4-5", 0, 0},
		} {
			cfg := mocktest.DefaultTestConfig()
			cfg.Model.Model = tc.model
			cfg.Model.MaxTokens = tc.maxTokens
			req := NewCompletionRequest(cfg, nil, 0, nil)
			if req.MaxTokens != tc.want {
				t.Errorf("NewCompletionRequest(%q, maxTokens=%d) = %d, want %d", tc.model, tc.maxTokens, req.MaxTokens, tc.want)
			}
		}
	})

	t.Run("RunSubagent resolves against effective child model", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			parentModel string
			parentMax   int
			childModel  string
			childMax    int
			want        int
		}{
			{"openai parent -> ollama child with 0", "openai/gpt-4o", 0, "ollama/qwen3", 0, -1},
			{"ollama parent -> openai child with 0", "ollama/qwen3", 0, "openai/gpt-4o", 0, 0},
			{"ollama parent -> inherited ollama child with 0", "Ollama/Qwen3", 0, "", 0, -1},
			{"ollama parent -> ollama child explicit positive", "ollama/qwen3", 0, "ollama/qwen3", 256, 256},
			{"ollama parent positive -> inherited", "ollama/qwen3", 1024, "", 0, 1024},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sys := mocktest.NewMockSystem(t)
				mocktest.SetConfig(t, sys, func(c *config.Configuration) {
					c.Model.Model = tc.parentModel
					c.Model.MaxTokens = tc.parentMax
				})
				var gotMax int
				model := &PollyLLM{client: completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
					gotMax = req.MaxTokens
					return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "ok", StopReason: messages.StopReasonEndTurn}
				})}
				if _, err := model.RunSubagent(context.Background(), core.SubagentSpec{
					Task:          "work",
					Label:         "child",
					Model:         tc.childModel,
					MaxTokens:     tc.childMax,
					RestrictTools: true,
					Config:        sys.GetConfig(),
				}); err != nil {
					t.Fatalf("RunSubagent failed: %v", err)
				}
				if gotMax != tc.want {
					t.Fatalf("req.MaxTokens = %d, want %d", gotMax, tc.want)
				}
			})
		}
	})
}
