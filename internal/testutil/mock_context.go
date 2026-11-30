package testutil

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/memory"
)

// MockChatContext implements core.ChatContextInterface for testing.
// All interface methods are safe for concurrent use under -race.
type MockChatContext struct {
	context.Context

	// mu guards all mutable fields during concurrent reads/writes.
	mu sync.Mutex

	// Configurable return values
	Addressed bool
	Admin     bool
	Private   bool
	Command   string
	Source    string
	Args      []string

	// Recorded replies and actions, guarded by mu; read via AllReplies/AllActions while background work may still reply.
	Replies []string
	Actions []string

	// Injected dependencies
	conversation *memory.Conversation
	cfg          *config.Store
	sys          core.System
	logger       *slog.Logger

	// Parent stands in for the bot's context; cancel it to simulate shutdown.
	Parent context.Context

	// Mock data for lookups
	Users         map[string]*core.UserInfo
	Channels      map[string]*core.ChannelInfo
	ChannelUsers  map[string][]core.ChannelUser
	BotNick       string
	ServerOptions map[string]string
}

// Verify MockChatContext implements core.ChatContextInterface.
var _ core.ChatContextInterface = (*MockChatContext)(nil)

// NewMockContext creates a new MockChatContext with sensible defaults.
func NewMockContext() *MockChatContext {
	return &MockChatContext{
		Context:      context.Background(),
		Addressed:    true,
		Admin:        false,
		Private:      false,
		Source:       "testuser",
		Args:         []string{},
		Replies:      []string{},
		Actions:      []string{},
		logger:       slog.New(discardHandler{}),
		Users:        make(map[string]*core.UserInfo),
		Channels:     make(map[string]*core.ChannelInfo),
		ChannelUsers: make(map[string][]core.ChannelUser),
		BotNick:      "soulshack",
	}
}

// discardHandler is a slog.Handler that discards all log records.
type discardHandler struct{}

func (discardHandler) Enabled(context.Context, slog.Level) bool  { return false }
func (discardHandler) Handle(context.Context, slog.Record) error { return nil }
func (d discardHandler) WithAttrs([]slog.Attr) slog.Handler      { return d }
func (d discardHandler) WithGroup(string) slog.Handler           { return d }

// Builder methods for fluent test setup

// WithContext sets a custom context (for timeout/cancellation testing).
func (m *MockChatContext) WithContext(ctx context.Context) *MockChatContext {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Context = ctx
	return m
}

// WithAdmin sets the admin flag.
func (m *MockChatContext) WithAdmin(admin bool) *MockChatContext {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Admin = admin
	return m
}

// WithAddressed sets whether the bot was addressed.
func (m *MockChatContext) WithAddressed(addressed bool) *MockChatContext {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Addressed = addressed
	return m
}

// WithPrivate sets whether this is a private message.
func (m *MockChatContext) WithPrivate(private bool) *MockChatContext {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Private = private
	return m
}

// WithArgs sets the parsed arguments.
func (m *MockChatContext) WithArgs(args ...string) *MockChatContext {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Args = slices.Clone(args)
	if len(args) > 0 {
		m.Command = strings.ToLower(args[0])
	} else {
		m.Command = ""
	}
	return m
}

// WithSource sets the source nick.
func (m *MockChatContext) WithSource(source string) *MockChatContext {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Source = source
	return m
}

// WithConfig pins this context's configuration, overriding the system's.
func (m *MockChatContext) WithConfig(cfg *config.Configuration) *MockChatContext {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cfg = config.NewStore(cfg)
	return m
}

// WithSystem sets the system.
func (m *MockChatContext) WithSystem(sys core.System) *MockChatContext {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sys = sys
	return m
}

// WithConversation sets the conversation Turn uses.
func (m *MockChatContext) WithConversation(conversation *memory.Conversation) *MockChatContext {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.conversation = conversation
	return m
}

// WithLogger sets the logger returned by GetLogger.
func (m *MockChatContext) WithLogger(logger *slog.Logger) *MockChatContext {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logger = logger
	return m
}

// WithURLWatcher sets the URLWatcher config flag.
func (m *MockChatContext) WithURLWatcher(enabled bool) *MockChatContext {
	m.updateConfig(func(c *config.Configuration) error {
		c.Bot.URLWatcher = enabled
		return nil
	})
	return m
}

// Thread-safe lookup mutators

func (m *MockChatContext) SetUser(nick string, info *core.UserInfo) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Users == nil {
		m.Users = make(map[string]*core.UserInfo)
	}
	m.Users[nick] = info
}

func (m *MockChatContext) SetChannel(name string, info *core.ChannelInfo) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Channels == nil {
		m.Channels = make(map[string]*core.ChannelInfo)
	}
	m.Channels[name] = info
}

func (m *MockChatContext) SetChannelUsers(channel string, users []core.ChannelUser) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ChannelUsers == nil {
		m.ChannelUsers = make(map[string][]core.ChannelUser)
	}
	m.ChannelUsers[channel] = slices.Clone(users)
}

func (m *MockChatContext) SetBotNick(nick string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.BotNick = nick
}

func (m *MockChatContext) SetServerOption(key, value string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ServerOptions == nil {
		m.ServerOptions = make(map[string]string)
	}
	m.ServerOptions[key] = value
}

// Event methods

func (m *MockChatContext) IsAddressed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Addressed
}

func (m *MockChatContext) IsAdmin() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Admin
}

func (m *MockChatContext) IsPrivate() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Private
}

func (m *MockChatContext) GetCommand() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Command
}

func (m *MockChatContext) GetSource() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Source
}

func (m *MockChatContext) GetArgs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.Args)
}

// Responder methods

func (m *MockChatContext) Reply(msg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Replies = append(m.Replies, msg)
}

func (m *MockChatContext) ReplyAction(msg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Actions = append(m.Actions, msg)
}

func (m *MockChatContext) SendAction(string, string) {}

// Controller methods: no-ops that report success.
func (m *MockChatContext) Join(string) bool                       { return true }
func (m *MockChatContext) JoinWithKey(string, string) bool        { return true }
func (m *MockChatContext) Nick(string) bool                       { return true }
func (m *MockChatContext) SetMode(string, string, ...string) bool { return true }
func (m *MockChatContext) Kick(string, string, string) bool       { return true }
func (m *MockChatContext) Topic(string, string) bool              { return true }
func (m *MockChatContext) Ban(string, string) bool                { return true }
func (m *MockChatContext) Unban(string, string) bool              { return true }
func (m *MockChatContext) Invite(string, string) bool             { return true }
func (m *MockChatContext) FatalError(error)                       {}

func (m *MockChatContext) GetUser(nick string) *core.UserInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Users[nick]
}

func (m *MockChatContext) GetChannel(channel string) *core.ChannelInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Channels[channel]
}

func (m *MockChatContext) GetChannelUsers(channel string) []core.ChannelUser {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.ChannelUsers[channel])
}

func (m *MockChatContext) GetBotNick() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.BotNick
}

func (m *MockChatContext) GetServerOption(key string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	value, ok := m.ServerOptions[key]
	return value, ok
}

// Runtime methods

// Turn wraps this context in a turn over the WithConversation conversation.
func (m *MockChatContext) Turn() *core.Turn {
	m.mu.Lock()
	conv := m.conversation
	m.mu.Unlock()
	return &core.Turn{ChatContextInterface: m, Conversation: conv}
}

func (m *MockChatContext) GetConversationKey() string {
	m.mu.Lock()
	priv := m.Private
	src := m.Source
	m.mu.Unlock()
	if priv && src != "" {
		return strings.ToLower(src)
	}
	return m.GetConfig().Server.Channel
}

// Value resolves core.ChatKey to this mock, as the IRC context does.
func (m *MockChatContext) Value(key any) any {
	if key == core.ChatKey() {
		return core.ChatContextInterface(m)
	}
	m.mu.Lock()
	ctx := m.Context
	m.mu.Unlock()
	return ctx.Value(key)
}

func (m *MockChatContext) Deadline() (time.Time, bool) {
	m.mu.Lock()
	ctx := m.Context
	m.mu.Unlock()
	return ctx.Deadline()
}

func (m *MockChatContext) Done() <-chan struct{} {
	m.mu.Lock()
	ctx := m.Context
	m.mu.Unlock()
	return ctx.Done()
}

func (m *MockChatContext) Err() error {
	m.mu.Lock()
	ctx := m.Context
	m.mu.Unlock()
	return ctx.Err()
}

// Background returns a context derived from Parent, not this one, with its own
// deadline. Replies still record on this mock.
func (m *MockChatContext) Background(timeout time.Duration) (core.ChatContextInterface, context.CancelFunc) {
	return m.background(timeout, false)
}

// WithoutAdmin returns a derived view sharing this mock's recorders whose IsAdmin() is always false.
func (m *MockChatContext) WithoutAdmin() core.ChatContextInterface {
	return &unprivilegedMockContext{MockChatContext: m}
}

// UnprivilegedBackground returns a background context with IsAdmin() always false.
func (m *MockChatContext) UnprivilegedBackground(timeout time.Duration) (core.ChatContextInterface, context.CancelFunc) {
	return m.background(timeout, true)
}

func (m *MockChatContext) background(timeout time.Duration, unprivileged bool) (core.ChatContextInterface, context.CancelFunc) {
	m.mu.Lock()
	parent := m.Parent
	m.mu.Unlock()
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	return &backgroundMockContext{MockChatContext: m, ctx: ctx, unprivileged: unprivileged}, cancel
}

type unprivilegedMockContext struct {
	*MockChatContext
}

func (u *unprivilegedMockContext) IsAdmin() bool { return false }

func (u *unprivilegedMockContext) WithoutAdmin() core.ChatContextInterface { return u }

func (u *unprivilegedMockContext) Background(timeout time.Duration) (core.ChatContextInterface, context.CancelFunc) {
	return u.MockChatContext.background(timeout, true)
}

func (u *unprivilegedMockContext) UnprivilegedBackground(timeout time.Duration) (core.ChatContextInterface, context.CancelFunc) {
	return u.MockChatContext.background(timeout, true)
}

func (u *unprivilegedMockContext) Value(key any) any {
	if key == core.ChatKey() {
		return core.ChatContextInterface(u)
	}
	return u.MockChatContext.Value(key)
}

// backgroundMockContext shares the mock's recorders but swaps its context.
type backgroundMockContext struct {
	*MockChatContext
	ctx          context.Context
	unprivileged bool
}

func (b *backgroundMockContext) Deadline() (time.Time, bool) { return b.ctx.Deadline() }
func (b *backgroundMockContext) Done() <-chan struct{}       { return b.ctx.Done() }
func (b *backgroundMockContext) Err() error                  { return b.ctx.Err() }

func (b *backgroundMockContext) IsAdmin() bool {
	if b.unprivileged {
		return false
	}
	return b.MockChatContext.IsAdmin()
}

func (b *backgroundMockContext) WithoutAdmin() core.ChatContextInterface {
	return &backgroundMockContext{MockChatContext: b.MockChatContext, ctx: b.ctx, unprivileged: true}
}

func (b *backgroundMockContext) Background(timeout time.Duration) (core.ChatContextInterface, context.CancelFunc) {
	return b.MockChatContext.background(timeout, b.unprivileged)
}

func (b *backgroundMockContext) UnprivilegedBackground(timeout time.Duration) (core.ChatContextInterface, context.CancelFunc) {
	return b.MockChatContext.background(timeout, true)
}

func (b *backgroundMockContext) Value(key any) any {
	if key == core.ChatKey() {
		return core.ChatContextInterface(b)
	}
	return b.ctx.Value(key)
}

// NewChunkWriter passes chunks through unframed.
func (m *MockChatContext) NewChunkWriter(output chan<- string) core.ChunkWriter {
	return passthroughChunkWriter{output: output}
}

type passthroughChunkWriter struct{ output chan<- string }

func (w passthroughChunkWriter) Write(content string) {
	if content != "" {
		w.output <- content
	}
}

func (w passthroughChunkWriter) Flush() {}

// GetConfig returns the pinned config if set, else the system's.
func (m *MockChatContext) GetConfig() *config.Configuration {
	m.mu.Lock()
	cfg := m.cfg
	sys := m.sys
	if cfg == nil && sys == nil {
		cfg = config.NewStore(DefaultTestConfig())
		m.cfg = cfg
	}
	m.mu.Unlock()

	if cfg != nil {
		return cfg.Snapshot()
	}
	return sys.GetConfig()
}

func (m *MockChatContext) updateConfig(fn func(*config.Configuration) error) {
	m.mu.Lock()
	cfg := m.cfg
	sys := m.sys
	if cfg == nil && sys == nil {
		cfg = config.NewStore(DefaultTestConfig())
		m.cfg = cfg
	}
	m.mu.Unlock()

	if cfg == nil && sys != nil {
		if err := sys.UpdateConfig(fn); err != nil {
			panic(err)
		}
		return
	}
	if err := cfg.Update(fn); err != nil {
		panic(err)
	}
}

func (m *MockChatContext) GetSystem() core.System {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sys
}

func (m *MockChatContext) GetLogger() *slog.Logger {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.logger
}

// Assertion helpers

// HasReply checks if any reply contains the given substring.
func (m *MockChatContext) HasReply(substring string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.Replies {
		if strings.Contains(r, substring) {
			return true
		}
	}
	return false
}

// LastReply returns the last reply, or empty string if none.
func (m *MockChatContext) LastReply() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.Replies) == 0 {
		return ""
	}
	return m.Replies[len(m.Replies)-1]
}

// ReplyCount returns the number of replies.
func (m *MockChatContext) ReplyCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.Replies)
}

// AllReplies returns a copy of the replies so far; safe during background work.
func (m *MockChatContext) AllReplies() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.Replies...)
}

func (m *MockChatContext) AllActions() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.Actions...)
}
