package llm

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/artifacts"
	polly "github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/subagent"
	"github.com/alexschlessinger/pollytool/tools"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
	mocktest "pkdindustries/soulshack/internal/testutil"
)

type testChannelWriteTool struct {
	*tools.Func
}

func (testChannelWriteTool) WritesChannel() bool { return true }

type panicClient struct {
	panicVal any
}

func (p panicClient) ChatCompletionStream(context.Context, *polly.CompletionRequest, polly.EventStreamProcessor) <-chan *messages.StreamEvent {
	panic(p.panicVal)
}

func TestCompleteWithoutDelegatingDeniesSpawnAndChannelWriteTools(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	sys.ToolRegistry = parentRegistry(t)

	var seenTools []tools.Tool
	sys.LLM = &PollyLLM{client: completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
		seenTools = append([]tools.Tool(nil), req.Tools...)
		return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "ok", StopReason: messages.StopReasonEndTurn}
	})}
	ctx := mocktest.NewMockContext().WithSystem(sys)

	// Non-delegating turn must deny spawn_agent AND every ChannelWriteTool.
	core.WithConversation(ctx, "non-delegating", func(turn *core.Turn) {
		if !Drain(CompleteWithoutDelegating(turn, "passive input"), func(string) {}) {
			t.Fatal("CompleteWithoutDelegating did not produce a reply")
		}
	}, nil)

	got := make(map[string]bool, len(seenTools))
	for _, tool := range seenTools {
		got[tool.GetName()] = true
	}
	for _, denied := range []string{
		subagent.ToolName,
		"irc__op", "irc__kick", "irc__ban", "irc__mode_set",
		"irc__topic", "irc__invite", "irc__action",
	} {
		if got[denied] {
			t.Errorf("CompleteWithoutDelegating offered %s, want denied", denied)
		}
	}
	for _, allowed := range []string{"irc__names", "irc__whois", "irc__mode_query", "search"} {
		if !got[allowed] {
			t.Errorf("CompleteWithoutDelegating dropped read-only tool %s", allowed)
		}
	}

	// Interactive addressed Complete must keep both spawn_agent and channel-write tools.
	seenTools = nil
	core.WithConversation(ctx, "interactive", func(turn *core.Turn) {
		if !Drain(Complete(turn, "interactive request"), func(string) {}) {
			t.Fatal("Complete did not produce a reply")
		}
	}, nil)

	got = make(map[string]bool, len(seenTools))
	for _, tool := range seenTools {
		got[tool.GetName()] = true
	}
	for _, want := range []string{subagent.ToolName, "irc__op", "irc__kick", "search"} {
		if !got[want] {
			t.Errorf("interactive Complete omitted %s", want)
		}
	}
}

func TestOfferedRegistryIsolatedAgainstConcurrentAddTool(t *testing.T) {
	cases := []struct {
		name       string
		initial    []tools.Tool
		denied     []string
		restricted bool
	}{
		{
			name:       "silent empty registry",
			initial:    nil,
			denied:     nil,
			restricted: true,
		},
		{
			name:       "silent with non-write tool only (withheld==0)",
			initial:    []tools.Tool{&tools.Func{Name: "search", Desc: "search"}},
			denied:     nil,
			restricted: true,
		},
		{
			name:       "explicit denied not yet loaded (withheld==0)",
			initial:    []tools.Tool{&tools.Func{Name: "search", Desc: "search"}},
			denied:     []string{subagent.ToolName},
			restricted: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			registry := tools.NewToolRegistry(tc.initial, tools.WithUnsafeNoSandbox())
			defer registry.Close()

			derived, release := offeredRegistry(registry, registry.All(), tc.denied, tc.restricted)
			defer release()

			if derived == registry {
				t.Fatal("restricted turn returned live mutable registry pointer")
			}

			// Simulate concurrent /tools add of channel-write and spawn tools mid-turn.
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				registry.Register(testChannelWriteTool{Func: &tools.Func{Name: "irc__kick", Desc: "kick"}})
				registry.Register(&subagent.Tool{})
			}()
			go func() {
				defer wg.Done()
				for range 50 {
					if _, ok := derived.Get("irc__kick"); ok {
						t.Error("mid-turn added irc__kick leaked into restricted derived registry")
					}
					if _, ok := derived.Get(subagent.ToolName); ok {
						t.Error("mid-turn added spawn_agent leaked into restricted derived registry")
					}
				}
			}()
			wg.Wait()

			if _, ok := derived.Get("irc__kick"); ok {
				t.Fatal("irc__kick visible in restricted derived registry after /tools add")
			}
			if _, ok := derived.Get(subagent.ToolName); ok {
				t.Fatal("spawn_agent visible in restricted derived registry after /tools add")
			}
			if len(tc.initial) > 0 {
				if _, ok := derived.Get("search"); !ok {
					t.Fatal("originally offered tool search disappeared from derived registry")
				}
			}
		})
	}
}

func TestSilentTurnIsolatedFromMidTurnChannelWriteAddEndToEnd(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	sys.ToolRegistry = tools.NewToolRegistry([]tools.Tool{
		&tools.Func{Name: "search", Desc: "search", Run: func(context.Context, tools.Args) (string, error) { return "found", nil }},
	}, tools.WithUnsafeNoSandbox())

	var secondCallTools []tools.Tool
	calls := 0
	sys.LLM = &PollyLLM{client: completionFunc(func(_ context.Context, req *polly.CompletionRequest) messages.ChatMessage {
		calls++
		if calls == 1 {
			// Mid-turn /tools add while silent turn is executing!
			sys.ToolRegistry.Register(testChannelWriteTool{Func: &tools.Func{
				Name: "irc__kick",
				Desc: "kick user",
				Run:  func(context.Context, tools.Args) (string, error) { return "kicked", nil },
			}})
			return messages.ChatMessage{
				Role:       messages.MessageRoleAssistant,
				StopReason: messages.StopReasonToolUse,
				ToolCalls:  []messages.ChatMessageToolCall{{ID: "c1", Name: "search", Arguments: `{}`}},
			}
		}
		secondCallTools = append([]tools.Tool(nil), req.Tools...)
		return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "done", StopReason: messages.StopReasonEndTurn}
	})}

	ctx := mocktest.NewMockContext().WithSystem(sys)
	core.WithConversation(ctx, "silent-turn", func(turn *core.Turn) {
		turn.Silent = true
		Drain(Complete(turn, "url content"), func(string) {})
	}, nil)

	if calls != 2 {
		t.Fatalf("expected 2 model calls, got %d", calls)
	}
	for _, tool := range secondCallTools {
		if tool.GetName() == "irc__kick" {
			t.Fatal("mid-turn added irc__kick became available on iteration 2 of a silent turn")
		}
	}
}

func TestChatCompletionStreamRecoversFromPanic(t *testing.T) {
	t.Run("provider panic", func(t *testing.T) {
		sys := mocktest.NewMockSystem(t)
		sys.LLM = &PollyLLM{client: panicClient{panicVal: "boom-from-provider"}}
		ctx := mocktest.NewMockContext().WithSystem(sys)

		var chunks []string
		var doneErr error
		core.WithConversation(ctx, "panic", func(turn *core.Turn) {
			stream := Complete(turn, "hello")
			for chunk := range stream.Chunks {
				chunks = append(chunks, chunk)
			}
			doneErr = <-stream.Done
		}, nil)

		if doneErr == nil || !strings.Contains(doneErr.Error(), "boom-from-provider") {
			t.Fatalf("expected panic error on Done, got %v", doneErr)
		}
		joined := strings.Join(chunks, " ")
		if !strings.HasPrefix(joined, "Error:") {
			t.Fatalf("expected Error chunk on panic, got %q", joined)
		}
		if strings.Contains(joined, "boom-from-provider") {
			t.Fatalf("raw panic string leaked to IRC chunk: %q", joined)
		}
	})

	t.Run("tool panic", func(t *testing.T) {
		sys := mocktest.NewMockSystem(t)
		sys.ToolRegistry.Register(&tools.Func{
			Name: "exploding",
			Desc: "panics when executed",
			Run: func(context.Context, tools.Args) (string, error) {
				panic("secret-tool-panic-12345")
			},
		})
		calls := 0
		sys.LLM = &PollyLLM{client: completionFunc(func(_ context.Context, _ *polly.CompletionRequest) messages.ChatMessage {
			calls++
			if calls == 1 {
				return messages.ChatMessage{
					Role:       messages.MessageRoleAssistant,
					StopReason: messages.StopReasonToolUse,
					ToolCalls:  []messages.ChatMessageToolCall{{ID: "t1", Name: "exploding", Arguments: `{}`}},
				}
			}
			return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "recovered", StopReason: messages.StopReasonEndTurn}
		})}
		ctx := mocktest.NewMockContext().WithSystem(sys)

		var chunks []string
		var doneErr error
		core.WithConversation(ctx, "tool-panic", func(turn *core.Turn) {
			stream := Complete(turn, "run exploding")
			for chunk := range stream.Chunks {
				chunks = append(chunks, chunk)
			}
			doneErr = <-stream.Done
		}, nil)

		// Either pollytool converts tool panics or our recover catches them; process must stay alive
		// and never leak raw panic internals to IRC.
		joined := strings.Join(chunks, " ")
		if strings.Contains(joined, "secret-tool-panic-12345") {
			t.Fatalf("raw tool panic leaked to IRC: %q", joined)
		}
		if doneErr == nil && !strings.Contains(joined, "recovered") {
			t.Fatalf("unexpected outcome: chunks=%q err=%v", chunks, doneErr)
		}
	})
}

func TestRunSubagentLogsStructuredCallbacksAndRecoversPanic(t *testing.T) {
	var buf bytes.Buffer
	var logMu sync.Mutex
	handler := slog.NewTextHandler(&lockedWriter{mu: &logMu, buf: &buf}, &slog.HandlerOptions{Level: slog.LevelDebug})
	orig := core.GetLogger()
	core.SetLogger(slog.New(handler))
	t.Cleanup(func() { core.SetLogger(orig) })

	sys := mocktest.NewMockSystem(t)
	reg := tools.NewToolRegistry([]tools.Tool{
		&tools.Func{
			Name: "lookup",
			Desc: "lookup info",
			Run: func(context.Context, tools.Args) (string, error) {
				return strings.Repeat("é", 50), nil
			},
		},
		&tools.Func{
			Name: "flaky",
			Desc: "always fails",
			Run: func(context.Context, tools.Args) (string, error) {
				return "", errors.New("backend boom")
			},
		},
	}, tools.WithUnsafeNoSandbox())
	defer reg.Close()

	calls := 0
	model := &PollyLLM{client: completionFunc(func(_ context.Context, _ *polly.CompletionRequest) messages.ChatMessage {
		calls++
		if calls == 1 {
			return messages.ChatMessage{
				Role:       messages.MessageRoleAssistant,
				StopReason: messages.StopReasonToolUse,
				ToolCalls: []messages.ChatMessageToolCall{
					{ID: "c1", Name: "lookup", Arguments: `{}`},
					{ID: "c2", Name: "flaky", Arguments: `{}`},
				},
			}
		}
		return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "summary", StopReason: messages.StopReasonEndTurn}
	})}

	res, err := model.RunSubagent(context.Background(), core.SubagentSpec{
		Task:     "investigate",
		Label:    "research",
		Registry: reg,
		Config:   sys.GetConfig(),
	})
	if err != nil {
		t.Fatalf("RunSubagent failed: %v", err)
	}
	if res.Text != "summary" {
		t.Fatalf("got %q, want summary", res.Text)
	}

	logMu.Lock()
	logs := buf.String()
	logMu.Unlock()
	for _, want := range []string{
		"subagent_tool_started",
		"subagent_tool_completed",
		"subagent_tool_failed",
		"subagent_request_complete",
		"agent=research",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("subagent logs missing %q:\n%s", want, logs)
		}
	}
	if !utf8.ValidString(logs) {
		t.Fatal("subagent logs contain invalid UTF-8 from truncated preview")
	}

	// Panic recovery in RunSubagent.
	panicking := &PollyLLM{client: panicClient{panicVal: "subagent-crash"}}
	_, err = panicking.RunSubagent(context.Background(), core.SubagentSpec{
		Task:     "crash",
		Label:    "crasher",
		Registry: reg,
		Config:   sys.GetConfig(),
	})
	if err == nil || !strings.Contains(err.Error(), "subagent-crash") {
		t.Fatalf("expected recovered panic error, got %v", err)
	}
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func TestCallbackHandlerOnReasoningBaseline(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Bot.ShowThinkingAction = true
		c.Bot.ShowToolActions = false
	})
	ctx := mocktest.NewMockContext().WithSystem(sys).WithConversation(sys.Conversation(t, "#test"))
	turn := ctx.Turn()

	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	handler := newCallbackHandler(turn, turn.NewChunkWriter(make(chan string, 10)), turn.GetConfig())
	handler.now = func() time.Time { return now }
	handler.startTime = now

	// Advance 45s before reasoning starts (simulating a long tool call).
	now = now.Add(45 * time.Second)
	handler.onReasoning("first reasoning token")
	if actions := ctx.AllActions(); len(actions) != 0 {
		t.Fatalf("first reasoning token fired immediately using turn startTime: %q", actions)
	}

	// 25s into reasoning: still below 30s threshold.
	now = now.Add(25 * time.Second)
	handler.onReasoning("still thinking")
	if actions := ctx.AllActions(); len(actions) != 0 {
		t.Fatalf("reasoning fired before 30s of reasoning elapsed: %q", actions)
	}

	// 31s into reasoning: should report 31s (NOT 76s from startTime).
	now = now.Add(6 * time.Second)
	handler.onReasoning("deep thought")
	actions := ctx.AllActions()
	if len(actions) != 1 || actions[0] != "is thinking... (31s)" {
		t.Fatalf("expected 'is thinking... (31s)', got %q", actions)
	}

	// Tool call resets the reasoning baseline for the next iteration.
	handler.onToolStart([]messages.ChatMessageToolCall{{Name: "lookup"}})
	now = now.Add(40 * time.Second)
	handler.onReasoning("post-tool thought")
	if actions := ctx.AllActions(); len(actions) != 1 {
		t.Fatalf("post-tool reasoning fired immediately instead of resetting baseline: %q", actions)
	}
}

func TestCallbackHandlerOnErrorSanitizesAndSuppressesCancel(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	ctx := mocktest.NewMockContext().WithSystem(sys).WithConversation(sys.Conversation(t, "#test"))
	turn := ctx.Turn()

	collect := func(err error) []string {
		ch := make(chan string, 10)
		h := newCallbackHandler(turn, turn.NewChunkWriter(ch), turn.GetConfig())
		h.onError(err)
		close(ch)
		var out []string
		for s := range ch {
			out = append(out, s)
		}
		return out
	}

	// Canceled context must stay silent.
	if got := collect(context.Canceled); len(got) != 0 {
		t.Fatalf("expected silence on context.Canceled, got %q", got)
	}

	// Internal URL/network errors must not leak internal endpoints.
	urlErr := &url.Error{Op: "Post", URL: "http://127.0.0.1:11434/api/chat", Err: errors.New("dial tcp 127.0.0.1:11434: connect: connection refused")}
	got := collect(urlErr)
	if len(got) != 1 || got[0] != "Error: could not reach LLM provider" {
		t.Fatalf("unexpected sanitized URL error: %q", got)
	}
	if strings.Contains(got[0], "127.0.0.1") || strings.Contains(got[0], "11434") {
		t.Fatalf("internal endpoint leaked: %q", got[0])
	}

	// Provider raw errors must be sanitized.
	got = collect(errors.New("openai api error 500: internal upstream http://internal.svc/v1 sk-secret"))
	if len(got) != 1 || got[0] != "Error: LLM request failed" {
		t.Fatalf("unexpected sanitized generic error: %q", got)
	}

	// Context limits remain explicit Stopped: messages.
	got = collect(&polly.ContextLimitError{EstimatedTokens: 5000, Limit: 4000})
	if len(got) != 1 || !strings.HasPrefix(got[0], "Stopped: this needs about 5000") {
		t.Fatalf("unexpected context limit error: %q", got)
	}
}

func TestTruncatePreviewUTF8Safe(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		maxBytes int
	}{
		{"ascii exact", "hello", 5},
		{"ascii cut", "hello world", 5},
		{"2-byte runes mid-rune", strings.Repeat("é", 40), 61},
		{"3-byte CJK mid-rune", strings.Repeat("日本語", 30), 100},
		{"4-byte emoji mid-rune", strings.Repeat("🚀", 30), 61},
		{"zero maxBytes", "🚀hello", 0},
		{"tiny maxBytes smaller than rune", "🚀hello", 2},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := truncatePreview(tc.input, tc.maxBytes)
			if !utf8.ValidString(got) {
				t.Fatalf("truncatePreview produced invalid UTF-8: %q", got)
			}
			if len(tc.input) <= tc.maxBytes {
				if got != tc.input {
					t.Fatalf("short string changed: got %q, want %q", got, tc.input)
				}
				return
			}
			if !strings.HasSuffix(got, "...") {
				t.Fatalf("truncated preview missing ellipsis: %q", got)
			}
			body := strings.TrimSuffix(got, "...")
			if len(body) > tc.maxBytes {
				t.Fatalf("preview body %d bytes exceeds max %d", len(body), tc.maxBytes)
			}
		})
	}
}

func TestNoopArtifactStoreDoesNotPanic(t *testing.T) {
	var store noopArtifactStore
	if _, err := store.Put(context.Background(), artifacts.Blob{}); err == nil {
		t.Fatal("expected Put error from noopArtifactStore")
	}
	if _, err := store.Open(context.Background(), "sha256:0"); err == nil {
		t.Fatal("expected Open error from noopArtifactStore")
	}
	if err := store.RemoveAll(context.Background()); err != nil {
		t.Fatalf("unexpected RemoveAll error: %v", err)
	}
}
