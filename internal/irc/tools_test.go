package irc

import (
	"context"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/tools"
	"pkdindustries/soulshack/internal/core"
	mocktest "pkdindustries/soulshack/internal/testutil"
)

func TestRegisterIRCToolsAreOptIn(t *testing.T) {
	registry := tools.NewToolRegistry([]tools.Tool{}, tools.WithUnsafeNoSandbox())
	RegisterIRCTools(registry)

	if got := registry.All(); len(got) != 0 {
		t.Fatalf("expected no IRC tools active by default, got %d", len(got))
	}

	for _, name := range []string{
		"irc__op", "irc__kick", "irc__ban", "irc__topic", "irc__action",
		"irc__mode_set", "irc__mode_query", "irc__invite", "irc__names", "irc__whois",
	} {
		if _, err := registry.LoadToolAuto(name); err != nil {
			t.Fatalf("LoadToolAuto(%s) failed: %v", name, err)
		}
		if _, ok := registry.Get(name); !ok {
			t.Errorf("registry does not offer %s after opt-in load", name)
		}
	}

	gotWrites := core.ChannelWriteTools(registry)
	wantWrites := ChannelWriteTools()
	if strings.Join(gotWrites, ",") != strings.Join(wantWrites, ",") {
		t.Fatalf("core.ChannelWriteTools = %v, want %v", gotWrites, wantWrites)
	}
}

type recordedMode struct {
	target, flags string
	args          []string
}

type modeRecordingContext struct {
	*mocktest.MockChatContext
	modes []recordedMode
}

func (c *modeRecordingContext) SetMode(target, flags string, args ...string) bool {
	c.modes = append(c.modes, recordedMode{target, flags, args})
	return true
}

func TestOpToolAdminOnly(t *testing.T) {
	for _, tt := range []struct {
		name                                 string
		admin, opped, grant, canceled, empty bool
		users                                []string
		wantMode, denial                     string
	}{
		{name: "admin may op self", admin: true, opped: true, grant: true, wantMode: "+o"},
		{name: "admin may op anyone", admin: true, opped: true, grant: true, users: []string{"alice", "bob"}, wantMode: "+o"},
		{name: "admin may deop anyone", admin: true, opped: true, users: []string{"alice", "bob"}, wantMode: "-o"},
		{name: "nonadmin cannot op self", opped: true, grant: true, denial: "not authorized"},
		{name: "nonadmin cannot deop self", opped: true, denial: "not authorized"},
		{name: "nonadmin cannot op others", opped: true, grant: true, users: []string{"bob"}, denial: "not authorized"},
		{name: "empty admins deny even when IsAdmin is true", admin: true, empty: true, opped: true, grant: true, denial: "not authorized"},
		{name: "bot needs ops", admin: true, grant: true, denial: "Bot does not have operator status"},
		{name: "canceled request", admin: true, opped: true, grant: true, canceled: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := mocktest.DefaultTestConfig()
			if !tt.empty {
				cfg.Bot.Admins = []string{"owner!user@trusted.example"}
			}
			users := tt.users
			if users == nil {
				users = []string{"alice"}
			}
			chat := &modeRecordingContext{MockChatContext: mocktest.NewMockContext().WithConfig(cfg).WithAdmin(tt.admin).WithSource("alice")}
			chat.ChannelUsers[cfg.Server.Channel] = []core.ChannelUser{{Nick: chat.GetBotNick(), IsOp: tt.opped}}
			ctx, cancel := context.WithCancel(core.WithChat(chat, chat))
			defer cancel()
			if tt.canceled {
				cancel()
			}
			result, err := newIrcOpTool().Execute(ctx, map[string]any{"users": users, "grant": tt.grant})
			if tt.canceled {
				if err != context.Canceled {
					t.Fatalf("expected cancellation, got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if tt.denial != "" && !strings.Contains(result, tt.denial) {
				t.Fatalf("expected denial %q, got %q", tt.denial, result)
			}
			if tt.wantMode == "" {
				if len(chat.modes) != 0 {
					t.Fatalf("denied request sent modes: %+v", chat.modes)
				}
				return
			}
			if len(chat.modes) != len(users) {
				t.Fatalf("expected modes for all requested users, got %+v", chat.modes)
			}
			for i, nick := range users {
				mode := chat.modes[i]
				if mode.target != cfg.Server.Channel || mode.flags != tt.wantMode || len(mode.args) != 1 || mode.args[0] != nick {
					t.Fatalf("unexpected mode: %+v", mode)
				}
			}
		})
	}
}

func TestChannelModToolsRequireConfiguredAdmins(t *testing.T) {
	cases := []struct {
		name string
		tool tools.Tool
		args map[string]any
	}{
		{"irc__op", newIrcOpTool(), map[string]any{"users": []string{"bob"}, "grant": true}},
		{"irc__kick", newIrcKickTool(), map[string]any{"users": []string{"bob"}, "reason": "bye"}},
		{"irc__ban", newIrcBanTool(), map[string]any{"target": "bob", "ban": true}},
		{"irc__topic", newIrcTopicTool(), map[string]any{"topic": "new topic"}},
		{"irc__mode_set", newIrcModeSetTool(), map[string]any{"modes": "+m"}},
		{"irc__invite", newIrcInviteTool(), map[string]any{"users": []string{"bob"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if desc := tc.tool.GetSchema().Description(); !strings.Contains(desc, adminOpToolNote) {
				t.Fatalf("%s description missing admin authorization note: %q", tc.name, desc)
			}
			cfg := mocktest.DefaultTestConfig() // empty Admins
			chat := mocktest.NewMockContext().WithConfig(cfg).WithAdmin(true).WithSource("alice")
			chat.ChannelUsers[cfg.Server.Channel] = []core.ChannelUser{{Nick: chat.GetBotNick(), IsOp: true}}
			result, err := tc.tool.Execute(core.WithChat(chat, chat), tc.args)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(result, "not authorized") {
				t.Fatalf("%s with empty admins returned %q, want denial", tc.name, result)
			}
		})
	}
}

func TestPublicOpsDoNotAllowOtherAdminTools(t *testing.T) {
	chat := mocktest.NewMockContext().WithConfig(mocktest.DefaultTestConfig()).WithAdmin(false)
	ctx := core.WithChat(chat, chat)
	result, err := newIrcKickTool().Execute(ctx, map[string]any{"users": []string{"alice"}, "reason": "test"})
	if err != nil || result != "You are not authorized to use this tool" {
		t.Fatalf("expected admin restriction, got %q, %v", result, err)
	}
}

type actionRecordingContext struct {
	*mocktest.MockChatContext
	sentActions [][2]string
	target      string
}

func (c *actionRecordingContext) SendAction(target, message string) {
	c.sentActions = append(c.sentActions, [2]string{target, message})
}

func (c *actionRecordingContext) GetTarget() string {
	return c.target
}

func TestIrcAction_TargetsOriginatingConversationNeverHardcodedChannel(t *testing.T) {
	cfg := mocktest.DefaultTestConfig()
	cfg.Server.Channel = "#secret-channel"

	// PM caller must NOT be able to spoof an action into cfg.Server.Channel.
	pmChat := &actionRecordingContext{
		MockChatContext: mocktest.NewMockContext().WithConfig(cfg).WithPrivate(true).WithSource("outsider"),
		target:          "outsider",
	}
	res, err := newIrcActionTool().Execute(core.WithChat(pmChat, pmChat), map[string]any{"message": "spoofed"})
	if err != nil {
		t.Fatalf("irc__action error: %v", err)
	}
	if res != "* spoofed" {
		t.Fatalf("irc__action result = %q, want %q", res, "* spoofed")
	}
	if len(pmChat.sentActions) != 0 {
		t.Fatalf("PM irc__action unexpectedly called SendAction to %v", pmChat.sentActions)
	}
	if actions := pmChat.AllActions(); len(actions) != 1 || actions[0] != "spoofed" {
		t.Fatalf("PM irc__action did not use ReplyAction: %v", actions)
	}

	// Empty message is rejected.
	if _, err := newIrcActionTool().Execute(core.WithChat(pmChat, pmChat), map[string]any{"message": "   "}); err == nil {
		t.Fatal("expected empty irc__action message to fail")
	}
}

func TestIrcQueryTools_PMInformationLeakProtection(t *testing.T) {
	cfg := mocktest.DefaultTestConfig()
	cfg.Server.Channel = "#private"
	cfg.Bot.Admins = []string{"boss!admin@trusted.example"}

	setupChat := func(private, admin bool, source string) *mocktest.MockChatContext {
		chat := mocktest.NewMockContext().WithConfig(cfg).WithPrivate(private).WithAdmin(admin).WithSource(source)
		chat.SetChannel("#private", &core.ChannelInfo{Name: "#private", Modes: "+ntk secret"})
		chat.SetChannelUsers("#private", []core.ChannelUser{
			{Nick: "soulshack", IsOp: true},
			{Nick: "Member[1]", IsVoice: true},
		})
		chat.SetUser("Member[1]", &core.UserInfo{
			Nick:     "Member[1]",
			Ident:    "mem",
			Host:     "hidden.host",
			Channels: []string{"#private"},
		})
		return chat
	}

	queryTools := []struct {
		name string
		tool tools.Tool
		args map[string]any
		leak string
	}{
		{"irc__names", newIrcNamesTool(), map[string]any{}, "Member[1]"},
		{"irc__mode_query", newIrcModeQueryTool(), map[string]any{}, "+ntk secret"},
		{"irc__whois", newIrcWhoisTool(), map[string]any{"nick": "Member[1]"}, "hidden.host"},
	}

	for _, qt := range queryTools {
		t.Run(qt.name+"/pm_outsider_denied", func(t *testing.T) {
			chat := setupChat(true, false, "stranger")
			got, err := qt.tool.Execute(core.WithChat(chat, chat), qt.args)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(got, "not authorized") {
				t.Fatalf("expected denial for PM outsider, got %q", got)
			}
			if strings.Contains(got, qt.leak) {
				t.Fatalf("leaked sensitive channel info %q to PM outsider: %q", qt.leak, got)
			}
		})

		t.Run(qt.name+"/pm_channel_member_allowed_case_folded", func(t *testing.T) {
			// RFC1459 folded nick matches Member[1].
			chat := setupChat(true, false, "member{1}")
			got, err := qt.tool.Execute(core.WithChat(chat, chat), qt.args)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(got, qt.leak) {
				t.Fatalf("expected channel member to query %s, got %q", qt.name, got)
			}
		})

		t.Run(qt.name+"/pm_admin_allowed", func(t *testing.T) {
			chat := setupChat(true, true, "boss")
			got, err := qt.tool.Execute(core.WithChat(chat, chat), qt.args)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(got, qt.leak) {
				t.Fatalf("expected admin to query %s from PM, got %q", qt.name, got)
			}
		})

		t.Run(qt.name+"/channel_turn_allowed", func(t *testing.T) {
			chat := setupChat(false, false, "anyone")
			got, err := qt.tool.Execute(core.WithChat(chat, chat), qt.args)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(got, qt.leak) {
				t.Fatalf("expected channel turn to query %s, got %q", qt.name, got)
			}
		})
	}
}

type banRecordingContext struct {
	*mocktest.MockChatContext
	bans   [][2]string
	target string
}

func (c *banRecordingContext) Ban(channel, target string) bool {
	c.bans = append(c.bans, [2]string{channel, target})
	return true
}

func (c *banRecordingContext) GetTarget() string { return c.target }

func TestIrcBan_ValidationAndActiveChannel(t *testing.T) {
	cfg := mocktest.DefaultTestConfig()
	cfg.Server.Channel = "#default"
	cfg.Bot.Admins = []string{"owner!u@h"}

	badTargets := []string{"", "   ", "*", "???", "*!*@*", "*!*@*.*", "*!~*@*", "?*!*@*", "a b", "bad\ntarget",
		// Without a nick, servers store these as *!user@host.
		"*@*", "@*", "~*@*", "*@*.*", "?@*",
		// Without a host, servers store these as nick!user@*.
		"*!~*", "*!~", "*!~?", "*!*"}
	for _, target := range badTargets {
		t.Run("reject/"+target, func(t *testing.T) {
			chat := &banRecordingContext{
				MockChatContext: mocktest.NewMockContext().WithConfig(cfg).WithAdmin(true),
				target:          "#active",
			}
			chat.SetChannelUsers("#active", []core.ChannelUser{{Nick: "SOULSHACK", IsOp: true}})
			_, err := newIrcBanTool().Execute(core.WithChat(chat, chat), map[string]any{"target": target, "ban": true})
			if err == nil {
				t.Fatalf("expected irc__ban to reject %q, but it succeeded", target)
			}
			if len(chat.bans) != 0 {
				t.Fatalf("rejected ban target still issued Ban: %v", chat.bans)
			}
		})
	}

	t.Run("accept_nick_and_use_active_channel_with_folded_op_check", func(t *testing.T) {
		chat := &banRecordingContext{
			MockChatContext: mocktest.NewMockContext().WithConfig(cfg).WithAdmin(true),
			target:          "#active",
		}
		chat.SetBotNick("Soul[Bot]")
		chat.SetChannelUsers("#active", []core.ChannelUser{{Nick: "soul{bot}", IsOp: true}})
		chat.SetUser("troll", &core.UserInfo{Nick: "troll", Ident: "bad", Host: "evil.example"})

		res, err := newIrcBanTool().Execute(core.WithChat(chat, chat), map[string]any{"target": "troll", "ban": true})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res != "Banned *!bad@evil.example" {
			t.Fatalf("result = %q, want %q", res, "Banned *!bad@evil.example")
		}
		if len(chat.bans) != 1 || chat.bans[0][0] != "#active" || chat.bans[0][1] != "*!bad@evil.example" {
			t.Fatalf("unexpected bans: %v", chat.bans)
		}
	})
}

func TestIrcModeSetRejectsBroadBanMasks(t *testing.T) {
	cfg := mocktest.DefaultTestConfig()
	cfg.Bot.Admins = []string{"owner!u@h"}
	run := func(modes string) (*modeRecordingContext, error) {
		chat := &modeRecordingContext{MockChatContext: mocktest.NewMockContext().WithConfig(cfg).WithAdmin(true)}
		chat.ChannelUsers[cfg.Server.Channel] = []core.ChannelUser{{Nick: chat.GetBotNick(), IsOp: true}}
		_, err := newIrcModeSetTool().Execute(core.WithChat(chat, chat), map[string]any{"modes": modes})
		return chat, err
	}

	for _, modes := range []string{
		"+b *!*@*",
		"b *@*",
		"+mb *!*@*.*",
		"-o+b bob ~*@*",
		"+kb * *!~*",
		"-l+b *!*@*",
		"+lb 50 *!*@*",
		"-k+b *!*@*",
		"+bb *!*@evil.example *!*@*",
	} {
		chat, err := run(modes)
		if err == nil || len(chat.modes) != 0 {
			t.Errorf("mode_set %q: err=%v modes=%+v, want refusal with nothing sent", modes, err, chat.modes)
		}
	}
	for _, modes := range []string{
		"+b *!*@evil.example",
		"-b *!*@*",
		"-b+b *!*@* *!*@evil.example",
		"+kb * *!*@evil.example",
		"+lb 50 *!*@evil.example",
		"-k+b secret *!*@evil.example",
		"+b",
		"+m",
		"+o bob",
	} {
		chat, err := run(modes)
		if err != nil || len(chat.modes) != 1 {
			t.Errorf("mode_set %q: err=%v modes=%+v, want it sent", modes, err, chat.modes)
		}
	}

	// Custom ISUPPORT CHANMODES is respected when mapping flags to parameters.
	chat := &modeRecordingContext{MockChatContext: mocktest.NewMockContext().WithConfig(cfg).WithAdmin(true)}
	chat.ChannelUsers[cfg.Server.Channel] = []core.ChannelUser{{Nick: chat.GetBotNick(), IsOp: true}}
	chat.SetServerOption("CHANMODES", "b,k,z,m")
	if _, err := newIrcModeSetTool().Execute(core.WithChat(chat, chat), map[string]any{"modes": "+zb * *!*@evil.example"}); err != nil {
		t.Errorf("mode_set with ISUPPORT Type C +z failed: %v", err)
	}
	if _, err := newIrcModeSetTool().Execute(core.WithChat(chat, chat), map[string]any{"modes": "-z+b *!*@*"}); err == nil {
		t.Error("mode_set with ISUPPORT Type C -z+b *!*@* unexpectedly succeeded")
	}
}

// A tool running inside a turn receives *core.Turn, which must still expose the
// channel exactly as the server named it rather than the case-folded conversation key.
func TestActiveChannelSeesTargetThroughTurn(t *testing.T) {
	cfg := mocktest.DefaultTestConfig()
	cfg.Server.Channel = "#default"
	for _, channel := range []string{"#café", "#русскийканалы", "#Foo[x]"} {
		chat := &banRecordingContext{
			MockChatContext: mocktest.NewMockContext().WithConfig(cfg).WithAdmin(true),
			target:          channel,
		}
		turn := &core.Turn{ChatContextInterface: chat}
		if got := activeChannel(turn); got != channel {
			t.Errorf("activeChannel through Turn = %q, want %q", got, channel)
		}
	}
}
