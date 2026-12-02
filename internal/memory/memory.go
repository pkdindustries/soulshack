// Package memory runs IRC conversations on pollytool sessions.
//
// Polly's session store owns the transcripts, artifacts, leases and idle expiry. This package
// adds what an IRC bot needs on top: one turn at a time per conversation with a bounded queue,
// a TTL polly reads live so /set sessionduration reaches every stored conversation, and a small cache of each conversation's last
// request accounting. Stored transcripts are not trimmed; request size is bounded by polly's
// compaction to the budget, not by what is stored.
package memory

import (
	"container/list"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
)

// cleanupInterval is how often polly sweeps sessions idle past the TTL; turns also expire on open.
const cleanupInterval = time.Minute

// scratchTTL reaps scratch sessions orphaned mid-turn; leased ones never expire.
const scratchTTL = time.Hour

// scratchPrefix can't collide with a key: sessionName escapes every '%'.
const scratchPrefix = "%scratch-"

const (
	// defaultMaxWaiters caps callers queued behind an active turn on a single key.
	defaultMaxWaiters = 16
	// defaultMaxCachedKeys caps in-memory metadata entries retained for idle conversations.
	defaultMaxCachedKeys = 1024
)

var (
	// ErrConversationBusy is returned when a conversation's waiter queue is full.
	ErrConversationBusy = errors.New("conversation queue is full")
	// ErrConversationClosed is returned when mutating a conversation outside an active turn.
	ErrConversationClosed = errors.New("conversation is not open")
)

// ContextUsage describes a conversation's last completed request.
type ContextUsage struct {
	// EstimatedTokens prefers the provider's count when available.
	EstimatedTokens int
	Budget          int
	// Compacted reports that requests carry a summary in place of older exchanges.
	Compacted bool
}

// Snapshot is a consistent, read-only view of an existing conversation's state.
// Inspect produces one without creating a session, updating LastUsed, or blocking
// behind an active turn lease.
type Snapshot struct {
	Exists    bool
	Messages  []messages.ChatMessage
	Usage     ContextUsage
	HasUsage  bool
	Compacted bool
}

// Config configures a Memory.
type Config struct {
	// Budget is maxcontext in tokens per request; zero is unlimited.
	Budget int
	// TTL is the idle expiry; zero never expires.
	TTL time.Duration
	// Path is the SQLite database; empty keeps conversations in memory.
	Path string
	// MaxWaiters caps concurrent callers queued behind an active turn per key (0 = default 16, <0 = unlimited).
	MaxWaiters int
	// MaxCachedKeys caps in-memory idle metadata entries (0 = default 1024, <0 = unlimited).
	MaxCachedKeys int
}

type recentEntry struct {
	storedName string
	key        string
	usage      ContextUsage
	hasUsage   bool
}

// Memory holds one conversation per key, one turn at a time.
type Memory struct {
	store *sessions.SQLiteStore

	maxWaiters    int
	maxCachedKeys int

	// mu guards active turn slots (convs, keyed by storedName) and the bounded
	// idle metadata LRU (recent / recentList). Never held across I/O.
	mu         sync.Mutex
	convs      map[string]*Conversation
	recent     map[string]*list.Element
	recentList *list.List

	budget atomic.Int64
	ttlNS  atomic.Int64

	closeOnce sync.Once
}

func resolveLimit(configured, fallback int) int {
	if configured < 0 {
		return 0
	}
	if configured == 0 {
		return fallback
	}
	return configured
}

// New opens the session store.
func New(cfg Config) (*Memory, error) {
	m := &Memory{
		maxWaiters:    resolveLimit(cfg.MaxWaiters, defaultMaxWaiters),
		maxCachedKeys: resolveLimit(cfg.MaxCachedKeys, defaultMaxCachedKeys),
		convs:         make(map[string]*Conversation),
		recent:        make(map[string]*list.Element),
		recentList:    list.New(),
	}
	m.SetBudget(cfg.Budget)
	m.SetTTL(cfg.TTL)
	// Polly reads the conversations' TTL from m each time it checks expiry.
	storeCfg := sessions.StoreConfig{Mode: sessions.ModeMemory, CleanupInterval: cleanupInterval, AutoSessionTTL: scratchTTL, NamedSessionTTL: m.TTL}
	if cfg.Path != "" {
		storeCfg.Mode, storeCfg.Path = sessions.ModeDisk, cfg.Path
	}
	store, err := sessions.OpenStore(storeCfg)
	if err != nil {
		return nil, fmt.Errorf("open conversation store: %w", err)
	}
	m.store = store
	return m, nil
}

// Close closes the session store. Safe to call concurrently.
func (m *Memory) Close() {
	m.closeOnce.Do(func() { _ = m.store.Close() })
}

// Budget returns the per-request token budget.
func (m *Memory) Budget() int { return int(m.budget.Load()) }

// SetBudget changes the token budget for all conversations.
func (m *Memory) SetBudget(tokens int) { m.budget.Store(int64(tokens)) }

// TTL returns the idle expiry.
func (m *Memory) TTL() time.Duration { return time.Duration(m.ttlNS.Load()) }

// SetTTL changes the idle expiry for all conversations, stored ones included.
func (m *Memory) SetTTL(d time.Duration) { m.ttlNS.Store(int64(d)) }

// Keys returns the keys this process has opened conversations for (active or cached).
func (m *Memory) Keys() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := make(map[string]struct{}, len(m.recent)+len(m.convs))
	for _, elem := range m.recent {
		seen[elem.Value.(*recentEntry).key] = struct{}{}
	}
	for _, conv := range m.convs {
		if conv.opened {
			seen[conv.key] = struct{}{}
		}
	}
	keys := make([]string, 0, len(seen))
	for key := range seen {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// PeekContextUsage returns the last recorded ContextUsage for key without creating
// a session, acquiring a turn lease, or performing I/O.
func (m *Memory) PeekContextUsage(key string) (ContextUsage, bool) {
	storedName := sessionName(key)
	m.mu.Lock()
	conv := m.convs[storedName]
	var cached recentEntry
	var hasCached bool
	if elem, ok := m.recent[storedName]; ok {
		cached = *elem.Value.(*recentEntry)
		hasCached = true
	}
	m.mu.Unlock()

	if conv != nil {
		if usage, ok := conv.Usage(); ok || usage.Compacted {
			return usage, ok
		}
	}
	if hasCached {
		return cached.usage, cached.hasUsage
	}
	return ContextUsage{}, false
}

// Inspect reads an existing conversation's transcript and usage metadata without
// creating a session, updating LastUsed, or blocking behind an active turn lease.
// If the conversation does not exist or is idle past the TTL, Exists is false.
func (m *Memory) Inspect(ctx context.Context, key string) (Snapshot, error) {
	storedName := sessionName(key)
	view, err := m.store.ReadView(ctx, sessions.ViewTarget{Name: storedName}, "")
	if errors.Is(err, sessions.ErrSessionNotFound) {
		return Snapshot{}, nil
	}
	if err != nil {
		return Snapshot{}, fmt.Errorf("inspect conversation %s: %w", key, err)
	}

	var usage ContextUsage
	var hasUsage bool
	if len(view.History) > 0 {
		usage, hasUsage = m.PeekContextUsage(key)
	}
	compacted := usage.Compacted || hasCompactionSummary(view.History)
	if !hasUsage && compacted {
		usage.Compacted = true
	}
	return Snapshot{
		Exists:    true,
		Messages:  view.History,
		Usage:     usage,
		HasUsage:  hasUsage,
		Compacted: compacted,
	}, nil
}

// With runs fn on key's conversation, one turn at a time.
// If ctx ends while queued, fn doesn't run and ctx's error is returned.
// If the conversation's waiter limit is reached, ErrConversationBusy is returned immediately.
func (m *Memory) With(ctx context.Context, key string, fn func(*Conversation)) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	conversation, err := m.acquireConversation(key)
	if err != nil {
		return err
	}
	defer m.releaseConversation(conversation)
	if err := conversation.enter(ctx); err != nil {
		return err
	}
	defer conversation.leave()

	if err := conversation.open(ctx, key); err != nil {
		return err
	}
	defer conversation.close()
	fn(conversation)
	return nil
}

// WithScratch runs fn on an unqueued throwaway conversation, e.g. for a child agent.
func (m *Memory) WithScratch(ctx context.Context, fn func(*Conversation)) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	name := scratchPrefix + rand.Text()
	session, err := m.store.Acquire(ctx, name, sessions.AcquireOptions{Auto: true})
	if err != nil {
		return fmt.Errorf("open scratch conversation: %w", err)
	}
	scratch := &Conversation{session: session}
	defer func() {
		scratch.close()
		// Not fn's ctx, which may have ended.
		_ = m.store.Delete(context.WithoutCancel(ctx), name)
	}()
	fn(scratch)
	return nil
}

func (m *Memory) acquireConversation(key string) (*Conversation, error) {
	storedName := sessionName(key)
	m.mu.Lock()
	defer m.mu.Unlock()
	conversation, ok := m.convs[storedName]
	if !ok {
		conversation = &Conversation{
			owner:      m,
			key:        key,
			storedName: storedName,
			turn:       make(chan struct{}, 1),
		}
		m.convs[storedName] = conversation
	} else {
		if m.maxWaiters > 0 && conversation.refs >= 1+m.maxWaiters {
			return nil, ErrConversationBusy
		}
		if conversation.key == "" {
			conversation.key = key
		}
	}
	conversation.refs++
	return conversation, nil
}

func (m *Memory) releaseConversation(conversation *Conversation) {
	m.mu.Lock()
	defer m.mu.Unlock()
	conversation.refs--
	if conversation.refs == 0 && m.convs[conversation.storedName] == conversation {
		delete(m.convs, conversation.storedName)
	}
}

func (m *Memory) loadCachedUsage(storedName string) (ContextUsage, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	elem, ok := m.recent[storedName]
	if !ok {
		return ContextUsage{}, false
	}
	entry := elem.Value.(*recentEntry)
	return entry.usage, entry.hasUsage
}

// remember records key's latest accounting in the bounded idle cache.
func (m *Memory) remember(conv *Conversation, usage ContextUsage, hasUsage bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	conv.opened = true
	if elem, ok := m.recent[conv.storedName]; ok {
		entry := elem.Value.(*recentEntry)
		entry.key, entry.usage, entry.hasUsage = conv.key, usage, hasUsage
		m.recentList.MoveToFront(elem)
		return
	}
	m.recent[conv.storedName] = m.recentList.PushFront(&recentEntry{
		storedName: conv.storedName,
		key:        conv.key,
		usage:      usage,
		hasUsage:   hasUsage,
	})
	if m.maxCachedKeys > 0 && m.recentList.Len() > m.maxCachedKeys {
		oldest := m.recentList.Back()
		m.recentList.Remove(oldest)
		delete(m.recent, oldest.Value.(*recentEntry).storedName)
	}
}

// sessionName percent-escapes nick characters like '|' and '\', and '%' to stay one-to-one.
func sessionName(key string) string {
	var b strings.Builder
	for i := 0; i < len(key); i++ {
		c := key[i]
		edge := i == 0 || i == len(key)-1
		if c < 32 || c == 127 || strings.IndexByte(`/\:*?"<>|%`, c) >= 0 || edge && (c == '.' || c == ' ') {
			fmt.Fprintf(&b, "%%%02X", c)
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// Conversation is one key's transcript and turn queue. Methods are goroutine-safe.
type Conversation struct {
	owner      *Memory
	key        string
	storedName string
	turn       chan struct{}
	refs       int  // guarded by owner.mu
	opened     bool // guarded by owner.mu

	mu       sync.Mutex
	session  sessions.Session
	history  []messages.ChatMessage // the open session's transcript, read once per turn
	usage    ContextUsage
	hasUsage bool
}

// open leases the session and loads the transcript; polly has already retired one idle past the TTL.
func (c *Conversation) open(ctx context.Context, key string) error {
	m := c.owner
	session, err := m.store.Acquire(ctx, c.storedName, sessions.AcquireOptions{})
	if err != nil {
		return fmt.Errorf("open conversation %s: %w", key, err)
	}
	history, err := session.GetHistory(ctx)
	if err != nil {
		return errors.Join(fmt.Errorf("open conversation %s: %w", key, err), session.Close())
	}

	cachedUsage, cachedHasUsage := m.loadCachedUsage(c.storedName)

	c.mu.Lock()
	c.session, c.history = session, history
	if len(history) == 0 {
		c.usage, c.hasUsage = ContextUsage{}, false
	} else {
		c.usage, c.hasUsage = cachedUsage, cachedHasUsage
		if !c.hasUsage && hasCompactionSummary(history) {
			c.usage.Compacted = true
		}
	}
	usage, hasUsage := c.usage, c.hasUsage
	c.mu.Unlock()

	m.remember(c, usage, hasUsage)
	return nil
}

func hasCompactionSummary(msgs []messages.ChatMessage) bool {
	for _, msg := range msgs {
		if comp, ok := msg.Compaction(); ok && comp.Summary != "" {
			return true
		}
	}
	return false
}

func (c *Conversation) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session != nil {
		_ = c.session.Close()
	}
	c.session, c.history = nil, nil
}

// Messages returns a copy of the transcript.
func (c *Conversation) Messages() []messages.ChatMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.history)
}

// Len returns the transcript length without copying it.
func (c *Conversation) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.history)
}

// Append adds messages to the transcript.
func (c *Conversation) Append(msgs []messages.ChatMessage) error {
	if len(msgs) == 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session == nil {
		return ErrConversationClosed
	}
	if err := c.session.AddMessages(c.session.Context(), msgs); err != nil {
		return err
	}
	c.history = append(c.history, msgs...)
	return nil
}

// Clear deletes the transcript and artifacts.
func (c *Conversation) Clear() error {
	c.mu.Lock()
	if c.session == nil {
		c.mu.Unlock()
		return ErrConversationClosed
	}
	if err := c.session.Clear(c.session.Context()); err != nil {
		c.mu.Unlock()
		return err
	}
	c.history = nil
	c.usage, c.hasUsage = ContextUsage{}, false
	c.mu.Unlock()

	if c.owner != nil {
		c.owner.remember(c, ContextUsage{}, false)
	}
	return nil
}

// Artifacts returns the conversation's artifact store, or nil outside a turn.
func (c *Conversation) Artifacts() artifacts.Store {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session == nil {
		return nil
	}
	return c.session.ArtifactStore()
}

// Compacted reports whether the conversation carries a compaction summary.
func (c *Conversation) Compacted() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.usage.Compacted || hasCompactionSummary(c.history)
}

// Usage returns the last completed turn's accounting.
func (c *Conversation) Usage() (ContextUsage, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.usage, c.hasUsage
}

// SetUsage records a completed turn's accounting.
func (c *Conversation) SetUsage(usage ContextUsage) {
	c.mu.Lock()
	c.usage, c.hasUsage = usage, true
	c.mu.Unlock()

	if c.owner != nil {
		c.owner.remember(c, usage, true)
	}
}

func (c *Conversation) enter(ctx context.Context) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	select {
	case c.turn <- struct{}{}:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func (c *Conversation) leave() {
	select {
	case <-c.turn:
	default:
	}
}
