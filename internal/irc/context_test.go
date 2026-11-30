package irc_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/lrstanley/girc"

	"pkdindustries/soulshack/internal/commands"
	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/irc"
	mocktest "pkdindustries/soulshack/internal/testutil"
)

func TestIsAdminUsesMasksAddedAtRuntime(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	setup := mocktest.NewTurnContext(t, sys, "#test").WithAdmin(true).
		WithArgs("/admins", "add", "alex!*@trusted.example")
	command := &commands.AdminCommand{}
	command.Execute(setup.Turn())
	if admins := sys.GetConfig().Bot.Admins; len(admins) != 1 || admins[0] != "alex!*@trusted.example" {
		t.Fatalf("wildcard admin was not added: %v; replies: %v", admins, setup.Replies)
	}
	for _, tt := range []struct {
		nick, host string
		want       bool
	}{
		{"alex", "trusted.example", true},
		{"Alex", "TRUSTED.example", true},
		{"other", "trusted.example", false},
		{"alex", "untrusted.example", false},
	} {
		ctx := newEventContext(t, sys, &girc.Event{
			Command: girc.PRIVMSG,
			Source:  &girc.Source{Name: tt.nick, Ident: "~alex", Host: tt.host},
			Params:  []string{"#test", "soulshack: op me"},
		})
		if got := ctx.IsAdmin(); got != tt.want {
			t.Errorf("IsAdmin(%s!~alex@%s) = %v, want %v", tt.nick, tt.host, got, tt.want)
		}
	}
}

func newEventContext(t *testing.T, sys core.System, event *girc.Event) irc.ChatContextInterface {
	t.Helper()
	cfg := sys.GetConfig()
	client := girc.New(girc.Config{Server: "localhost", Port: 6667, Nick: cfg.Server.Nick, User: "bot", Name: "bot"})
	ctx, cancel := irc.NewChatContext(context.Background(), sys, client, event, nil)
	t.Cleanup(cancel)
	return ctx
}

func TestChatContextDoesNotOpenConversation(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	for _, event := range []*girc.Event{
		{Command: girc.CONNECTED},
		{Command: girc.ERROR, Params: []string{"server closing"}},
		{Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{"#test", "ignored message"}},
	} {
		newEventContext(t, sys, event)
	}
	if keys := sys.Memory.Keys(); len(keys) != 0 {
		t.Fatalf("conversations after constructing events = %v", keys)
	}
}

func TestChatContextDistinctNickConversations(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	newContext := func(nick string) irc.ChatContextInterface {
		t.Helper()
		if !girc.IsValidNick(nick) {
			t.Fatalf("invalid fixture nick: %q", nick)
		}
		return newEventContext(t, sys, &girc.Event{
			Command: girc.PRIVMSG, Source: &girc.Source{Name: nick},
			Params: []string{mocktest.DefaultTestConfig().Server.Nick, "hello"},
		})
	}
	const secret = "private message from alice|"
	core.WithConversation(newContext("alice|"), "test", func(turn *core.Turn) {
		turn.Conversation.Append([]messages.ChatMessage{{Role: messages.MessageRoleUser, Content: secret}})
	}, nil)
	for _, nick := range []string{"alice_", "alice|"} {
		core.WithConversation(newContext(nick), "test", func(turn *core.Turn) {
			found := false
			for _, msg := range turn.Conversation.Messages() {
				found = found || msg.Content == secret
			}
			if found != (nick == "alice|") {
				t.Errorf("nick %q can read alice|'s private history: %v", nick, found)
			}
		}, nil)
	}
}

func TestChatContextUsesActualChannelForConversation(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	keys := map[string]bool{}
	for _, channel := range []string{"#one", "#two"} {
		ctx := newEventContext(t, sys, &girc.Event{Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{channel, "hello"}})
		if keys[ctx.GetConversationKey()] {
			t.Fatal("different channels share a conversation")
		}
		keys[ctx.GetConversationKey()] = true
		core.WithConversation(ctx, "test", func(turn *core.Turn) {
			turn.Conversation.Append([]messages.ChatMessage{{Role: messages.MessageRoleUser, Content: channel + " history"}})
		}, nil)
	}

	for _, channel := range []string{"#one", "#two"} {
		history := sys.Conversation(t, channel).Messages()
		if len(history) != 1 || history[0].Content != channel+" history" {
			t.Fatalf("channel %s conversation = %+v", channel, history)
		}
	}
}

func TestChatContextIsReachableFromDerivedContexts(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	ctx := newEventContext(t, sys, &girc.Event{Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{"#test", "hello"}})

	derived, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	found, err := irc.GetIRCContext(derived)
	if err != nil {
		t.Fatalf("derived context lost the chat context: %v", err)
	}
	if found != ctx {
		t.Fatalf("lookup returned %v, want the turn's chat context", found)
	}
	if _, err := irc.GetIRCContext(context.Background()); err == nil {
		t.Fatal("a context with no chat context resolved one")
	}
}

func TestChatContextChunkWriterUsesChunkMax(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	ctx := newEventContext(t, sys, &girc.Event{Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{"#test", "hello"}})

	output := make(chan string, 8)
	writer := ctx.NewChunkWriter(output)
	writer.Write(strings.Repeat("word ", 200))
	writer.Flush()
	close(output)

	got := 0
	for chunk := range output {
		got++
		if len(chunk) > sys.GetConfig().Session.ChunkMax {
			t.Fatalf("chunk of %d bytes exceeds chunkmax", len(chunk))
		}
	}
	if got < 2 {
		t.Fatalf("long output produced %d messages, want it split", got)
	}
}

func TestBackgroundOutlivesTheEventButNotTheBot(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	bot, shutdown := context.WithCancel(context.Background())
	defer shutdown()

	event := &girc.Event{Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{"#test", "testbot: go look that up"}}
	chat, cancel := irc.NewChatContext(bot, sys, mocktest.NewMockIRCClient(), event, nil)

	background, release := chat.Background(time.Minute)
	defer release()

	cancel()
	if chat.Err() == nil {
		t.Fatal("the event's context outlived its handler")
	}
	if err := background.Err(); err != nil {
		t.Fatalf("background work ended with the event it came from: %v", err)
	}
	if background.GetConversationKey() != chat.GetConversationKey() {
		t.Fatalf("background work lost its conversation: %q", background.GetConversationKey())
	}

	shutdown()
	select {
	case <-background.Done():
	case <-time.After(time.Second):
		t.Fatal("background work outlived the bot")
	}
}

func TestBackgroundResolvesItsOwnChatContext(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	event := &girc.Event{Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{"#test", "hello"}}
	chat, cancel := irc.NewChatContext(context.Background(), sys, mocktest.NewMockIRCClient(), event, nil)
	defer cancel()

	background, release := chat.Background(time.Minute)
	defer release()

	found, err := irc.GetIRCContext(background)
	if err != nil {
		t.Fatal(err)
	}
	if found != background {
		t.Fatal("background work resolved a chat context other than its own")
	}
}

func TestChatContextFoldsConversationKeys(t *testing.T) {
	sys := mocktest.NewMockSystem(t)

	// Channels with different casing share one conversation.
	upperChan := newEventContext(t, sys, &girc.Event{
		Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{"#SoulShack", "hello"},
	})
	lowerChan := newEventContext(t, sys, &girc.Event{
		Command: girc.PRIVMSG, Source: &girc.Source{Name: "bob"}, Params: []string{"#soulshack", "hi"},
	})
	if upperChan.GetConversationKey() != lowerChan.GetConversationKey() {
		t.Fatalf("channel keys differ: %q vs %q", upperChan.GetConversationKey(), lowerChan.GetConversationKey())
	}

	// PM nicks with RFC1459-equivalent casing share one conversation.
	nick1 := newEventContext(t, sys, &girc.Event{
		Command: girc.PRIVMSG, Source: &girc.Source{Name: "Alice["}, Params: []string{"testbot", "hello"},
	})
	nick2 := newEventContext(t, sys, &girc.Event{
		Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice{"}, Params: []string{"testbot", "again"},
	})
	if nick1.GetConversationKey() != nick2.GetConversationKey() {
		t.Fatalf("PM nick keys differ: %q vs %q", nick1.GetConversationKey(), nick2.GetConversationKey())
	}
}

func TestWithoutAdminAndUnprivilegedBackgroundStripAdmin(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Bot.Admins = []string{"alice!user@host"}
	})
	event := &girc.Event{
		Command: girc.PRIVMSG,
		Source:  &girc.Source{Name: "alice", Ident: "user", Host: "host"},
		Params:  []string{"#test", "hello"},
	}
	chat, cancel := irc.NewChatContext(context.Background(), sys, mocktest.NewMockIRCClient(), event, nil)
	defer cancel()

	if !chat.IsAdmin() {
		t.Fatal("expected original context to be admin")
	}

	unpriv := chat.WithoutAdmin()
	if !chat.IsAdmin() {
		t.Fatal("WithoutAdmin mutated original context")
	}
	if unpriv.IsAdmin() {
		t.Fatal("WithoutAdmin retained admin privileges")
	}
	if resolved, err := irc.GetIRCContext(unpriv); err != nil || resolved != unpriv || resolved.IsAdmin() {
		t.Fatalf("ChatFromContext on WithoutAdmin returned wrong context: resolved=%v err=%v", resolved, err)
	}

	bg, release := chat.UnprivilegedBackground(time.Minute)
	defer release()
	if bg.IsAdmin() {
		t.Fatal("UnprivilegedBackground retained admin privileges")
	}
	if resolved, err := irc.GetIRCContext(bg); err != nil || resolved != bg || resolved.IsAdmin() {
		t.Fatalf("ChatFromContext on UnprivilegedBackground returned wrong context: resolved=%v err=%v", resolved, err)
	}

	// Background derived from an already-unprivileged context stays unprivileged.
	bg2, release2 := unpriv.Background(time.Minute)
	defer release2()
	if bg2.IsAdmin() {
		t.Fatal("Background derived from WithoutAdmin regained admin privileges")
	}
}

func TestChatContext_PinnedConfigSnapshot(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Model.Model = "initial-model"
	})

	ctx := newEventContext(t, sys, &girc.Event{
		Command: girc.PRIVMSG,
		Source:  &girc.Source{Name: "alice"},
		Params:  []string{"#test", "hello"},
	})

	// Mutate live system config mid-turn.
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Model.Model = "updated-model"
	})

	// Existing turn still sees its pinned snapshot.
	if got := ctx.GetConfig().Model.Model; got != "initial-model" {
		t.Fatalf("existing turn config changed mid-turn: got %q, want %q", got, "initial-model")
	}

	// Explicit refresh or a new turn sees the updated config.
	if got := ctx.(*irc.ChatContext).RefreshConfig().Model.Model; got != "updated-model" {
		t.Fatalf("RefreshConfig() = %q, want %q", got, "updated-model")
	}
	nextTurn := newEventContext(t, sys, &girc.Event{
		Command: girc.PRIVMSG,
		Source:  &girc.Source{Name: "alice"},
		Params:  []string{"#test", "hello"},
	})
	if got := nextTurn.GetConfig().Model.Model; got != "updated-model" {
		t.Fatalf("new turn config = %q, want %q", got, "updated-model")
	}
}

func TestChatContext_DeepCopiesEventAndArgs(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	origParams := []string{"#test", "testbot: hello world"}
	origEvent := &girc.Event{
		Command: girc.PRIVMSG,
		Source:  &girc.Source{Name: "alice", Ident: "user", Host: "host"},
		Params:  origParams,
	}

	chat := newEventContext(t, sys, origEvent)
	bg, release := chat.Background(time.Minute)
	defer release()

	// Mutate caller's original event and slice after construction.
	origParams[0] = "#evil"
	origParams[1] = "mutated"
	origEvent.Source.Name = "mallory"

	if chat.GetSource() != "alice" {
		t.Fatalf("caller event mutation affected chat source: %q", chat.GetSource())
	}
	if bg.GetSource() != "alice" {
		t.Fatalf("caller event mutation affected background source: %q", bg.GetSource())
	}
	if target := chat.(*irc.ChatContext).GetTarget(); target != "#test" {
		t.Fatalf("caller event mutation affected chat target: %q", target)
	}
	if target := bg.(*irc.ChatContext).GetTarget(); target != "#test" {
		t.Fatalf("caller event mutation affected background target: %q", target)
	}

	// Mutating returned GetArgs slice must not affect the context.
	args := chat.GetArgs()
	args[0] = "tampered"
	if got := chat.GetArgs()[0]; got != "hello" {
		t.Fatalf("mutating GetArgs() modified internal args: %q", got)
	}
}

func TestChatContext_AddressedNoSpaceAndCaseInsensitive(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	for _, tc := range []struct {
		name    string
		message string
		wantCmd string
		wantArg []string
	}{
		{"colon no space", "testbot:hi", "hi", []string{"hi"}},
		{"command no space", "TestBot:/help", "/help", []string{"/help"}},
		{"comma no space", "TESTBOT,one two", "one", []string{"one", "two"}},
		{"just nick", "testbot", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := newEventContext(t, sys, &girc.Event{
				Command: girc.PRIVMSG,
				Source:  &girc.Source{Name: "alice"},
				Params:  []string{"#test", tc.message},
			})
			if !ctx.IsAddressed() {
				t.Fatalf("IsAddressed(%q) = false, want true", tc.message)
			}
			if got := ctx.GetCommand(); got != tc.wantCmd {
				t.Fatalf("GetCommand(%q) = %q, want %q", tc.message, got, tc.wantCmd)
			}
			args := ctx.GetArgs()
			if len(args) != len(tc.wantArg) {
				t.Fatalf("GetArgs(%q) = %v, want %v", tc.message, args, tc.wantArg)
			}
			for i := range tc.wantArg {
				if args[i] != tc.wantArg[i] {
					t.Errorf("args[%d] = %q, want %q", i, args[i], tc.wantArg[i])
				}
			}
		})
	}
}

func TestChatContext_SafeEmptyEventAndFailClosedAdmin(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	// Empty admins must fail closed.
	ctx := newEventContext(t, sys, &girc.Event{
		Command: girc.PRIVMSG,
		Source:  &girc.Source{Name: "alice", Ident: "u", Host: "h"},
		Params:  []string{"#test", ""},
	})
	if ctx.IsAdmin() {
		t.Fatal("IsAdmin() must be false when admin list is empty")
	}
	if cmd := ctx.GetCommand(); cmd != "" {
		t.Fatalf("GetCommand() on empty message = %q, want empty", cmd)
	}

	// Empty Params must not panic on ReplyAction, IsPrivate, or GetTarget.
	empty := newEventContext(t, sys, &girc.Event{Command: girc.CONNECTED})
	if empty.IsPrivate() {
		t.Fatal("CONNECTED event should not be private")
	}
	if empty.GetCommand() != "" {
		t.Fatal("empty event command should be empty")
	}
	empty.ReplyAction("no panic")

	// PM GetTarget returns sender nick; channel GetTarget returns channel name.
	pm := newEventContext(t, sys, &girc.Event{
		Command: girc.PRIVMSG,
		Source:  &girc.Source{Name: "alice"},
		Params:  []string{"testbot", "hi"},
	})
	if got := pm.(*irc.ChatContext).GetTarget(); got != "alice" {
		t.Fatalf("PM GetTarget() = %q, want alice", got)
	}
	if !pm.IsPrivate() {
		t.Fatal("PM IsPrivate() = false, want true")
	}
}

// A handler's context ends when the handler returns; background work must hang off the bot's.
func TestEventChatContextBackgroundOutlivesItsHandler(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	bot, shutdown := context.WithCancel(context.Background())
	defer shutdown()
	handler, handlerDone := context.WithCancel(bot)

	event := &girc.Event{Command: girc.PRIVMSG, Source: &girc.Source{Name: "alice"}, Params: []string{"#test", "testbot: go look that up"}}
	chat, cancel := irc.NewEventChatContext(handler, bot, sys, mocktest.NewMockIRCClient(), event, nil)
	defer cancel()

	// Taken before the handler returns, as a URL observation does.
	early, releaseEarly := chat.UnprivilegedBackground(time.Minute)
	defer releaseEarly()

	handlerDone()
	if chat.Err() == nil {
		t.Fatal("the event's context outlived its handler")
	}
	if err := early.Err(); err != nil {
		t.Fatalf("background work ended when its handler returned: %v", err)
	}
	// Taken after the handler returned, as a child agent's delivery does.
	late, releaseLate := chat.UnprivilegedBackground(time.Minute)
	defer releaseLate()
	if err := late.Err(); err != nil {
		t.Fatalf("background work could not start after its handler returned: %v", err)
	}

	// The turn is over, but its error line and buffered text are still owed.
	output := make(chan string, 4)
	writer := chat.NewChunkWriter(output)
	writer.Write("Error: request timed out")
	writer.Flush()
	close(output)
	if got := <-output; got != "Error: request timed out" {
		t.Fatalf("output written after the turn ended was dropped: %q", got)
	}

	shutdown()
	if early.Err() == nil || late.Err() == nil {
		t.Fatal("background work outlived the bot")
	}
}
