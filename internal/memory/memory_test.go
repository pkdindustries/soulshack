package memory_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/messages"

	"pkdindustries/soulshack/internal/memory"
)

func user(content string) messages.ChatMessage {
	return messages.ChatMessage{Role: messages.MessageRoleUser, Content: content}
}

func assistant(content string) messages.ChatMessage {
	return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: content}
}

func newMemory(t *testing.T, cfg memory.Config) *memory.Memory {
	t.Helper()
	mem, err := memory.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mem.Close)
	return mem
}

func with(t *testing.T, mem *memory.Memory, key string, fn func(*memory.Conversation)) {
	t.Helper()
	if err := mem.With(context.Background(), key, fn); err != nil {
		t.Fatalf("turn on %s did not run: %v", key, err)
	}
}

func appendOrFail(t *testing.T, c *memory.Conversation, msgs ...messages.ChatMessage) {
	t.Helper()
	if err := c.Append(msgs); err != nil {
		t.Fatal(err)
	}
}

func TestConversationsAreIndependent(t *testing.T) {
	mem := newMemory(t, memory.Config{})

	with(t, mem, "#a", func(c *memory.Conversation) { appendOrFail(t, c, user("in a")) })

	with(t, mem, "#b", func(c *memory.Conversation) {
		if got := c.Messages(); len(got) != 0 {
			t.Fatalf("conversation #b saw %d messages from another key", len(got))
		}
		appendOrFail(t, c, user("in b"))
	})

	with(t, mem, "#a", func(c *memory.Conversation) {
		got := c.Messages()
		if len(got) != 1 || got[0].Content != "in a" {
			t.Fatalf("#a history = %+v", got)
		}
	})
}

func TestKeysWithReservedCharactersStayDistinct(t *testing.T) {
	mem := newMemory(t, memory.Config{})
	keys := []string{"alice|", "alice%7C", `bob\`, "alice_", ".dot."}

	for _, key := range keys {
		with(t, mem, key, func(c *memory.Conversation) { appendOrFail(t, c, user(key)) })
	}
	for _, key := range keys {
		with(t, mem, key, func(c *memory.Conversation) {
			got := c.Messages()
			if len(got) != 1 || got[0].Content != key {
				t.Fatalf("%q history = %+v", key, got)
			}
		})
	}
}

func TestTurnsOnOneConversationSerialize(t *testing.T) {
	mem := newMemory(t, memory.Config{})

	running := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_ = mem.With(context.Background(), "#chan", func(*memory.Conversation) {
			close(running)
			<-release
		})
	}()
	<-running

	waitCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	ran := false
	if err := mem.With(waitCtx, "#chan", func(*memory.Conversation) { ran = true }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second turn while the first was still holding the conversation: %v", err)
	}
	if ran {
		t.Fatal("second turn ran after giving up")
	}

	with(t, mem, "#other", func(*memory.Conversation) {})

	close(release)
	<-finished
}

func TestBudgetDoesNotTrimTheTranscript(t *testing.T) {
	mem := newMemory(t, memory.Config{Budget: 12})

	with(t, mem, "#chan", func(c *memory.Conversation) {
		for range 40 {
			appendOrFail(t, c, user(strings.Repeat("x", 40)), assistant("ok"))
		}
	})
	with(t, mem, "#chan", func(c *memory.Conversation) {
		if got := c.Len(); got != 80 {
			t.Fatalf("transcript kept %d of 80 messages", got)
		}
	})
}

func TestConversationsSurviveARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")

	first, err := memory.New(memory.Config{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	with(t, first, "#chan", func(c *memory.Conversation) {
		appendOrFail(t, c, user("before the restart"), assistant("noted"))
	})
	first.Close()

	second := newMemory(t, memory.Config{Path: path})
	with(t, second, "#chan", func(c *memory.Conversation) {
		got := c.Messages()
		if len(got) != 2 || got[0].Content != "before the restart" || got[1].Content != "noted" {
			t.Fatalf("stored transcript after restart = %+v", got)
		}
	})
}

// The current TTL must apply before SQLite expires by the stored one.
func TestExtendedTTLAppliesBeforeOpeningConversation(t *testing.T) {
	for _, restart := range []bool{false, true} {
		for _, ttl := range []time.Duration{0, time.Hour} {
			t.Run(fmt.Sprintf("restart=%t/ttl=%s", restart, ttl), func(t *testing.T) {
				cfg := memory.Config{TTL: 100 * time.Millisecond}
				if restart {
					cfg.Path = filepath.Join(t.TempDir(), "sessions.db")
				}
				mem := newMemory(t, cfg)
				var ref artifacts.Ref
				with(t, mem, "#chan", func(c *memory.Conversation) {
					appendOrFail(t, c, user("keep me"))
					var err error
					ref, err = c.Artifacts().Put(context.Background(), artifacts.Blob{Kind: artifacts.KindText, Data: []byte("keep this too")})
					if err != nil {
						t.Fatal(err)
					}
				})
				if restart {
					mem.Close()
					cfg.TTL = ttl
					mem = newMemory(t, cfg)
				} else {
					mem.SetTTL(ttl)
				}
				time.Sleep(150 * time.Millisecond)
				with(t, mem, "#chan", func(c *memory.Conversation) {
					if got := c.Messages(); len(got) != 1 || got[0].Content != "keep me" {
						t.Fatalf("history after TTL change = %+v", got)
					}
					reader, err := c.Artifacts().Open(context.Background(), ref.ID)
					if err != nil {
						t.Fatalf("artifact lost after TTL change: %v", err)
					}
					reader.Close()
				})
			})
		}
	}
}

func TestIdleConversationIsForgotten(t *testing.T) {
	now := time.Now()
	mem := newMemory(t, memory.Config{
		TTL: time.Minute,
		Now: func() time.Time { return now },
	})

	with(t, mem, "#chan", func(c *memory.Conversation) {
		appendOrFail(t, c, user("old exchange"))
		c.SetUsage(memory.ContextUsage{EstimatedTokens: 10, Budget: 100})
	})

	with(t, mem, "#chan", func(c *memory.Conversation) {
		if c.Len() != 1 {
			t.Fatal("transcript expired before the TTL passed")
		}
	})

	now = now.Add(2 * time.Minute)
	with(t, mem, "#chan", func(c *memory.Conversation) {
		if got := c.Messages(); len(got) != 0 {
			t.Fatalf("idle transcript survived: %+v", got)
		}
		if _, ok := c.Usage(); ok {
			t.Fatal("idle conversation kept its usage record")
		}
	})
}

func TestShortenedTTLAppliesToStoredConversations(t *testing.T) {
	mem := newMemory(t, memory.Config{TTL: time.Hour})

	with(t, mem, "#chan", func(c *memory.Conversation) { appendOrFail(t, c, user("expired")) })
	mem.SetTTL(time.Nanosecond)
	time.Sleep(time.Millisecond)
	with(t, mem, "#chan", func(c *memory.Conversation) {
		if c.Len() != 0 {
			t.Fatal("conversation outlived the shortened TTL")
		}
	})
}

func TestTTLZeroNeverExpires(t *testing.T) {
	now := time.Now()
	mem := newMemory(t, memory.Config{TTL: 0, Now: func() time.Time { return now }})

	with(t, mem, "#chan", func(c *memory.Conversation) { appendOrFail(t, c, user("keep me")) })
	now = now.Add(1000 * time.Hour)
	with(t, mem, "#chan", func(c *memory.Conversation) {
		if c.Len() != 1 {
			t.Fatal("conversation expired with TTL disabled")
		}
	})
}

func TestScratchTurnDoesNotTouchTheConversation(t *testing.T) {
	mem := newMemory(t, memory.Config{})

	with(t, mem, "#chan", func(c *memory.Conversation) { appendOrFail(t, c, user("channel history")) })

	var ref artifacts.Ref
	if err := mem.WithScratch(context.Background(), func(c *memory.Conversation) {
		if got := c.Messages(); len(got) != 0 {
			t.Fatalf("scratch turn saw channel history: %+v", got)
		}
		var err error
		if ref, err = c.Artifacts().Put(context.Background(), artifacts.Blob{Kind: artifacts.KindText, Data: []byte("fetched page")}); err != nil {
			t.Fatal(err)
		}
		appendOrFail(t, c, user("silent observation"))
	}); err != nil {
		t.Fatal(err)
	}

	with(t, mem, "#chan", func(c *memory.Conversation) {
		got := c.Messages()
		if len(got) != 1 || got[0].Content != "channel history" {
			t.Fatalf("scratch turn polluted the conversation: %+v", got)
		}
		if r, err := c.Artifacts().Open(context.Background(), ref.ID); err == nil {
			r.Close()
			t.Fatal("scratch turn's artifact reached the conversation")
		}
	})
	if keys := mem.Keys(); len(keys) != 1 || keys[0] != "#chan" {
		t.Fatalf("scratch turn registered a conversation: %v", keys)
	}
}

func TestClearForgetsTranscriptArtifactsAndUsage(t *testing.T) {
	mem := newMemory(t, memory.Config{})

	var ref artifacts.Ref
	with(t, mem, "#chan", func(c *memory.Conversation) {
		if _, ok := c.Usage(); ok {
			t.Fatal("a new conversation reported usage")
		}
		var err error
		ref, err = c.Artifacts().Put(context.Background(), artifacts.Blob{Kind: artifacts.KindText, Data: []byte("big tool output")})
		if err != nil {
			t.Fatal(err)
		}
		appendOrFail(t, c, user("question"))
		c.SetUsage(memory.ContextUsage{EstimatedTokens: 800, Budget: 1000, Compacted: true})
	})

	with(t, mem, "#chan", func(c *memory.Conversation) {
		got, ok := c.Usage()
		if !ok || got != (memory.ContextUsage{EstimatedTokens: 800, Budget: 1000, Compacted: true}) {
			t.Fatalf("usage = %+v, found=%v", got, ok)
		}
		if r, err := c.Artifacts().Open(context.Background(), ref.ID); err != nil {
			t.Fatalf("artifact did not outlive its turn: %v", err)
		} else {
			r.Close()
		}
		if err := c.Clear(); err != nil {
			t.Fatal(err)
		}
		if _, ok := c.Usage(); ok {
			t.Fatal("clear kept the usage record")
		}
		if c.Len() != 0 {
			t.Fatal("clear kept the transcript")
		}
	})

	with(t, mem, "#chan", func(c *memory.Conversation) {
		if c.Len() != 0 {
			t.Fatal("clear did not reach the stored transcript")
		}
		if r, err := c.Artifacts().Open(context.Background(), ref.ID); err == nil {
			r.Close()
			t.Fatal("clear kept the artifacts")
		}
	})
}

func TestCancelledContextDoesNotCreateATurn(t *testing.T) {
	mem := newMemory(t, memory.Config{})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := mem.With(ctx, "#chan", func(*memory.Conversation) { t.Fatal("cancelled turn ran") }); err == nil {
		t.Fatal("cancelled turn reported success")
	}
	if keys := mem.Keys(); len(keys) != 0 {
		t.Fatalf("cancelled turn registered keys: %v", keys)
	}
}

func TestRetentionTrimsByMaxMessagesPreservingTurnBoundaries(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "retention.db")
	mem, err := memory.New(memory.Config{
		Path:        dbPath,
		MaxMessages: 6,
	})
	if err != nil {
		t.Fatal(err)
	}

	with(t, mem, "#chan", func(c *memory.Conversation) {
		for i := range 6 {
			appendOrFail(t, c,
				user(fmt.Sprintf("user-%d", i)),
				assistant(fmt.Sprintf("assistant-%d", i)),
			)
		}
		// Append a tool-using turn (4 messages) so total exceeds MaxMessages.
		appendOrFail(t, c,
			user("tool-question"),
			messages.ChatMessage{
				Role:      messages.MessageRoleAssistant,
				ToolCalls: []messages.ChatMessageToolCall{{ID: "call-1", Name: "lookup", Arguments: `{}`}},
			},
			messages.ChatMessage{
				Role:       messages.MessageRoleTool,
				ToolCallID: "call-1",
				ToolName:   "lookup",
				Content:    "tool-output",
			},
			assistant("tool-answer"),
		)

		got := c.Messages()
		if len(got) > 6 {
			t.Fatalf("retained %d messages, want <= 6", len(got))
		}
		if got[0].Role != messages.MessageRoleUser {
			t.Fatalf("trimmed history starts with role %q, want user boundary", got[0].Role)
		}
		if got[len(got)-1].Content != "tool-answer" {
			t.Fatalf("newest message lost: got %q", got[len(got)-1].Content)
		}
		// Verify the tool-call turn remained intact.
		foundTool := false
		for _, m := range got {
			if m.Role == messages.MessageRoleTool && m.ToolCallID == "call-1" {
				foundTool = true
			}
		}
		if !foundTool {
			t.Fatalf("recent tool result lost during trim: %+v", got)
		}
	})
	mem.Close()

	// Verify trimmed history persisted cleanly across SQLite reopen.
	reopened := newMemory(t, memory.Config{Path: dbPath, MaxMessages: 6})
	with(t, reopened, "#chan", func(c *memory.Conversation) {
		got := c.Messages()
		if len(got) > 6 || len(got) == 0 {
			t.Fatalf("reopened retained %d messages, want 1..6", len(got))
		}
		if got[0].Role != messages.MessageRoleUser {
			t.Fatalf("reopened history starts with role %q, want user", got[0].Role)
		}
		if got[len(got)-1].Content != "tool-answer" {
			t.Fatalf("reopened newest message = %q, want tool-answer", got[len(got)-1].Content)
		}
	})
}

func TestRetentionTrimsByMaxBytesAndGarbageCollectsDroppedArtifacts(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "artifacts.db")
	mem, err := memory.New(memory.Config{
		Path:        dbPath,
		MaxMessages: 100,
		MaxBytes:    220,
	})
	if err != nil {
		t.Fatal(err)
	}

	var oldRef, newRef artifacts.Ref
	with(t, mem, "#chan", func(c *memory.Conversation) {
		var err error
		oldRef, err = c.Artifacts().Put(context.Background(), artifacts.Blob{
			Kind: artifacts.KindText, MIMEType: "text/plain", Name: "old", Data: []byte("old artifact payload"),
		})
		if err != nil {
			t.Fatal(err)
		}
		oldMsg := user("old-turn " + strings.Repeat("a", 120))
		oldMsg.Parts = []messages.ContentPart{{Type: "artifact", Artifact: &oldRef}}
		appendOrFail(t, c, oldMsg, assistant("old-reply"))

		newRef, err = c.Artifacts().Put(context.Background(), artifacts.Blob{
			Kind: artifacts.KindText, MIMEType: "text/plain", Name: "new", Data: []byte("new artifact payload"),
		})
		if err != nil {
			t.Fatal(err)
		}
		newMsg := user("new-turn " + strings.Repeat("b", 120))
		newMsg.Parts = []messages.ContentPart{{Type: "artifact", Artifact: &newRef}}
		appendOrFail(t, c, newMsg, assistant("new-reply"))

		got := c.Messages()
		if len(got) != 2 || !strings.HasPrefix(got[0].Content, "new-turn") {
			t.Fatalf("expected only new-turn retained, got %+v", got)
		}

		// Dropped message's artifact must be garbage-collected.
		if rc, err := c.Artifacts().Open(context.Background(), oldRef.ID); err == nil {
			rc.Close()
			t.Fatal("dropped message's artifact was not garbage-collected")
		}
		// Kept message's artifact must survive with the exact same ID.
		rc, err := c.Artifacts().Open(context.Background(), newRef.ID)
		if err != nil {
			t.Fatalf("kept message's artifact lost after trim: %v", err)
		}
		data, _ := io.ReadAll(rc)
		rc.Close()
		if string(data) != "new artifact payload" {
			t.Fatalf("kept artifact content = %q, want %q", string(data), "new artifact payload")
		}
	})
	mem.Close()

	reopened := newMemory(t, memory.Config{Path: dbPath, MaxMessages: 100, MaxBytes: 220})
	with(t, reopened, "#chan", func(c *memory.Conversation) {
		rc, err := c.Artifacts().Open(context.Background(), newRef.ID)
		if err != nil {
			t.Fatalf("kept artifact missing after reopen: %v", err)
		}
		rc.Close()
		if rc, err := c.Artifacts().Open(context.Background(), oldRef.ID); err == nil {
			rc.Close()
			t.Fatal("dropped artifact survived reopen")
		}
	})
}

func TestAppendAndClearOnClosedConversationReturnError(t *testing.T) {
	mem := newMemory(t, memory.Config{})
	var leaked *memory.Conversation
	with(t, mem, "#chan", func(c *memory.Conversation) {
		leaked = c
	})
	if err := leaked.Append([]messages.ChatMessage{user("after close")}); !errors.Is(err, memory.ErrConversationClosed) {
		t.Fatalf("Append on closed conversation = %v, want ErrConversationClosed", err)
	}
	if err := leaked.Clear(); !errors.Is(err, memory.ErrConversationClosed) {
		t.Fatalf("Clear on closed conversation = %v, want ErrConversationClosed", err)
	}
}

func TestInspectReadOnlyNonBlockingAndExpiryAware(t *testing.T) {
	now := time.Now()
	mem := newMemory(t, memory.Config{
		TTL: time.Minute,
		Now: func() time.Time { return now },
	})

	// Nonexistent conversation: Exists == false and no session/key allocated.
	snap, err := mem.Inspect(context.Background(), "#missing")
	if err != nil {
		t.Fatal(err)
	}
	if snap.Exists {
		t.Fatalf("Inspect(#missing) reported Exists=true: %+v", snap)
	}
	if keys := mem.Keys(); len(keys) != 0 {
		t.Fatalf("Inspect created keys: %v", keys)
	}
	if _, ok := mem.PeekContextUsage("#missing"); ok {
		t.Fatal("PeekContextUsage(#missing) reported usage")
	}

	// Seed conversation and record usage.
	with(t, mem, "#chan", func(c *memory.Conversation) {
		appendOrFail(t, c, user("hello"), assistant("hi"))
		c.SetUsage(memory.ContextUsage{EstimatedTokens: 120, Budget: 1000, Compacted: true})
	})

	snap, err = mem.Inspect(context.Background(), "#chan")
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Exists || len(snap.Messages) != 2 || !snap.HasUsage || snap.Usage.EstimatedTokens != 120 || !snap.Compacted {
		t.Fatalf("unexpected Inspect snapshot: %+v", snap)
	}
	if u, ok := mem.PeekContextUsage("#chan"); !ok || u.EstimatedTokens != 120 {
		t.Fatalf("PeekContextUsage = %+v, ok=%v", u, ok)
	}

	// While an active turn holds #chan, Inspect must not block.
	holding := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = mem.With(context.Background(), "#chan", func(c *memory.Conversation) {
			appendOrFail(t, c, user("in-flight"))
			close(holding)
			<-release
		})
	}()
	<-holding

	inspectCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	snap, err = mem.Inspect(inspectCtx, "#chan")
	if err != nil {
		t.Fatalf("Inspect while turn active failed: %v", err)
	}
	if !snap.Exists || len(snap.Messages) != 3 {
		t.Fatalf("Inspect during active turn = %+v, want Exists=true len=3", snap)
	}

	close(release)
	<-done

	// Once idle past TTL, Inspect reports Exists=false without mutating anything.
	now = now.Add(2 * time.Minute)
	snap, err = mem.Inspect(context.Background(), "#chan")
	if err != nil {
		t.Fatal(err)
	}
	if snap.Exists {
		t.Fatalf("expired Inspect reported Exists=true: %+v", snap)
	}
}
