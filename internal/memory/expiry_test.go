package memory

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
)

func testMemory(t *testing.T, cfg Config) *Memory {
	t.Helper()
	m, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}

func storeHistory(t *testing.T, m *Memory, key string) {
	t.Helper()
	if err := m.With(context.Background(), key, func(c *Conversation) {
		if err := c.Append([]messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "keep me"}}); err != nil {
			t.Fatal(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
}

func requireExists(t *testing.T, m *Memory, key string, want bool) {
	t.Helper()
	exists, err := m.store.Exists(context.Background(), sessionName(key))
	if err != nil {
		t.Fatal(err)
	}
	if exists != want {
		t.Fatalf("session %q exists = %t, want %t", key, exists, want)
	}
}

func TestCleanupUsesCurrentTTL(t *testing.T) {
	for _, restart := range []bool{false, true} {
		for _, ttl := range []time.Duration{0, time.Hour} {
			t.Run(fmt.Sprintf("restart=%t/ttl=%s", restart, ttl), func(t *testing.T) {
				// Future clock fakes idleness without racing the background worker.
				cfg := Config{TTL: time.Minute, Now: func() time.Time { return time.Now().Add(10 * time.Minute) }}
				if restart {
					cfg.Path = filepath.Join(t.TempDir(), "sessions.db")
				}
				m := testMemory(t, cfg)
				storeHistory(t, m, "#chan")
				metadata, err := m.store.GetMetadata(context.Background(), "#chan")
				if err != nil {
					t.Fatal(err)
				}
				if metadata.TTL != 0 {
					t.Fatalf("named conversation has a stale storage policy: %s", metadata.TTL)
				}
				if restart {
					m.Close()
					cfg.TTL = ttl
					m = testMemory(t, cfg)
					if len(m.Keys()) != 0 {
						t.Fatal("restarted memory unexpectedly loaded conversation keys")
					}
				} else {
					m.SetTTL(ttl)
				}
				if err := m.expire(context.Background()); err != nil {
					t.Fatal(err)
				}
				requireExists(t, m, "#chan", true)
				// A setting change and a sweep are not activity.
				after, err := m.store.GetMetadata(context.Background(), "#chan")
				if err != nil || !after.LastUsed.Equal(metadata.LastUsed) {
					t.Fatalf("idle timestamp changed: metadata=%+v, err=%v", after, err)
				}
				m.SetTTL(time.Second)
				if err := m.expire(context.Background()); err != nil {
					t.Fatal(err)
				}
				requireExists(t, m, "#chan", false)
			})
		}
	}
}

func TestCleanupKeepsActiveConversations(t *testing.T) {
	m := testMemory(t, Config{TTL: time.Second, Now: func() time.Time { return time.Now().Add(time.Hour) }})
	if err := m.With(context.Background(), "#chan", func(c *Conversation) {
		if err := c.Append([]messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "active"}}); err != nil {
			t.Fatal(err)
		}
		m.SetTTL(time.Nanosecond) // Must not wait on the turn itself.
		if err := m.expire(context.Background()); err != nil {
			t.Fatal(err)
		}
		requireExists(t, m, "#chan", true)
		if c.Len() != 1 {
			t.Fatal("cleanup cleared an active conversation")
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.expire(context.Background()); err != nil {
		t.Fatal(err)
	}
	requireExists(t, m, "#chan", false)
}

func TestCleanupLoopAndScratchExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := testMemory(t, Config{TTL: time.Second})
		storeHistory(t, m, "#chan")
		orphanName := scratchPrefix + "orphan"
		orphan, err := m.store.Acquire(context.Background(), orphanName, sessions.AcquireOptions{Auto: true})
		if err != nil {
			t.Fatal(err)
		}
		if err := orphan.AddMessage(context.Background(), messages.ChatMessage{Role: messages.MessageRoleUser, Content: "abandoned"}); err != nil {
			t.Fatal(err)
		}
		if err := orphan.Close(); err != nil {
			t.Fatal(err)
		}
		// Named sessions' zero storage TTL must not disable cleanup.
		time.Sleep(cleanupInterval + time.Second)
		synctest.Wait()
		requireExists(t, m, "#chan", false)
		metadata, err := m.store.GetMetadata(context.Background(), orphanName)
		if err != nil || metadata.TTL != scratchTTL {
			t.Fatalf("scratch was governed by conversation TTL: metadata=%+v, err=%v", metadata, err)
		}
		m.SetTTL(0)
		storeHistory(t, m, "#forever")
		// TTL 0 must not disable scratch cleanup.
		if err := m.WithScratch(context.Background(), func(active *Conversation) {
			time.Sleep(scratchTTL + cleanupInterval)
			synctest.Wait()
			if _, err := m.store.GetMetadata(context.Background(), orphanName); err == nil {
				t.Fatal("abandoned scratch session outlived its TTL")
			}
			if err := active.Append([]messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "still active"}}); err != nil {
				t.Fatalf("active scratch expired: %v", err)
			}
		}); err != nil {
			t.Fatal(err)
		}
		requireExists(t, m, "#forever", true)
		names, err := m.store.List(context.Background())
		if err != nil || len(names) != 1 || names[0] != "#forever" {
			t.Fatalf("scratch was not discarded after turn: names=%v, err=%v", names, err)
		}
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(m.Close)
		}
		wg.Wait()
		select {
		case <-m.done:
		default:
			t.Fatal("Close returned before cleanup stopped")
		}
	})
}

func TestExpirePrunesIdleKeysFromMemory(t *testing.T) {
	m := testMemory(t, Config{
		TTL: time.Minute,
		Now: func() time.Time { return time.Now().Add(10 * time.Minute) },
	})
	storeHistory(t, m, "alice|")
	if keys := m.Keys(); len(keys) != 1 || keys[0] != "alice|" {
		t.Fatalf("keys before expire = %v", keys)
	}
	if err := m.expire(context.Background()); err != nil {
		t.Fatal(err)
	}
	if keys := m.Keys(); len(keys) != 0 {
		t.Fatalf("keys after expire = %v, want empty", keys)
	}
}

func TestReopenRestoresCompactionState(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	m := testMemory(t, Config{Path: dbPath})
	compaction := messages.Compaction{Summary: "earlier summary"}.Message()
	if err := m.With(context.Background(), "#chan", func(c *Conversation) {
		if err := c.Append([]messages.ChatMessage{
			{Role: messages.MessageRoleUser, Content: "hello"},
			compaction,
			{Role: messages.MessageRoleAssistant, Content: "hi"},
		}); err != nil {
			t.Fatal(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	m.Close()

	reopened := testMemory(t, Config{Path: dbPath})
	if err := reopened.With(context.Background(), "#chan", func(c *Conversation) {
		if !c.Compacted() {
			t.Fatal("reopened conversation lost compacted state")
		}
		usage, hasUsage := c.Usage()
		if hasUsage {
			t.Fatalf("reopened conversation fabricated usage: %+v", usage)
		}
		if !usage.Compacted {
			t.Fatal("reopened usage.Compacted should be true so compaction warning is not repeated")
		}
	}); err != nil {
		t.Fatal(err)
	}
}

func TestIdleConversationsPrunedFromActiveMapUnderZeroTTL(t *testing.T) {
	for _, disk := range []bool{false, true} {
		t.Run(fmt.Sprintf("disk=%t", disk), func(t *testing.T) {
			cfg := Config{TTL: 0, MaxCachedKeys: 10}
			if disk {
				cfg.Path = filepath.Join(t.TempDir(), "zero_ttl.db")
			}
			m := testMemory(t, cfg)

			for i := range 30 {
				storeHistory(t, m, fmt.Sprintf("user-%d", i))
			}

			m.mu.Lock()
			activeConvs := len(m.convs)
			recentCount := len(m.recent)
			recentListLen := m.recentList.Len()
			m.mu.Unlock()

			if activeConvs != 0 {
				t.Fatalf("idle maps not pruned: convs=%d, want 0", activeConvs)
			}
			if recentCount != 10 || recentListLen != 10 {
				t.Fatalf("recent LRU exceeded bound: map=%d list=%d, want 10", recentCount, recentListLen)
			}
			if got := len(m.Keys()); got != 10 {
				t.Fatalf("Keys() len = %d, want 10", got)
			}
		})
	}
}

func TestFailedEnterAndOpenDoNotLeakConvs(t *testing.T) {
	m := testMemory(t, Config{TTL: 0})

	// 1. Pre-canceled context never leaks into convs or recent.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := m.With(canceledCtx, "ghost-1", func(*Conversation) { t.Fatal("ran") }); err == nil {
		t.Fatal("expected error for canceled ctx")
	}

	// 2. Waiter that times out while another turn holds the key cleans up cleanly.
	holding := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = m.With(context.Background(), "#held", func(*Conversation) {
			close(holding)
			<-release
		})
	}()
	<-holding

	shortCtx, cancelShort := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelShort()
	if err := m.With(shortCtx, "#held", func(*Conversation) { t.Fatal("waiter ran") }); err == nil {
		t.Fatal("expected timeout error")
	}
	close(release)
	<-done

	m.mu.Lock()
	activeConvs := len(m.convs)
	_, ghostInRecent := m.recent[sessionName("ghost-1")]
	m.mu.Unlock()

	if activeConvs != 0 {
		t.Fatalf("failed enter leaked active map: convs=%d", activeConvs)
	}
	if ghostInRecent {
		t.Fatal("pre-canceled key leaked into recent cache")
	}

	// 3. Failed open (after store closed) does not leak convs or recent.
	m2, err := New(Config{TTL: 0})
	if err != nil {
		t.Fatal(err)
	}
	m2.Close()
	if err := m2.With(context.Background(), "ghost-open", func(*Conversation) { t.Fatal("ran on closed store") }); err == nil {
		t.Fatal("expected error opening on closed store")
	}
	m2.mu.Lock()
	c2, r2 := len(m2.convs), len(m2.recent)
	m2.mu.Unlock()
	if c2 != 0 || r2 != 0 {
		t.Fatalf("failed open leaked state: convs=%d recent=%d", c2, r2)
	}
}

func TestExpireDoesNotDeleteConversationUpdatedAfterListSummaries(t *testing.T) {
	m := testMemory(t, Config{TTL: 40 * time.Millisecond})
	storeHistory(t, m, "alice|")
	// Wait past TTL so ListSummaries sees "alice|" as expired.
	time.Sleep(60 * time.Millisecond)

	hookRan := false
	m.beforeExpireDelete = func(storedName string) {
		if storedName != sessionName("alice|") {
			return
		}
		hookRan = true
		// Complete an entire fresh turn between ListSummaries and Delete:
		// updates LastUsed to now, closes, and releases (refs == 0).
		if err := m.With(context.Background(), "alice|", func(c *Conversation) {
			if err := c.Append([]messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "fresh message"}}); err != nil {
				t.Errorf("append in hook failed: %v", err)
			}
		}); err != nil {
			t.Errorf("turn in hook failed: %v", err)
		}
	}

	if err := m.expire(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !hookRan {
		t.Fatal("beforeExpireDelete hook did not run for expired candidate")
	}

	// The freshly updated conversation must NOT have been wiped.
	requireExists(t, m, "alice|", true)
	if keys := m.Keys(); len(keys) != 1 || keys[0] != "alice|" {
		t.Fatalf("freshly updated key was pruned from Keys(): %v", keys)
	}
	snap, err := m.Inspect(context.Background(), "alice|")
	if err != nil || !snap.Exists || len(snap.Messages) != 1 || snap.Messages[0].Content != "fresh message" {
		t.Fatalf("fresh conversation data lost: snap=%+v err=%v", snap, err)
	}
}

func TestInspectDoesNotUpdateLastUsed(t *testing.T) {
	m := testMemory(t, Config{TTL: time.Hour})
	storeHistory(t, m, "#chan")

	before, err := m.store.GetMetadata(context.Background(), sessionName("#chan"))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)

	snap, err := m.Inspect(context.Background(), "#chan")
	if err != nil || !snap.Exists {
		t.Fatalf("Inspect failed: snap=%+v err=%v", snap, err)
	}
	after, err := m.store.GetMetadata(context.Background(), sessionName("#chan"))
	if err != nil {
		t.Fatal(err)
	}
	if !after.LastUsed.Equal(before.LastUsed) {
		t.Fatalf("Inspect mutated LastUsed: %v -> %v", before.LastUsed, after.LastUsed)
	}
}

func TestConcurrentWithScratchInspectExpireSetTTLAndCloseRace(t *testing.T) {
	m, err := New(Config{
		TTL:           50 * time.Millisecond,
		MaxMessages:   8,
		MaxBytes:      1024,
		MaxWaiters:    4,
		MaxCachedKeys: 8,
	})
	if err != nil {
		t.Fatal(err)
	}

	keys := []string{"#a", "#b", "#c", "nick|1", "nick|2", "nick%3", "#d", "#e", "#f", "#g"}
	var wg sync.WaitGroup

	// Writers across overlapping keys with occasional timeouts and trims.
	for worker := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 15 {
				key := keys[(id+i)%len(keys)]
				ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
				_ = m.With(ctx, key, func(c *Conversation) {
					_ = c.Append([]messages.ChatMessage{
						{Role: messages.MessageRoleUser, Content: fmt.Sprintf("w%d-m%d", id, i)},
						{Role: messages.MessageRoleAssistant, Content: "ok"},
					})
					c.SetUsage(ContextUsage{EstimatedTokens: i * 10, Budget: 1000})
				})
				cancel()
			}
		}(worker)
	}

	// Scratch turns.
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 10 {
				_ = m.WithScratch(context.Background(), func(c *Conversation) {
					_ = c.Append([]messages.ChatMessage{{Role: messages.MessageRoleUser, Content: fmt.Sprintf("scratch-%d", i)}})
				})
			}
		}()
	}

	// Read-only inspectors & peekers.
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 20 {
				key := keys[i%len(keys)]
				_, _ = m.Inspect(context.Background(), key)
				_, _ = m.PeekContextUsage(key)
				_ = m.Keys()
			}
		}()
	}

	// Concurrent expire sweeps & SetTTL toggles.
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 15 {
			_ = m.expire(context.Background())
			time.Sleep(time.Millisecond)
		}
	}()
	go func() {
		defer wg.Done()
		for i := range 15 {
			if i%2 == 0 {
				m.SetTTL(time.Millisecond)
			} else {
				m.SetTTL(time.Hour)
			}
			time.Sleep(time.Millisecond)
		}
	}()

	wg.Wait()

	m.mu.Lock()
	activeConvs := len(m.convs)
	recentCount := len(m.recent)
	m.mu.Unlock()
	if activeConvs != 0 {
		t.Fatalf("active map non-empty after concurrent stress: convs=%d", activeConvs)
	}
	if recentCount > 8 {
		t.Fatalf("recent LRU exceeded cap 8: got %d", recentCount)
	}

	// Concurrent Close calls must be idempotent and race-free.
	var closeWG sync.WaitGroup
	for range 4 {
		closeWG.Go(m.Close)
	}
	closeWG.Wait()
}

func TestWithBoundsWaitersAndReleasesCanceledWaiters(t *testing.T) {
	m := testMemory(t, Config{MaxWaiters: 2})

	holding := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unlock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unlock)

	holderDone := make(chan struct{})
	go func() {
		defer close(holderDone)
		_ = m.With(context.Background(), "#busy", func(*Conversation) {
			close(holding)
			<-release
		})
	}()
	<-holding

	w1Ctx, cancelW1 := context.WithCancel(context.Background())
	defer cancelW1()
	w1Done := make(chan error, 1)
	w2Done := make(chan error, 1)
	go func() { w1Done <- m.With(w1Ctx, "#busy", func(*Conversation) {}) }()
	go func() { w2Done <- m.With(context.Background(), "#busy", func(*Conversation) {}) }()

	// Wait deterministically until holder + 2 waiters (refs == 3) are queued.
	waitRefs := func(want int) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			m.mu.Lock()
			c := m.convs[sessionName("#busy")]
			refs := 0
			if c != nil {
				refs = c.refs
			}
			m.mu.Unlock()
			if refs == want {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for #busy refs == %d", want)
	}
	waitRefs(3)

	// 3rd waiter must be rejected immediately with ErrConversationBusy without leaking refs.
	if err := m.With(context.Background(), "#busy", func(*Conversation) {
		t.Error("overflow caller ran while holder was active")
	}); !errors.Is(err, ErrConversationBusy) {
		t.Fatalf("overflow caller err = %v, want ErrConversationBusy", err)
	}

	// Cancel waiter 1; its slot must be released so a new waiter can queue.
	cancelW1()
	if err := <-w1Done; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled waiter err = %v, want context.Canceled", err)
	}
	waitRefs(2)

	w3Done := make(chan error, 1)
	go func() { w3Done <- m.With(context.Background(), "#busy", func(*Conversation) {}) }()
	waitRefs(3)

	unlock()
	<-holderDone
	if err := <-w2Done; err != nil {
		t.Fatalf("waiter 2 failed: %v", err)
	}
	if err := <-w3Done; err != nil {
		t.Fatalf("waiter 3 failed: %v", err)
	}

	m.mu.Lock()
	activeConvs := len(m.convs)
	m.mu.Unlock()
	if activeConvs != 0 {
		t.Fatalf("active map leaked after waiters drained: convs=%d", activeConvs)
	}
}
