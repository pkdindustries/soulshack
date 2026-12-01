package behaviors

import (
	"slices"
	"testing"
	"time"

	"github.com/lrstanley/girc"

	"pkdindustries/soulshack/internal/config"
	mocktest "pkdindustries/soulshack/internal/testutil"
)

type lifecycleRecordingContext struct {
	*mocktest.MockChatContext
	joined     []string
	joinedKeys [][2]string
	nicks      []string
	fatalErrs  []error
}

func (c *lifecycleRecordingContext) Join(channel string) bool {
	c.joined = append(c.joined, channel)
	return true
}

func (c *lifecycleRecordingContext) JoinWithKey(channel, key string) bool {
	c.joinedKeys = append(c.joinedKeys, [2]string{channel, key})
	return true
}

func (c *lifecycleRecordingContext) Nick(nick string) bool {
	c.nicks = append(c.nicks, nick)
	return true
}

func (c *lifecycleRecordingContext) FatalError(err error) {
	c.fatalErrs = append(c.fatalErrs, err)
}

func TestConnectedBehavior_GuardsEmptyChannel(t *testing.T) {
	b := &ConnectedBehavior{}

	// Empty channel must NOT call Join("").
	cfgEmpty := mocktest.DefaultTestConfig()
	cfgEmpty.Server.Channel = "   "
	ctxEmpty := &lifecycleRecordingContext{MockChatContext: mocktest.NewMockContext().WithConfig(cfgEmpty)}
	b.Execute(ctxEmpty, &girc.Event{Command: girc.CONNECTED})
	if len(ctxEmpty.joined) != 0 || len(ctxEmpty.joinedKeys) != 0 {
		t.Fatalf("empty channel unexpectedly called Join: %v / %v", ctxEmpty.joined, ctxEmpty.joinedKeys)
	}

	// Non-empty channel without key calls Join.
	cfgChan := mocktest.DefaultTestConfig()
	cfgChan.Server.Channel = "#lobby"
	ctxChan := &lifecycleRecordingContext{MockChatContext: mocktest.NewMockContext().WithConfig(cfgChan)}
	b.Execute(ctxChan, &girc.Event{Command: girc.CONNECTED})
	if len(ctxChan.joined) != 1 || ctxChan.joined[0] != "#lobby" {
		t.Fatalf("expected Join(#lobby), got %v", ctxChan.joined)
	}

	// Non-empty channel with key calls JoinWithKey.
	cfgKey := mocktest.DefaultTestConfig()
	cfgKey.Server.Channel = "#secret"
	cfgKey.Server.ChannelKey = "s3cr3t"
	ctxKey := &lifecycleRecordingContext{MockChatContext: mocktest.NewMockContext().WithConfig(cfgKey)}
	b.Execute(ctxKey, &girc.Event{Command: girc.CONNECTED})
	if len(ctxKey.joinedKeys) != 1 || ctxKey.joinedKeys[0] != [2]string{"#secret", "s3cr3t"} {
		t.Fatalf("expected JoinWithKey(#secret, s3cr3t), got %v", ctxKey.joinedKeys)
	}
}

func TestNickErrorBehavior_TriesFallbackBeforeFatal(t *testing.T) {
	cfg := mocktest.DefaultTestConfig()
	cfg.Server.Nick = "soulshack"
	ctx := &lifecycleRecordingContext{MockChatContext: mocktest.NewMockContext().WithConfig(cfg)}

	b := &NickErrorBehavior{MaxRetries: 2}
	b.Execute(ctx, &girc.Event{Command: girc.ERR_NICKNAMEINUSE, Params: []string{"*", "soulshack"}})
	b.Execute(ctx, &girc.Event{Command: girc.ERR_NICKNAMEINUSE, Params: []string{"*", "soulshack_"}})

	if len(ctx.fatalErrs) != 0 {
		t.Fatalf("recoverable nick collision triggered FatalError prematurely: %v", ctx.fatalErrs)
	}
	if len(ctx.nicks) != 2 || ctx.nicks[0] != "soulshack_" || ctx.nicks[1] != "soulshack__" {
		t.Fatalf("unexpected fallback nicks: %v", ctx.nicks)
	}

	// Exhausting MaxRetries escalates cleanly to FatalError.
	b.Execute(ctx, &girc.Event{Command: girc.ERR_NICKNAMEINUSE, Params: []string{"*", "soulshack__"}})
	if len(ctx.fatalErrs) != 1 {
		t.Fatalf("expected 1 FatalError after exhausting retries, got %v", ctx.fatalErrs)
	}
}

func TestChannelErrorBehavior_RecoverableErrorsAreNonFatal(t *testing.T) {
	cfg := mocktest.DefaultTestConfig()
	cfg.Server.Channel = "#primary"
	b := &ChannelErrorBehavior{}

	// Recoverable errors on primary channel do NOT terminate the bot.
	for _, code := range []string{
		girc.ERR_NOSUCHCHANNEL,
		girc.ERR_CHANNELISFULL,
		girc.ERR_INVITEONLYCHAN,
		girc.ERR_BANNEDFROMCHAN,
	} {
		ctx := &lifecycleRecordingContext{MockChatContext: mocktest.NewMockContext().WithConfig(cfg)}
		b.Execute(ctx, &girc.Event{Command: code, Params: []string{"soulshack", "#primary"}})
		if len(ctx.fatalErrs) != 0 {
			t.Errorf("recoverable channel error %s triggered FatalError: %v", code, ctx.fatalErrs)
		}
	}

	// Even ERR_BADCHANNELKEY for a non-primary channel must NOT terminate the bot.
	ctxOther := &lifecycleRecordingContext{MockChatContext: mocktest.NewMockContext().WithConfig(cfg)}
	b.Execute(ctxOther, &girc.Event{Command: girc.ERR_BADCHANNELKEY, Params: []string{"soulshack", "#other"}})
	if len(ctxOther.fatalErrs) != 0 {
		t.Fatalf("non-primary channel key error triggered FatalError: %v", ctxOther.fatalErrs)
	}

	// ERR_BADCHANNELKEY on primary channel triggers FatalError.
	ctxBadKey := &lifecycleRecordingContext{MockChatContext: mocktest.NewMockContext().WithConfig(cfg)}
	b.Execute(ctxBadKey, &girc.Event{Command: girc.ERR_BADCHANNELKEY, Params: []string{"soulshack", "#primary"}})
	if len(ctxBadKey.fatalErrs) != 1 {
		t.Fatalf("primary channel bad key should trigger FatalError, got %v", ctxBadKey.fatalErrs)
	}
}

func TestNickErrorBehavior_WelcomeResetsRetryBudget(t *testing.T) {
	cfg := mocktest.DefaultTestConfig()
	cfg.Server.Nick = "soulshack"
	ctx := &lifecycleRecordingContext{MockChatContext: mocktest.NewMockContext().WithConfig(cfg)}

	b := &NickErrorBehavior{MaxRetries: 1}
	// One collision per connection, each resolved by the fallback, must never add up to fatal.
	for range 5 {
		b.Execute(ctx, &girc.Event{Command: girc.ERR_NICKNAMEINUSE, Params: []string{"*", "soulshack"}})
		b.Execute(ctx, &girc.Event{Command: girc.RPL_WELCOME, Params: []string{"soulshack_", "Welcome"}})
	}
	if len(ctx.fatalErrs) != 0 {
		t.Fatalf("collisions across reconnects accumulated into FatalError: %v", ctx.fatalErrs)
	}
	if len(ctx.nicks) != 5 {
		t.Fatalf("expected a fallback nick per collision, got %v", ctx.nicks)
	}
}

type rejoinRecordingContext struct {
	*mocktest.MockChatContext
	joined chan string
}

func (c *rejoinRecordingContext) Join(channel string) bool {
	c.joined <- channel
	return true
}

func TestChannelErrorBehavior_RetriesPrimaryChannelJoin(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Server.Channel = "#primary"
		c.Server.ChannelKey = ""
	})
	b := &ChannelErrorBehavior{RetryDelay: func(int) time.Duration { return time.Millisecond }}

	ctx := &rejoinRecordingContext{
		MockChatContext: mocktest.NewMockContext().WithSystem(sys).WithConfig(sys.GetConfig()),
		joined:          make(chan string, 4),
	}
	b.Execute(ctx, &girc.Event{Command: girc.ERR_CHANNELISFULL, Params: []string{"soulshack", "#primary"}})
	select {
	case channel := <-ctx.joined:
		if channel != "#primary" {
			t.Fatalf("rejoined %q, want #primary", channel)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a full primary channel was never retried")
	}

	// Other channels are not retried.
	b.Execute(ctx, &girc.Event{Command: girc.ERR_CHANNELISFULL, Params: []string{"soulshack", "#other"}})
	b.Execute(ctx, &girc.Event{Command: girc.ERR_NOSUCHCHANNEL, Params: []string{"soulshack", "#other"}})
	b.Execute(ctx, &girc.Event{Command: girc.ERR_UNAVAILRESOURCE, Params: []string{"soulshack", "#other"}})
	select {
	case channel := <-ctx.joined:
		t.Fatalf("unexpected rejoin of %q", channel)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestChannelErrorBehavior_RetriesPrimary403And437AndCaseMapping(t *testing.T) {
	for _, code := range []string{girc.ERR_NOSUCHCHANNEL, girc.ERR_UNAVAILRESOURCE} {
		t.Run("rejoin_"+code, func(t *testing.T) {
			sys := mocktest.NewMockSystem(t)
			mocktest.SetConfig(t, sys, func(c *config.Configuration) {
				c.Server.Channel = "#primary"
				c.Server.ChannelKey = ""
			})
			b := &ChannelErrorBehavior{RetryDelay: func(int) time.Duration { return time.Millisecond }}
			ctx := &rejoinRecordingContext{
				MockChatContext: mocktest.NewMockContext().WithSystem(sys).WithConfig(sys.GetConfig()),
				joined:          make(chan string, 4),
			}
			b.Execute(ctx, &girc.Event{Command: code, Params: []string{"soulshack", "#primary"}})
			select {
			case channel := <-ctx.joined:
				if channel != "#primary" {
					t.Fatalf("%s rejoined %q, want #primary", code, channel)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s on primary channel was never retried", code)
			}
		})
	}

	t.Run("rfc1459_primary_channel_case_folding", func(t *testing.T) {
		sys := mocktest.NewMockSystem(t)
		mocktest.SetConfig(t, sys, func(c *config.Configuration) {
			c.Server.Channel = "#Ops[1]"
			c.Server.ChannelKey = ""
		})
		b := &ChannelErrorBehavior{RetryDelay: func(int) time.Duration { return time.Millisecond }}

		// Under rfc1459 (default), #ops{1} folds to the same channel as #Ops[1].
		ctxRFC := &rejoinRecordingContext{
			MockChatContext: mocktest.NewMockContext().WithSystem(sys).WithConfig(sys.GetConfig()),
			joined:          make(chan string, 4),
		}
		ctxRFC.SetServerOption("CASEMAPPING", "rfc1459")
		b.Execute(ctxRFC, &girc.Event{Command: girc.ERR_NOSUCHCHANNEL, Params: []string{"soulshack", "#ops{1}"}})
		select {
		case channel := <-ctxRFC.joined:
			if channel != "#Ops[1]" {
				t.Fatalf("rejoined %q, want #Ops[1]", channel)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("rfc1459-folded primary channel #ops{1} did not trigger rejoin of #Ops[1]")
		}

		// Under ascii, #ops{1} is a distinct channel and must NOT trigger a rejoin.
		ctxASCII := &rejoinRecordingContext{
			MockChatContext: mocktest.NewMockContext().WithSystem(sys).WithConfig(sys.GetConfig()),
			joined:          make(chan string, 4),
		}
		ctxASCII.SetServerOption("CASEMAPPING", "ascii")
		b.Execute(ctxASCII, &girc.Event{Command: girc.ERR_NOSUCHCHANNEL, Params: []string{"soulshack", "#ops{1}"}})
		select {
		case channel := <-ctxASCII.joined:
			t.Fatalf("ascii casemapping unexpectedly rejoined %q for #ops{1}", channel)
		case <-time.After(50 * time.Millisecond):
		}
	})

	t.Run("registry_routes_437_nick_vs_channel", func(t *testing.T) {
		sys := mocktest.NewMockSystem(t)
		mocktest.SetConfig(t, sys, func(c *config.Configuration) {
			c.Server.Nick = "soulshack"
			c.Server.Channel = "#delayed"
			c.Server.ChannelKey = ""
		})
		reg := NewRegistry()
		reg.Register(&NickErrorBehavior{})
		reg.Register(&ChannelErrorBehavior{RetryDelay: func(int) time.Duration { return time.Millisecond }})

		// Channel 437 must skip NickErrorBehavior and reach ChannelErrorBehavior.
		chanCtx := &rejoinRecordingContext{
			MockChatContext: mocktest.NewMockContext().WithSystem(sys).WithConfig(sys.GetConfig()),
			joined:          make(chan string, 4),
		}
		if !reg.Process(chanCtx, &girc.Event{Command: girc.ERR_UNAVAILRESOURCE, Params: []string{"soulshack", "#delayed"}}) {
			t.Fatal("channel 437 was not handled by registry")
		}
		select {
		case channel := <-chanCtx.joined:
			if channel != "#delayed" {
				t.Fatalf("channel 437 rejoined %q, want #delayed", channel)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("channel 437 through registry never scheduled rejoin")
		}

		// Nick 437 must be handled by NickErrorBehavior and not trigger a channel rejoin.
		nickCtx := &lifecycleRecordingContext{
			MockChatContext: mocktest.NewMockContext().WithSystem(sys).WithConfig(sys.GetConfig()),
		}
		if !reg.Process(nickCtx, &girc.Event{Command: girc.ERR_UNAVAILRESOURCE, Params: []string{"*", "soulshack"}}) {
			t.Fatal("nick 437 was not handled by registry")
		}
		if len(nickCtx.nicks) != 1 || nickCtx.nicks[0] != "soulshack_" {
			t.Fatalf("nick 437 fallback nicks = %v, want [soulshack_]", nickCtx.nicks)
		}
	})
}

// 436 and 437 refuse a nick just as 433 does; left unhandled, registration stalls.
func TestNickErrorBehavior_HandlesCollisionAndUnavailable(t *testing.T) {
	cfg := mocktest.DefaultTestConfig()
	cfg.Server.Nick = "soulshack"
	b := &NickErrorBehavior{}
	for _, code := range []string{girc.ERR_NICKCOLLISION, girc.ERR_UNAVAILRESOURCE} {
		if !slices.Contains(b.Events(), code) {
			t.Fatalf("NickErrorBehavior does not subscribe to %s", code)
		}
		ctx := &lifecycleRecordingContext{MockChatContext: mocktest.NewMockContext().WithConfig(cfg)}
		(&NickErrorBehavior{}).Execute(ctx, &girc.Event{Command: code, Params: []string{"*", "soulshack"}})
		if len(ctx.nicks) != 1 || ctx.nicks[0] != "soulshack_" {
			t.Errorf("%s: fallback nicks = %v, want [soulshack_]", code, ctx.nicks)
		}
	}

	// 437 for a channel is about the JOIN, not the nick.
	ctx := &lifecycleRecordingContext{MockChatContext: mocktest.NewMockContext().WithConfig(cfg)}
	b.Execute(ctx, &girc.Event{Command: girc.ERR_UNAVAILRESOURCE, Params: []string{"soulshack", "#delayed"}})
	if len(ctx.nicks) != 0 {
		t.Fatalf("a channel 437 changed the nick: %v", ctx.nicks)
	}
}
