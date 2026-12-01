package core

import (
	"context"
	"log/slog"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/memory"
)

// ChunkWriter splits model output into transport-sized messages.
type ChunkWriter interface {
	Write(content string)
	Flush()
}

// EventContext provides metadata about the incoming IRC event and conversation key.
type EventContext interface {
	IsAddressed() bool
	IsAdmin() bool
	IsPrivate() bool
	GetCommand() string
	GetSource() string
	GetArgs() []string
	GetConversationKey() string
}

// MessageSender sends replies and actions back to IRC.
type MessageSender interface {
	Reply(string)
	ReplyAction(string)
	SendAction(target, message string)
	NewChunkWriter(output chan<- string) ChunkWriter
}

// ChannelModerator performs IRC channel and session control operations.
type ChannelModerator interface {
	Join(string) bool
	JoinWithKey(channel, key string) bool
	Nick(string) bool
	FatalError(err error)
	SetMode(target, flags string, args ...string) bool
	Kick(channel, nick, reason string) bool
	Ban(channel, target string) bool
	Unban(channel, target string) bool
	Invite(channel, nick string) bool
	Topic(channel, topic string) bool
}

// ChannelQuerier inspects cached IRC user, channel, and server state.
type ChannelQuerier interface {
	GetUser(nick string) *UserInfo
	GetChannel(name string) *ChannelInfo
	GetChannelUsers(channel string) []ChannelUser
	GetBotNick() string
	GetServerOption(key string) (string, bool)
}

// ConfigProvider returns a snapshot of the live bot configuration.
type ConfigProvider interface {
	GetConfig() *config.Configuration
}

// RuntimeContext provides access to runtime configuration, system services, and logging.
type RuntimeContext interface {
	ConfigProvider
	GetSystem() System
	GetLogger() *slog.Logger
}

// ChatContextInterface provides all context needed for handling IRC events.
// Callers should depend on the narrowest role interface they require where practical.
type ChatContextInterface interface {
	context.Context
	EventContext
	MessageSender
	ChannelModerator
	ChannelQuerier
	RuntimeContext

	// Background returns a copy that outlives the event, with only the deadline changed.
	// Caller owns the cancel func.
	Background(timeout time.Duration) (ChatContextInterface, context.CancelFunc)

	// WithoutAdmin returns a copy with administrative privileges stripped (IsAdmin() == false).
	WithoutAdmin() ChatContextInterface

	// UnprivilegedBackground returns a background copy that outlives the event with
	// administrative privileges stripped (IsAdmin() == false). Caller owns the cancel func.
	UnprivilegedBackground(timeout time.Duration) (ChatContextInterface, context.CancelFunc)
}

// chatKey: a chat context answers it itself; WithChat is for bare contexts.
type chatKey struct{}

// ChatKey is the key a ChatContextInterface answers Value with.
func ChatKey() any { return chatKey{} }

// WithChat attaches a chat context to ctx.
func WithChat(ctx context.Context, chat ChatContextInterface) context.Context {
	return context.WithValue(ctx, chatKey{}, chat)
}

// ChatFromContext returns the chat context in ctx.
func ChatFromContext(ctx context.Context) (ChatContextInterface, bool) {
	chat, ok := ctx.Value(chatKey{}).(ChatContextInterface)
	return chat, ok
}

// CompletionStream carries IRC output on Chunks and the result on Done.
// Drain Chunks before reading Done; both close after history is saved.
type CompletionStream struct {
	Chunks <-chan string
	Done   <-chan error
}

// LLM defines the interface for the language model client.
type LLM interface {
	ChatCompletionStream(*Turn, *llm.CompletionRequest) CompletionStream
	// RunSubagent runs a child agent to completion. It blocks.
	RunSubagent(context.Context, SubagentSpec) (SubagentResult, error)
}

// SubagentSpec is a child agent's full input; the child outlives its turn, so nothing comes from ctx.
type SubagentSpec struct {
	// Task is the brief; the child knows nothing else unless History is provided.
	Task string
	// Label is a short display name.
	Label string
	// Model optionally overrides SubagentModel and cfg.Model.Model.
	Model string
	// Prompt optionally replaces the default child system prompt.
	Prompt string
	// ThinkingEffort optionally overrides cfg.Model.ThinkingEffort.
	ThinkingEffort string
	// MaxTokens optionally (>0) overrides cfg.Model.MaxTokens.
	MaxTokens int
	// Temperature optionally (non-nil) overrides cfg.Model.Temperature.
	Temperature *float32
	// TopP optionally (non-nil) overrides sampling top_p (0 = provider default).
	TopP *float64
	// TopK optionally (non-nil) overrides sampling top_k (0 = provider default).
	TopK *int
	// MinP optionally (non-nil) overrides sampling min_p (0 = provider default).
	MinP *float64
	// PresencePenalty optionally (non-nil) overrides sampling presence_penalty (0 = provider default).
	PresencePenalty *float64
	// Tools are allowed names or globs.
	Tools []string
	// RestrictTools makes empty Tools fail closed to zero tools; when false and
	// len(Tools) == 0, the child inherits all child-safe parent tools.
	RestrictTools bool
	// Timeout optionally (>0) caps the child agent's execution time.
	Timeout time.Duration
	// History optionally supplies prior conversation messages (e.g. for memory: "channel" runs).
	History []messages.ChatMessage
	// Registry is the parent's registry the child's tools derive from.
	Registry *tools.ToolRegistry
	// Config is the child's snapshot.
	Config *config.Configuration
	// Artifacts stores large tool output; nil disables it.
	Artifacts artifacts.Store
}

// SubagentResult is a child's reply and token usage.
type SubagentResult struct {
	Text                      string
	InputTokens, OutputTokens int
}

// AgentInfo describes a running child agent.
type AgentInfo struct {
	Label        string
	Conversation string
	Source       string
	Started      time.Time
}

// Agents tracks running child agents, process-wide.
type Agents interface {
	// List returns the running children, oldest first.
	List() []AgentInfo
}

// System holds the bot's singleton runtime services and coordinates mutations and shutdown.
type System interface {
	GetToolRegistry() *tools.ToolRegistry
	// GetAgentToolRegistry returns the tool registry visible to a named YAML agent.
	// When the agent loaded path-specified tools that are not on the main bot, the
	// returned registry includes those tools without exposing them to the main bot.
	GetAgentToolRegistry(agentName string) *tools.ToolRegistry
	GetMemory() *memory.Memory
	GetLLM() LLM
	// GetAgents returns nil when subagents are disabled.
	GetAgents() Agents
	// GetConfig returns a snapshot.
	GetConfig() *config.Configuration
	// UpdateConfig applies fn to a candidate copy, syncs dependent runtime state
	// (Memory budget/TTL, LLM client) atomically under the config lock, and publishes
	// the change if fn succeeds.
	UpdateConfig(func(*config.Configuration) error) error
	// AddTool trial-loads spec, checks budget via check (if non-nil), loads spec into the
	// live registry, and records spec in Bot.Tools without holding the config write lock
	// across tool I/O.
	AddTool(spec string, check func(*config.Configuration, *tools.ToolRegistry) error) (tools.LoadResult, error)
	// RemoveTool removes tools matching pattern (exact name, namespace, or glob) from the
	// live registry and prunes matching specs from Bot.Tools.
	RemoveTool(pattern string) (removed []string, isNamespace bool, namespace string)
	// Go starts fn in a tracked background goroutine bound to the system's run context.
	// It returns false without starting fn if Close has begun.
	Go(fn func(context.Context)) bool
	// Close stops accepting new background work, cancels the system run context, waits for
	// tracked goroutines to finish (bounded by ctx), and closes ToolRegistry and Memory.
	Close(ctx context.Context) error
}
