package irc

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestChunkerPreservesUnicode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		text     string
		limit    int
		bytewise bool
	}{
		{"complete CJK line", strings.Repeat("界", 134) + "\n", 400, false},
		{"streamed emoji", strings.Repeat("🙂", 101), 350, false},
		{"partial UTF-8 writes", strings.Repeat("界🙂", 9), 5, true},
		{"small limit", "界🙂ab", 1, true},
		{"flush", "界🙂", 20, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch := make(chan string, len(tc.text)+1)
			chunker := NewChunker(ch, tc.limit)
			if tc.bytewise {
				for i := range len(tc.text) {
					chunker.Write(tc.text[i : i+1])
				}
			} else {
				chunker.Write(tc.text)
			}
			chunker.Flush()
			close(ch)
			var joined strings.Builder
			for chunk := range ch {
				if chunk == "" || !utf8.ValidString(chunk) {
					t.Fatalf("invalid chunk: %q", chunk)
				}
				// A rune wider than the limit stays whole.
				if len(chunk) > tc.limit && utf8.RuneCountInString(chunk) != 1 {
					t.Fatalf("chunk exceeds %d bytes: %q", tc.limit, chunk)
				}
				joined.WriteString(chunk)
			}
			if got, want := joined.String(), strings.TrimSuffix(tc.text, "\n"); got != want {
				t.Fatalf("text changed: got %q, want %q", got, want)
			}
		})
	}
}

func TestChunker_SingleLine(t *testing.T) {
	ch := make(chan string, 10)
	chunker := NewChunker(ch, 400)

	// Complete line (ends with \n) should be sent immediately
	chunker.Write("Hello world\n")

	select {
	case msg := <-ch:
		if msg != "Hello world" {
			t.Errorf("expected 'Hello world', got %q", msg)
		}
	default:
		t.Error("expected message to be sent immediately for complete line")
	}
}

func TestChunker_StripsTrailingCR(t *testing.T) {
	ch := make(chan string, 10)
	chunker := NewChunker(ch, 400)

	chunker.Write("first line\r\n\r\nsecond")
	chunker.Write("\r")
	chunker.Write("\nthird\r")
	chunker.Flush()
	close(ch)

	var got []string
	for msg := range ch {
		got = append(got, msg)
	}
	want := []string{"first line", "second", "third"}
	if len(got) != len(want) {
		t.Fatalf("got chunks %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("chunk[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestChunker_ContextCancellationUnblocksWritesAndFlush(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	// Unbuffered channel with no consumer would deadlock without context-aware sends.
	ch := make(chan string)
	chunker := NewChunkerWithContext(ctx, ch, 10)

	done := make(chan struct{})
	go func() {
		defer close(done)
		chunker.Write("line one\nline two\n" + strings.Repeat("word ", 50))
		chunker.Flush()
	}()

	// Cancel shortly after Write blocks on the unbuffered channel.
	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Chunker blocked after context cancellation")
	}
}

func TestChunker_BufferOverflow(t *testing.T) {
	ch := make(chan string, 10)
	maxSize := 20
	chunker := NewChunker(ch, maxSize)

	// Write text that exceeds maxChunkSize (no newlines)
	chunker.Write("This is a message that exceeds the max size")

	// Should trigger a chunk
	select {
	case msg := <-ch:
		if len(msg) > maxSize {
			t.Errorf("chunk size %d exceeds max %d", len(msg), maxSize)
		}
	default:
		t.Error("expected buffer overflow to trigger a chunk")
	}
}

func TestChunker_SplitAtSpace(t *testing.T) {
	ch := make(chan string, 10)
	maxSize := 15
	chunker := NewChunker(ch, maxSize)

	// "Hello there friend" = 18 chars, should split at space
	chunker.Write("Hello there friend")

	select {
	case msg := <-ch:
		// Should split at a word boundary
		if msg != "Hello there" {
			t.Errorf("expected 'Hello there', got %q", msg)
		}
	default:
		t.Error("expected chunk to be emitted")
	}
}

func TestChunker_NoSpaceHardBreak(t *testing.T) {
	ch := make(chan string, 10)
	maxSize := 10
	chunker := NewChunker(ch, maxSize)

	// Long word without spaces should hard break
	chunker.Write("abcdefghijklmnopqrstuvwxyz")

	select {
	case msg := <-ch:
		if len(msg) != maxSize {
			t.Errorf("expected hard break at %d chars, got %d: %q", maxSize, len(msg), msg)
		}
		if msg != "abcdefghij" {
			t.Errorf("expected 'abcdefghij', got %q", msg)
		}
	default:
		t.Error("expected hard break chunk")
	}
}

func TestChunker_Flush(t *testing.T) {
	ch := make(chan string, 10)
	chunker := NewChunker(ch, 400)

	// Write partial content (no newline, under maxSize)
	chunker.Write("Partial content")

	// Nothing should be emitted yet
	select {
	case msg := <-ch:
		t.Errorf("unexpected message before flush: %q", msg)
	default:
		// Expected - no message yet
	}

	// Flush should emit the buffer
	chunker.Flush()

	select {
	case msg := <-ch:
		if msg != "Partial content" {
			t.Errorf("expected 'Partial content', got %q", msg)
		}
	default:
		t.Error("expected flush to emit remaining content")
	}
}
