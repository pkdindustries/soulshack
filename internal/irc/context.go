package irc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/lrstanley/girc"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
)

// ChatContextInterface provides all context needed for handling IRC messages.
type ChatContextInterface = core.ChatContextInterface

type ChatContext struct {
	context.Context
	Sys core.System
	// cfg is the pinned turn-level configuration snapshot captured at creation.
	cfg *config.Configuration
	// conversationKey is the folded channel name, or the PM sender's identity key outside channels.
	conversationKey string
	// caseMapping is the server's CASEMAPPING option captured at creation.
	caseMapping string
	client      *girc.Client
	event       *girc.Event
	args        []string
	logger      *slog.Logger
	fatalCh     chan<- error
	// parent is the bot's context; background work derives from it.
	parent context.Context
	// unprivileged strips admin privileges from passive/background derived contexts.
	unprivileged bool
}

var _ ChatContextInterface = (*ChatContext)(nil)

func cloneEvent(e *girc.Event) *girc.Event {
	if e == nil {
		return &girc.Event{}
	}
	cp := *e
	cp.Params = slices.Clone(e.Params)
	if e.Source != nil {
		src := *e.Source
		cp.Source = &src
	}
	if e.Tags != nil {
		cp.Tags = maps.Clone(e.Tags)
	}
	return &cp
}

// NewChatContext builds an event's chat context. parentctx bounds both the event
// and any background work derived from it.
func NewChatContext(parentctx context.Context, system core.System, ircclient *girc.Client, e *girc.Event, fatalCh chan<- error) (ChatContextInterface, context.CancelFunc) {
	return NewEventChatContext(parentctx, parentctx, system, ircclient, e, fatalCh)
}

// NewEventChatContext builds an event's chat context whose own deadline derives from
// eventctx (the handler's lifetime) while Background copies derive from botctx, so
// background work outlives the handler but not the bot.
func NewEventChatContext(eventctx, botctx context.Context, system core.System, ircclient *girc.Client, e *girc.Event, fatalCh chan<- error) (ChatContextInterface, context.CancelFunc) {
	parentctx := eventctx
	// Pin one config snapshot for the duration of this turn.
	settings := system.GetConfig()
	timedctx, cancel := context.WithTimeout(parentctx, settings.API.Timeout)

	// Generate a unique request ID for correlation.
	requestID := generateRequestID()

	// Never mutate the caller's event in place.
	ev := cloneEvent(e)
	if ev.Source == nil {
		ev.Source = &girc.Source{
			Name: settings.Server.Channel,
		}
	}

	// Get channel safely.
	channel := settings.Server.Channel
	if len(ev.Params) > 0 {
		channel = ev.Params[0]
	}

	caseMapping := ""
	botNick := ""
	if ircclient != nil {
		caseMapping, _ = ircclient.GetServerOption("CASEMAPPING")
		botNick = ircclient.GetNick()
	}

	last := ev.Last()
	args := strings.Fields(last)
	if rest, addressed := StripAddressed(last, botNick, caseMapping); addressed {
		args = strings.Fields(rest)
	}

	ctx := &ChatContext{
		Context:     timedctx,
		Sys:         system,
		cfg:         settings,
		caseMapping: caseMapping,
		client:      ircclient,
		event:       ev,
		args:        args,
		fatalCh:     fatalCh,
		parent:      botctx,
		logger: core.GetLogger().With(
			"request_id", requestID,
			"channel", channel,
			"source", ev.Source.Name,
		),
	}

	if IsChannel(channel) {
		ctx.conversationKey = FoldNick(channel, caseMapping)
	} else {
		ctx.conversationKey = privateConversationKey(ev, caseMapping)
	}
	return ctx, cancel
}

// privateConversationKey keys a PM conversation by a stable sender identity so a later
// holder of the same nick never opens the earlier user's private history: the folded
// services account when the server tags the message with one (account-tag), otherwise
// the folded nick plus ASCII-lowercased ident@host. A source carrying neither (a server
// notice, a synthetic event) is keyed by folded nick alone.
func privateConversationKey(ev *girc.Event, caseMapping string) string {
	if account, ok := ev.Tags.Get("account"); ok && account != "" && account != "*" && account != "0" {
		return "acct:" + FoldNick(account, caseMapping)
	}
	nick := FoldNick(ev.Source.Name, caseMapping)
	if ev.Source.Ident != "" || ev.Source.Host != "" {
		return "host:" + nick + "!" + strings.Map(foldASCII, ev.Source.Ident) + "@" + strings.Map(foldASCII, ev.Source.Host)
	}
	return nick
}

func (c *ChatContext) clone() *ChatContext {
	cp := *c
	cp.event = cloneEvent(c.event)
	cp.args = slices.Clone(c.args)
	return &cp
}

// Background returns a copy whose deadline derives from the bot's context, not
// the event's, so it can outlive the handler.
func (c *ChatContext) Background(timeout time.Duration) (ChatContextInterface, context.CancelFunc) {
	parent := c.parent
	if parent == nil {
		// Built without a parent, as in tests.
		parent = context.Background()
	}
	background, cancel := context.WithTimeout(parent, timeout)

	cp := c.clone()
	cp.Context = background
	// Background work is a unit of its own, possibly starting minutes after the event that
	// spawned it: pin the configuration as it is now, so it sees any /set made meanwhile.
	if cp.Sys != nil {
		if live := cp.Sys.GetConfig(); live != nil {
			cp.cfg = live
		}
	}
	if cp.logger != nil {
		cp.logger = cp.logger.With("background", true)
	}
	return cp, cancel
}

// WithoutAdmin returns a copy with administrative privileges stripped.
func (c *ChatContext) WithoutAdmin() ChatContextInterface {
	cp := c.clone()
	cp.unprivileged = true
	return cp
}

// UnprivilegedBackground returns a background copy with administrative privileges stripped.
func (c *ChatContext) UnprivilegedBackground(timeout time.Duration) (ChatContextInterface, context.CancelFunc) {
	parent := c.parent
	if parent == nil {
		parent = context.Background()
	}
	background, cancel := context.WithTimeout(parent, timeout)

	cp := c.clone()
	cp.Context = background
	cp.unprivileged = true
	// Background work is a unit of its own, possibly starting minutes after the event that
	// spawned it: pin the configuration as it is now, so a relay sees a /set made meanwhile.
	if cp.Sys != nil {
		if live := cp.Sys.GetConfig(); live != nil {
			cp.cfg = live
		}
	}
	if cp.logger != nil {
		cp.logger = cp.logger.With("background", true)
	}
	return cp, cancel
}

// Value resolves core.ChatKey to this context, so IRC tools find it without
// injection.
func (c *ChatContext) Value(key any) any {
	if key == core.ChatKey() {
		return ChatContextInterface(c)
	}
	return c.Context.Value(key)
}

func (c *ChatContext) GetSystem() core.System {
	return c.Sys
}

// GetConfig returns the turn's pinned configuration snapshot.
func (c *ChatContext) GetConfig() *config.Configuration {
	if c.cfg != nil {
		return c.cfg
	}
	if c.Sys != nil {
		return c.Sys.GetConfig()
	}
	return nil
}

// RefreshConfig updates and returns this context's configuration snapshot from Sys.
func (c *ChatContext) RefreshConfig() *config.Configuration {
	if c.Sys == nil {
		return c.cfg
	}
	c.cfg = c.Sys.GetConfig()
	return c.cfg
}

func (c *ChatContext) GetLogger() *slog.Logger {
	if c.logger != nil {
		return c.logger
	}
	return core.GetLogger()
}

func (c *ChatContext) Kick(channel, nick, reason string) bool {
	if c.client == nil {
		return false
	}
	c.client.Cmd.Kick(channel, nick, reason)
	return true
}

func (c *ChatContext) Topic(channel, topic string) bool {
	if c.client == nil {
		return false
	}
	c.client.Cmd.Topic(channel, topic)
	return true
}

func (c *ChatContext) IsAddressed() bool {
	if c.event == nil || c.client == nil {
		return false
	}
	_, ok := StripAddressed(c.event.Last(), c.client.GetNick(), c.caseMapping)
	return ok
}

func (c *ChatContext) Nick(nickname string) bool {
	if c.client == nil {
		return false
	}
	c.client.Cmd.Nick(nickname)
	return true
}

func (c *ChatContext) Join(channel string) bool {
	if c.client == nil {
		return false
	}
	c.client.Cmd.Join(channel)
	return true
}

func (c *ChatContext) JoinWithKey(channel, key string) bool {
	if c.client == nil {
		return false
	}
	// JoinKey sends "JOIN #chan key". Cmd.Join is variadic over channels and would send
	// "JOIN #chan,key": no key supplied, and the key tried (and logged) as a channel name.
	c.client.Cmd.JoinKey(channel, key)
	return true
}

func (c *ChatContext) FatalError(err error) {
	select {
	case c.fatalCh <- err:
	default:
	}
	if c.client != nil {
		c.client.Close()
	}
}

func (c *ChatContext) GetArgs() []string {
	return slices.Clone(c.args)
}

func (c *ChatContext) GetBotNick() string {
	if c.client == nil {
		return ""
	}
	return c.client.GetNick()
}

func (c *ChatContext) GetServerOption(key string) (string, bool) {
	if c.client == nil {
		return "", false
	}
	return c.client.GetServerOption(key)
}

func (c *ChatContext) GetSource() string {
	if c.event == nil || c.event.Source == nil {
		return ""
	}
	return c.event.Source.Name
}

// GetTarget returns the originating channel for channel events or the sender nick for PMs.
func (c *ChatContext) GetTarget() string {
	if c.event != nil && len(c.event.Params) > 0 && IsChannel(c.event.Params[0]) {
		return c.event.Params[0]
	}
	if c.event != nil && c.event.Source != nil {
		return c.event.Source.Name
	}
	return ""
}

func (c *ChatContext) IsAdmin() bool {
	if c.unprivileged || c.event == nil || c.event.Source == nil {
		return false
	}
	hostmask := c.event.Source.String()
	c.GetLogger().Debug("admin_check", "hostmask", hostmask)
	cfg := c.GetConfig()
	if cfg == nil || cfg.Bot == nil {
		return false
	}
	isAdmin := CheckAdmin(hostmask, cfg.Bot.Admins)
	if isAdmin {
		c.GetLogger().Debug("admin_verified", "hostmask", hostmask)
	}
	return isAdmin
}

func (c *ChatContext) Reply(message string) {
	if c.client == nil || c.event == nil {
		return
	}
	// Not girc's Cmd.Reply: it decides channel versus PM with an RFC length check and
	// would answer a long-named channel by private message.
	if len(c.event.Params) > 0 && IsChannel(c.event.Params[0]) {
		c.client.Cmd.Message(c.event.Params[0], message)
		return
	}
	if c.event.Source != nil && c.event.Source.Name != "" {
		c.client.Cmd.Message(c.event.Source.Name, message)
	}
}

// NewChunkWriter splits model output into IRC-sized messages. Sends abort only when the
// bot's context ends, not c's own deadline: a turn that timed out still owes the channel
// its error line and buffered text, and the consumer drains until the writer closes.
func (c *ChatContext) NewChunkWriter(output chan<- string) core.ChunkWriter {
	parent := c.parent
	if parent == nil {
		parent = context.Background()
	}
	return NewChunkerWithContext(parent, output, c.chunkSize())
}

var _ core.ChunkWriter = (*Chunker)(nil)

// defaultChunkSize applies when chunkmax is disabled.
const defaultChunkSize = 400

func (c *ChatContext) chunkSize() int {
	if cfg := c.GetConfig(); cfg != nil && cfg.Session != nil && cfg.Session.ChunkMax > 0 {
		return cfg.Session.ChunkMax
	}
	return defaultChunkSize
}

func (c *ChatContext) SendAction(target, message string) {
	if c.client == nil || target == "" {
		return
	}
	c.client.Cmd.Action(target, message)
}

func (c *ChatContext) ReplyAction(message string) {
	if c.client == nil || c.event == nil {
		return
	}
	if len(c.event.Params) > 0 && IsChannel(c.event.Params[0]) {
		c.client.Cmd.Action(c.event.Params[0], message)
		return
	}
	if c.event.Source != nil && c.event.Source.Name != "" {
		// For PMs, send a regular message back to the sender.
		c.client.Cmd.Message(c.event.Source.Name, message)
	}
}

func (c *ChatContext) SetMode(target, flags string, args ...string) bool {
	if c.client == nil {
		return false
	}
	c.client.Cmd.Mode(target, flags, args...)
	return true
}

func (c *ChatContext) Ban(channel, target string) bool {
	if c.client == nil {
		return false
	}
	c.client.Cmd.Ban(channel, target)
	return true
}

func (c *ChatContext) Unban(channel, target string) bool {
	if c.client == nil {
		return false
	}
	c.client.Cmd.Unban(channel, target)
	return true
}

func (c *ChatContext) Invite(channel, nick string) bool {
	if c.client == nil {
		return false
	}
	c.client.Cmd.Invite(channel, nick)
	return true
}

func (c *ChatContext) GetUser(nick string) *core.UserInfo {
	if c.client == nil {
		return nil
	}
	user := c.client.LookupUser(nick)
	if user == nil {
		return nil
	}
	return &core.UserInfo{
		Nick:     user.Nick,
		Ident:    user.Ident,
		Host:     user.Host,
		RealName: user.Extras.Name,
		Account:  user.Extras.Account,
		Away:     user.Extras.Away,
		Channels: slices.Clone(user.ChannelList),
	}
}

func (c *ChatContext) GetChannel(name string) *core.ChannelInfo {
	if c.client == nil {
		return nil
	}
	ch := c.client.LookupChannel(name)
	if ch == nil {
		return nil
	}
	return &core.ChannelInfo{
		Name:  ch.Name,
		Modes: ch.Modes.String(),
		Topic: ch.Topic,
	}
}

func (c *ChatContext) GetChannelUsers(channel string) []core.ChannelUser {
	if c.client == nil {
		return nil
	}
	ch := c.client.LookupChannel(channel)
	if ch == nil {
		return nil
	}

	client := c.client
	users := ch.Users(client)
	admins := ch.Admins(client)
	trusted := ch.Trusted(client)

	adminMap := make(map[string]bool)
	for _, admin := range admins {
		adminMap[admin.Nick] = true
	}
	trustedMap := make(map[string]bool)
	for _, tu := range trusted {
		trustedMap[tu.Nick] = true
	}

	var result []core.ChannelUser
	for _, user := range users {
		result = append(result, core.ChannelUser{
			Nick:    user.Nick,
			IsOp:    adminMap[user.Nick],
			IsVoice: trustedMap[user.Nick],
		})
	}
	return result
}

func (c *ChatContext) GetConversationKey() string {
	return c.conversationKey
}

func (c *ChatContext) IsPrivate() bool {
	if c.event == nil || len(c.event.Params) == 0 {
		return false
	}
	return CheckPrivate(c.event.Params[0])
}

func (c *ChatContext) GetCommand() string {
	if len(c.args) == 0 {
		return ""
	}
	return strings.ToLower(c.args[0])
}

// generateRequestID creates a unique 8-character request ID for correlation.
func generateRequestID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
