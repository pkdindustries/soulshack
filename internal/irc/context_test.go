package irc_test

import (
	"bufio"
	"context"
	"net"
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

// A PM conversation belongs to the sender's identity, not to whoever holds the nick.
func TestPrivateConversationKeyIncludesIdentity(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	pmWithClient := func(client *girc.Client, nick, ident, host string, tags girc.Tags) string {
		ctx, cancel := irc.NewChatContext(context.Background(), sys, client, &girc.Event{
			Command: girc.PRIVMSG,
			Source:  &girc.Source{Name: nick, Ident: ident, Host: host},
			Params:  []string{"testbot", "hello"},
			Tags:    tags,
		}, nil)
		t.Cleanup(cancel)
		return ctx.GetConversationKey()
	}
	pm := func(nick, ident, host string, tags girc.Tags) string {
		return newEventContext(t, sys, &girc.Event{
			Command: girc.PRIVMSG,
			Source:  &girc.Source{Name: nick, Ident: ident, Host: host},
			Params:  []string{"testbot", "hello"},
			Tags:    tags,
		}).GetConversationKey()
	}

	alice := pm("alice", "alice", "home.example", nil)
	if alice != "host:alice!alice@home.example" {
		t.Fatalf("logged-out key = %q, want %q", alice, "host:alice!alice@home.example")
	}
	if again := pm("Alice", "ALICE", "HOME.example", nil); again != alice {
		t.Fatalf("same user got two keys: %q vs %q", alice, again)
	}
	if mallory := pm("alice", "mallory", "evil.example", nil); mallory == alice {
		t.Fatalf("a different user holding the nick shares key %q", alice)
	}

	// Non-ASCII bytes in ident/host are preserved (ASCII-only folding, not Unicode ToLower).
	if got := pm("alice", "İan", "K.example", nil); got != "host:alice!İan@K.example" {
		t.Fatalf("non-ASCII host key = %q, want %q", got, "host:alice!İan@K.example")
	}

	// A services account outranks both nick and host: it follows the user across nick changes and reconnects.
	acct := pm("alice", "alice", "home.example", girc.Tags{"account": "Alice"})
	if acct != "acct:alice" {
		t.Fatalf("account key = %q, want %q", acct, "acct:alice")
	}
	if moved := pm("alice_", "other", "mobile.example", girc.Tags{"account": "alice"}); moved != acct {
		t.Fatalf("logged-in user after nick/host change got two keys: %q vs %q", acct, moved)
	}
	if acct == alice {
		t.Fatal("logged-in and logged-out senders share a key")
	}
	if other := pm("alice", "alice", "home.example", girc.Tags{"account": "mallory"}); other == acct {
		t.Fatal("different accounts share a key")
	}

	// Logged-out account tag sentinels ("", "*", "0") fall back to host keying.
	for _, sentinel := range []string{"", "*", "0"} {
		if got := pm("alice", "alice", "home.example", girc.Tags{"account": sentinel}); got != alice {
			t.Errorf("account=%q produced %q, want host fallback %q", sentinel, got, alice)
		}
	}

	// acct: and host: prefixes are disjoint even for crafted accounts/idents.
	acctWithAt := pm("alice", "x", "y", girc.Tags{"account": "foo@bar.example"})
	hostCrafted := pm("alice", "account:foo", "bar.example", nil)
	if acctWithAt == hostCrafted {
		t.Fatalf("account key %q collided with crafted host key", acctWithAt)
	}

	// Missing ident and host falls back to bare folded nick.
	if bare := pm("Alice[1]", "", "", nil); bare != "alice{1}" {
		t.Fatalf("bare nick fallback = %q, want %q", bare, "alice{1}")
	}

	// CASEMAPPING controls folding of both nicks and accounts (rfc1459 vs ascii).
	if a1, a2 := pm("alice", "u", "h", girc.Tags{"account": "Alice["}), pm("alice", "u", "h", girc.Tags{"account": "alice{"}); a1 != a2 {
		t.Fatalf("rfc1459 account folding mismatch: %q vs %q", a1, a2)
	}
	asciiClient, _ := startMockIRCClient(t, ":srv 005 testbot CASEMAPPING=ascii :are supported by this server")
	if cm, ok := asciiClient.GetServerOption("CASEMAPPING"); !ok || cm != "ascii" {
		t.Fatalf("mock client CASEMAPPING = (%q, %v), want (ascii, true)", cm, ok)
	}
	if n1, n2 := pmWithClient(asciiClient, "Alice[", "u", "h", nil), pmWithClient(asciiClient, "alice{", "u", "h", nil); n1 == n2 {
		t.Fatalf("ascii server merged distinct nicks: %q", n1)
	}
	if a1, a2 := pmWithClient(asciiClient, "alice", "u", "h", girc.Tags{"account": "Alice["}), pmWithClient(asciiClient, "alice", "u", "h", girc.Tags{"account": "alice{"}); a1 == a2 {
		t.Fatalf("ascii server merged distinct accounts: %q", a1)
	}
}

// startMockIRCClient connects a girc.Client to an in-memory net.Pipe, optionally
// delivers server lines (such as 005 ISUPPORT), and returns the client plus a
// channel of wire lines emitted by the client.
func startMockIRCClient(t *testing.T, serverLines ...string) (*girc.Client, <-chan string) {
	t.Helper()
	client := girc.New(girc.Config{
		Server:     "mock.irc",
		Port:       6667,
		Nick:       "testbot",
		User:       "bot",
		Name:       "bot",
		AllowFlood: true,
	})
	serverConn, clientConn := net.Pipe()
	sent := make(chan string, 64)
	ready := make(chan struct{})

	go func() {
		defer close(sent)
		reader := bufio.NewReader(serverConn)
		signaled := false
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if !signaled && strings.HasPrefix(line, "NICK ") {
				signaled = true
				if len(serverLines) > 0 {
					go func() {
						for _, srvLine := range serverLines {
							_, _ = serverConn.Write([]byte(srvLine + "\r\n"))
						}
					}()
				}
				close(ready)
			}
			sent <- line
		}
	}()

	connectDone := make(chan struct{})
	go func() {
		defer close(connectDone)
		_ = client.MockConnect(clientConn)
	}()

	t.Cleanup(func() {
		client.Close()
		_ = serverConn.Close()
		_ = clientConn.Close()
		<-connectDone
	})

	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		t.Fatal("mock IRC client did not finish handshake")
	}

	if len(serverLines) > 0 {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if _, ok := client.GetServerOption("CASEMAPPING"); ok {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	return client, sent
}

func waitForWireLine(t *testing.T, sent <-chan string, prefix string) string {
	t.Helper()
	timeout := time.After(3 * time.Second)
	for {
		select {
		case line, ok := <-sent:
			if !ok {
				t.Fatalf("wire channel closed before receiving %q", prefix)
			}
			if strings.HasPrefix(line, prefix) {
				return line
			}
		case <-timeout:
			t.Fatalf("timed out waiting for wire line starting with %q", prefix)
		}
	}
}

func TestChatContextJoinWithKeySendsJoinKeyOnWire(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	client, sent := startMockIRCClient(t)

	ctx, cancel := irc.NewChatContext(context.Background(), sys, client, &girc.Event{Command: girc.CONNECTED}, nil)
	defer cancel()

	if !ctx.JoinWithKey("#secret", "s3cr3t") {
		t.Fatal("JoinWithKey returned false")
	}

	got := waitForWireLine(t, sent, "JOIN ")
	if got != "JOIN #secret s3cr3t" {
		t.Fatalf("JoinWithKey wire line = %q, want %q", got, "JOIN #secret s3cr3t")
	}
}

func TestChatContextReplyAndActionOnLongAndColonChannels(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	client, sent := startMockIRCClient(t)

	longChan := "#" + strings.Repeat("a", 63)
	for _, channel := range []string{longChan, "#room:sub"} {
		ctx, cancel := irc.NewChatContext(context.Background(), sys, client, &girc.Event{
			Command: girc.PRIVMSG,
			Source:  &girc.Source{Name: "alice", Ident: "a", Host: "example.org"},
			Params:  []string{channel, "testbot: hi"},
		}, nil)
		defer cancel()

		ctx.Reply("hello channel")
		gotReply := waitForWireLine(t, sent, "PRIVMSG ")
		if want := "PRIVMSG " + channel + " :hello channel"; gotReply != want {
			t.Errorf("Reply(%q) wire = %q, want %q", channel, gotReply, want)
		}

		ctx.ReplyAction("waves")
		gotAction := waitForWireLine(t, sent, "PRIVMSG ")
		if want := "PRIVMSG " + channel + " :\x01ACTION waves\x01"; gotAction != want {
			t.Errorf("ReplyAction(%q) wire = %q, want %q", channel, gotAction, want)
		}
	}
}

func TestBackgroundAndUnprivilegedBackgroundRefreshConfig(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Model.Model = "initial-model"
	})

	chat := newEventContext(t, sys, &girc.Event{
		Command: girc.PRIVMSG,
		Source:  &girc.Source{Name: "alice"},
		Params:  []string{"#test", "hello"},
	})

	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Model.Model = "updated-model"
	})

	// Original turn stays pinned.
	if got := chat.GetConfig().Model.Model; got != "initial-model" {
		t.Fatalf("original context config = %q, want initial-model", got)
	}

	bg, cancelBg := chat.Background(time.Minute)
	defer cancelBg()
	if got := bg.GetConfig().Model.Model; got != "updated-model" {
		t.Fatalf("Background() config = %q, want updated-model", got)
	}

	unpriv, cancelUnpriv := chat.UnprivilegedBackground(time.Minute)
	defer cancelUnpriv()
	if got := unpriv.GetConfig().Model.Model; got != "updated-model" {
		t.Fatalf("UnprivilegedBackground() config = %q, want updated-model", got)
	}
}
