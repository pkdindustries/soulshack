// Package memory stores conversations as pollytool sessions: transcripts, artifacts and idle expiry.
//
// Transcripts are bounded by configurable retention limits (default 500 messages / 4 MiB per
// conversation) so long-lived sessions and SQLite databases do not grow without bound, while
// request-time token budgets (Budget / maxcontext) remain independent of stored retention.
// Active turn slots are kept in memory only while a turn or waiter is live; idle metadata
// (last ContextUsage and known keys) is kept in a bounded LRU cache.
package memory

import (
	"container/list"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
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

// cleanupInterval bounds how long abandoned sessions linger; turns also expire on open.
const cleanupInterval = time.Minute

// scratchTTL reaps scratch sessions orphaned mid-turn; leased ones never expire.
const scratchTTL = time.Hour

// scratchPrefix can't collide with a key: sessionName escapes every '%'.
const scratchPrefix = "%scratch-"

const (
	// defaultMaxMessages caps retained messages per conversation.
	defaultMaxMessages = 500
	// defaultMaxBytes caps approximate retained transcript bytes per conversation.
	defaultMaxBytes = 4 << 20 // 4 MiB
	// defaultMaxArtifactBytes caps total artifact bytes preserved across a retention trim.
	defaultMaxArtifactBytes = 16 << 20 // 16 MiB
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
	// Now overrides the expiry clock, for tests.
	Now func() time.Time
	// MaxMessages caps retained messages per conversation (0 = default 500, <0 = unlimited).
	MaxMessages int
	// MaxBytes caps approximate retained transcript bytes per conversation (0 = default 4 MiB, <0 = unlimited).
	MaxBytes int
	// MaxArtifactBytes caps total artifact bytes preserved when trimming (0 = default 16 MiB, <0 = unlimited).
	MaxArtifactBytes int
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

	maxMessages      int
	maxBytes         int
	maxArtifactBytes int
	maxWaiters       int
	maxCachedKeys    int

	// mu guards active turn slots (convs, keyed by storedName) and the bounded
	// idle metadata LRU (recent / recentList). Never held across I/O.
	mu         sync.Mutex
	convs      map[string]*Conversation
	recent     map[string]*list.Element
	recentList *list.List

	now func() time.Time

	budget atomic.Int64
	ttlNS  atomic.Int64
	ttlGen atomic.Uint64

	// sweepMu serializes expiry sweeps without blocking open() or SetTTL().
	sweepMu            sync.Mutex
	beforeExpireDelete func(storedName string) // test hook invoked between ListSummaries and expireOne
	cancel             context.CancelFunc
	done               chan struct{}
	closeOnce          sync.Once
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
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	storeCfg := sessions.StoreConfig{Mode: sessions.ModeMemory, CleanupInterval: cleanupInterval, AutoSessionTTL: scratchTTL}
	if cfg.Path != "" {
		storeCfg.Mode, storeCfg.Path = sessions.ModeDisk, cfg.Path
	}
	store, err := sessions.OpenStore(storeCfg)
	if err != nil {
		return nil, fmt.Errorf("open conversation store: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Memory{
		store:            store,
		maxMessages:      resolveLimit(cfg.MaxMessages, defaultMaxMessages),
		maxBytes:         resolveLimit(cfg.MaxBytes, defaultMaxBytes),
		maxArtifactBytes: resolveLimit(cfg.MaxArtifactBytes, defaultMaxArtifactBytes),
		maxWaiters:       resolveLimit(cfg.MaxWaiters, defaultMaxWaiters),
		maxCachedKeys:    resolveLimit(cfg.MaxCachedKeys, defaultMaxCachedKeys),
		convs:            make(map[string]*Conversation),
		recent:           make(map[string]*list.Element),
		recentList:       list.New(),
		now:              now,
		cancel:           cancel,
		done:             make(chan struct{}),
	}
	m.SetBudget(cfg.Budget)
	m.SetTTL(cfg.TTL)
	go m.cleanupLoop(ctx)
	return m, nil
}

// Close stops background cleanup and closes the session store. Safe to call concurrently.
func (m *Memory) Close() {
	m.closeOnce.Do(func() {
		m.cancel()
		<-m.done
		_ = m.store.Close()
	})
}

// Budget returns the per-request token budget.
func (m *Memory) Budget() int { return int(m.budget.Load()) }

// SetBudget changes the token budget for all conversations.
func (m *Memory) SetBudget(tokens int) { m.budget.Store(int64(tokens)) }

// TTL returns the idle expiry.
func (m *Memory) TTL() time.Duration { return time.Duration(m.ttlNS.Load()) }

// SetTTL changes the idle expiry for all conversations, stored ones included.
func (m *Memory) SetTTL(d time.Duration) {
	m.ttlNS.Store(int64(d))
	m.ttlGen.Add(1)
}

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
// If the conversation does not exist or is idle past the current TTL, Exists is false.
func (m *Memory) Inspect(ctx context.Context, key string) (Snapshot, error) {
	storedName := sessionName(key)
	view, err := m.store.ReadView(ctx, sessions.ViewTarget{Name: storedName}, "")
	if errors.Is(err, sessions.ErrSessionNotFound) {
		return Snapshot{}, nil
	}
	if err != nil {
		return Snapshot{}, fmt.Errorf("inspect conversation %s: %w", key, err)
	}

	ttl := m.TTL()
	if !view.InUse && view.Metadata != nil && ttl > 0 && m.now().Sub(view.Metadata.LastUsed) > ttl {
		return Snapshot{}, nil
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

// tryLockForExpire acquires an exclusive per-key turn slot for storedName if it is
// currently idle in this process. It never blocks active keys or other conversations.
func (m *Memory) tryLockForExpire(storedName string) (func(), bool) {
	m.mu.Lock()
	if _, exists := m.convs[storedName]; exists {
		m.mu.Unlock()
		return nil, false
	}
	slot := &Conversation{
		owner:      m,
		storedName: storedName,
		turn:       make(chan struct{}, 1),
		refs:       1,
	}
	slot.turn <- struct{}{}
	m.convs[storedName] = slot
	m.mu.Unlock()

	return func() {
		slot.leave()
		m.releaseConversation(slot)
	}, true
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

func (m *Memory) recordRecent(conv *Conversation, usage ContextUsage, hasUsage bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	conv.opened = true
	storedName := conv.storedName
	if elem, ok := m.recent[storedName]; ok {
		entry := elem.Value.(*recentEntry)
		entry.key = conv.key
		entry.usage = usage
		entry.hasUsage = hasUsage
		m.recentList.MoveToFront(elem)
		return
	}
	entry := &recentEntry{
		storedName: storedName,
		key:        conv.key,
		usage:      usage,
		hasUsage:   hasUsage,
	}
	elem := m.recentList.PushFront(entry)
	m.recent[storedName] = elem
	if m.maxCachedKeys > 0 && m.recentList.Len() > m.maxCachedKeys {
		oldest := m.recentList.Back()
		if oldest != nil {
			m.recentList.Remove(oldest)
			delete(m.recent, oldest.Value.(*recentEntry).storedName)
		}
	}
}

func (m *Memory) updateRecentUsage(storedName, key string, usage ContextUsage, hasUsage bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if elem, ok := m.recent[storedName]; ok {
		entry := elem.Value.(*recentEntry)
		entry.usage = usage
		entry.hasUsage = hasUsage
		m.recentList.MoveToFront(elem)
		return
	}
	entry := &recentEntry{
		storedName: storedName,
		key:        key,
		usage:      usage,
		hasUsage:   hasUsage,
	}
	elem := m.recentList.PushFront(entry)
	m.recent[storedName] = elem
	if m.maxCachedKeys > 0 && m.recentList.Len() > m.maxCachedKeys {
		oldest := m.recentList.Back()
		if oldest != nil {
			m.recentList.Remove(oldest)
			delete(m.recent, oldest.Value.(*recentEntry).storedName)
		}
	}
}

// pruneIdle removes storedName from the idle metadata cache in O(1).
// Callers must hold the per-key expire slot for storedName.
func (m *Memory) pruneIdle(storedName string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	elem, ok := m.recent[storedName]
	if !ok {
		return
	}
	m.recentList.Remove(elem)
	delete(m.recent, storedName)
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

	mu           sync.Mutex
	session      sessions.Session
	history      []messages.ChatMessage
	historyBytes int
	usage        ContextUsage
	hasUsage     bool
}

// open leases the session, expires it if idle, and loads the transcript.
func (c *Conversation) open(ctx context.Context, key string) error {
	m := c.owner
	session, err := m.store.Acquire(ctx, c.storedName, sessions.AcquireOptions{})
	if err != nil {
		return fmt.Errorf("open conversation %s: %w", key, err)
	}
	history, err := prepare(ctx, session, m.TTL(), m.now())
	if err != nil {
		return errors.Join(fmt.Errorf("open conversation %s: %w", key, err), session.Close())
	}

	cachedUsage, cachedHasUsage := m.loadCachedUsage(c.storedName)
	bytes := totalMessageBytes(history)

	c.mu.Lock()
	c.session, c.history, c.historyBytes = session, history, bytes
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

	m.recordRecent(c, usage, hasUsage)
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

// prepare applies the current TTL. Named sessions keep a zero storage TTL
// so the store never expires them by a stale one.
func prepare(ctx context.Context, session sessions.Session, ttl time.Duration, now time.Time) ([]messages.ChatMessage, error) {
	metadata, err := session.GetMetadata(ctx)
	if err != nil {
		return nil, err
	}
	if ttl > 0 && now.Sub(metadata.LastUsed) > ttl {
		if err := session.Clear(ctx); err != nil {
			return nil, err
		}
	}
	return session.GetHistory(ctx)
}

func (c *Conversation) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session != nil {
		_ = c.session.Close()
	}
	c.session, c.history, c.historyBytes = nil, nil, 0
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

// Append adds messages to the transcript, trimming oldest turns and unreferenced
// artifacts when the conversation exceeds configured retention bounds.
func (c *Conversation) Append(msgs []messages.ChatMessage) error {
	if len(msgs) == 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session == nil {
		return ErrConversationClosed
	}

	sctx := c.session.Context()
	addedBytes := totalMessageBytes(msgs)
	if c.owner != nil && ((c.owner.maxMessages > 0 && len(c.history)+len(msgs) > c.owner.maxMessages) ||
		(c.owner.maxBytes > 0 && c.historyBytes+addedBytes > c.owner.maxBytes)) {
		combined := make([]messages.ChatMessage, len(c.history)+len(msgs))
		copy(combined, c.history)
		copy(combined[len(c.history):], msgs)
		if kept, trimmed := trimHistory(combined, c.owner.maxMessages, c.owner.maxBytes); trimmed {
			if err := rewriteSession(sctx, c.session, kept, c.owner.maxArtifactBytes); err != nil {
				return err
			}
			c.history = kept
			c.historyBytes = totalMessageBytes(kept)
			return nil
		}
	}

	if err := c.session.AddMessages(sctx, msgs); err != nil {
		return err
	}
	c.history = append(c.history, msgs...)
	c.historyBytes += addedBytes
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
	c.historyBytes = 0
	c.usage, c.hasUsage = ContextUsage{}, false
	c.mu.Unlock()

	if c.owner != nil {
		c.owner.updateRecentUsage(c.storedName, c.key, ContextUsage{}, false)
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
		c.owner.updateRecentUsage(c.storedName, c.key, usage, true)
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

// rewriteSession clears the session (collecting dropped messages and unreferenced
// artifacts and vacuuming SQLite), then restores preserved artifacts and kept messages.
func rewriteSession(ctx context.Context, session sessions.Session, kept []messages.ChatMessage, maxArtifactBytes int) error {
	store := session.ArtifactStore()
	preserved := preserveArtifacts(ctx, store, kept, maxArtifactBytes)
	if err := session.Clear(ctx); err != nil {
		return err
	}
	for _, blob := range preserved {
		if _, err := store.Put(ctx, blob); err != nil {
			return err
		}
	}
	return session.AddMessages(ctx, kept)
}

func preserveArtifacts(ctx context.Context, store artifacts.Store, kept []messages.ChatMessage, maxBytes int) []artifacts.Blob {
	if store == nil {
		return nil
	}
	seen := make(map[string]bool)
	var blobs []artifacts.Blob
	var total int64
	// Walk newest-to-oldest so recent messages' artifacts take priority under maxBytes.
	for i := len(kept) - 1; i >= 0; i-- {
		for _, part := range kept[i].Parts {
			ref := part.Artifact
			if ref == nil || ref.ID == "" || seen[ref.ID] {
				continue
			}
			seen[ref.ID] = true
			if maxBytes > 0 && ref.Bytes > 0 && total+ref.Bytes > int64(maxBytes) {
				continue
			}
			rc, err := store.Open(ctx, ref.ID)
			if err != nil {
				continue
			}
			var data []byte
			if maxBytes > 0 {
				limit := int64(maxBytes) - total
				if limit <= 0 {
					_ = rc.Close()
					continue
				}
				data, err = io.ReadAll(io.LimitReader(rc, limit+1))
				_ = rc.Close()
				if err != nil || int64(len(data)) > limit {
					continue
				}
			} else {
				data, err = io.ReadAll(rc)
				_ = rc.Close()
				if err != nil {
					continue
				}
			}
			total += int64(len(data))
			blobs = append(blobs, artifacts.Blob{
				Kind:       ref.Kind,
				MIMEType:   ref.MIMEType,
				Name:       ref.Name,
				ImageToken: ref.ImageToken,
				Reference:  ref.Reference,
				Data:       data,
			})
		}
	}
	return blobs
}

// trimHistory returns a suffix of msgs bounded by maxMessages and maxBytes
// while aligning to a clean turn boundary (user message or compaction summary)
// whenever possible so assistant tool calls and tool results remain paired.
func trimHistory(msgs []messages.ChatMessage, maxMessages, maxBytes int) ([]messages.ChatMessage, bool) {
	n := len(msgs)
	if n == 0 || (maxMessages <= 0 && maxBytes <= 0) {
		return msgs, false
	}

	start := 0
	if maxMessages > 0 && n > maxMessages {
		start = n - maxMessages
	}
	if maxBytes > 0 {
		total := 0
		byteStart := n
		for i := n - 1; i >= start; i-- {
			sz := messageBytes(msgs[i])
			if total+sz > maxBytes && byteStart < n {
				break
			}
			total += sz
			byteStart = i
		}
		if byteStart > start {
			start = byteStart
		}
	}
	if start == 0 {
		return msgs, false
	}

	cut := -1
	for i := start; i < n; i++ {
		if isTurnBoundary(msgs[i]) {
			cut = i
			break
		}
	}
	if cut == -1 {
		if msgs[start].Role == messages.MessageRoleTool || msgs[start].Role == messages.MessageRoleInternal {
			for i := start - 1; i >= 0; i-- {
				if isTurnBoundary(msgs[i]) {
					cut = i
					break
				}
			}
		}
		if cut == -1 {
			cut = start
		}
	}
	if cut == 0 {
		return msgs, false
	}
	return slices.Clone(msgs[cut:]), true
}

func isTurnBoundary(msg messages.ChatMessage) bool {
	if msg.Role == messages.MessageRoleUser {
		return true
	}
	if comp, ok := msg.Compaction(); ok && comp.Summary != "" {
		return true
	}
	return false
}

func totalMessageBytes(msgs []messages.ChatMessage) int {
	total := 0
	for _, msg := range msgs {
		total += messageBytes(msg)
	}
	return total
}

func messageBytes(msg messages.ChatMessage) int {
	size := len(msg.Role) + len(msg.Content) + len(msg.Reasoning) + len(msg.ToolCallID) + len(msg.ToolName)
	for _, b := range msg.TextBlocks {
		size += len(b.Text)
	}
	for _, p := range msg.Parts {
		size += len(p.Text) + len(p.ImageURL) + len(p.ImageData) + len(p.Reference)
	}
	for _, tc := range msg.ToolCalls {
		size += len(tc.ID) + len(tc.Name) + len(tc.Arguments)
	}
	if size < 1 {
		size = 1
	}
	return size
}
