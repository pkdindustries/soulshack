package irc

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools"

	"pkdindustries/soulshack/internal/core"
)

func GetIRCContext(ctx context.Context) (ChatContextInterface, error) {
	if chatCtx, ok := core.ChatFromContext(ctx); ok {
		return chatCtx, nil
	}
	return nil, fmt.Errorf("no IRC context available")
}

// targetProvider is implemented by ChatContext to expose the originating channel or PM nick.
type targetProvider interface {
	GetTarget() string
}

// activeChannel returns the channel targeted by the current turn when it originated in a
// channel, falling back to the configured default channel for PMs or mocks without GetTarget.
func activeChannel(ctx ChatContextInterface) string {
	if tp, ok := ctx.(targetProvider); ok {
		if target := tp.GetTarget(); IsChannel(target) {
			return target
		}
	}
	cfg := ctx.GetConfig()
	if !ctx.IsPrivate() {
		if key := ctx.GetConversationKey(); IsChannel(key) {
			if cfg != nil && cfg.Server != nil && strings.EqualFold(key, cfg.Server.Channel) {
				return cfg.Server.Channel
			}
			return key
		}
	}
	if cfg != nil && cfg.Server != nil {
		return cfg.Server.Channel
	}
	return ""
}

func serverCaseMapping(ctx ChatContextInterface) string {
	if cm, ok := ctx.GetServerOption("CASEMAPPING"); ok {
		return cm
	}
	return "rfc1459"
}

func isBotOpped(ctx ChatContextInterface, channel string) bool {
	if channel == "" {
		return false
	}
	botNick := ctx.GetBotNick()
	if botNick == "" {
		return false
	}

	users := ctx.GetChannelUsers(channel)
	if users == nil {
		return false
	}

	caseMapping := serverCaseMapping(ctx)
	foldedBot := FoldNick(botNick, caseMapping)
	for _, user := range users {
		if FoldNick(user.Nick, caseMapping) == foldedBot {
			return user.IsOp
		}
	}
	return false
}

func isChannelMember(ctx ChatContextInterface, channel, nick string) bool {
	if channel == "" || nick == "" {
		return false
	}
	users := ctx.GetChannelUsers(channel)
	if len(users) == 0 {
		return false
	}
	caseMapping := serverCaseMapping(ctx)
	foldedNick := FoldNick(nick, caseMapping)
	for _, user := range users {
		if FoldNick(user.Nick, caseMapping) == foldedNick {
			return true
		}
	}
	return false
}

// canQueryChannelState ensures arbitrary PM callers who are neither admins nor verified
// members of channel cannot query channel rosters, modes, or cached channel hostmasks.
func canQueryChannelState(ctx ChatContextInterface, channel string) bool {
	if !ctx.IsPrivate() {
		return true
	}
	if ctx.IsAdmin() {
		return true
	}
	return isChannelMember(ctx, channel, ctx.GetSource())
}

// validateAdminOp validates admin permissions and bot op status in the active channel.
// Returns (ctx, channel, "", nil) on success, (nil, "", denial-msg, nil) on policy denial,
// or (nil, "", "", err) on context/lookup error.
func validateAdminOp(ctx context.Context) (ChatContextInterface, string, string, error) {
	chatCtx, err := GetIRCContext(ctx)
	if err != nil {
		return nil, "", "", err
	}
	if err := ctx.Err(); err != nil {
		return nil, "", "", err
	}
	if len(chatCtx.GetConfig().Bot.Admins) == 0 || !chatCtx.IsAdmin() {
		return nil, "", "You are not authorized to use this tool", nil
	}
	channel := activeChannel(chatCtx)
	if !isBotOpped(chatCtx, channel) {
		return nil, "", "Bot does not have operator status in the channel", nil
	}
	return chatCtx, channel, "", nil
}

func validateContext(ctx context.Context) (ChatContextInterface, error) {
	chatCtx, err := GetIRCContext(ctx)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return chatCtx, nil
}

// validateBanTarget rejects empty targets, control/whitespace characters, and overly broad
// wildcard-only masks (such as "*", "*!*@*", "*!*@*.*", or "?*!*@*").
func validateBanTarget(target string) error {
	if target == "" {
		return fmt.Errorf("ban target cannot be empty")
	}
	if strings.IndexFunc(target, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return fmt.Errorf("ban target cannot contain whitespace or control characters")
	}
	if isOverlyBroadBanMask(target) {
		return fmt.Errorf("ban target %q is overly broad", target)
	}
	return nil
}

func isOverlyBroadBanMask(mask string) bool {
	if strings.ContainsAny(mask, "!@") {
		nick, rest, hasBang := strings.Cut(mask, "!")
		if !hasBang {
			// user@host without a nick: servers store it as *!user@host.
			user, host, _ := strings.Cut(mask, "@")
			return !hasSpecificMaskChars(strings.TrimPrefix(user, "~"), false) && !hasSpecificMaskChars(host, true)
		}
		user, host, hasAt := strings.Cut(rest, "@")
		if !hasAt {
			// nick!user without a host: servers store it as nick!user@*.
			return !hasSpecificMaskChars(nick, false) && !hasSpecificMaskChars(strings.TrimPrefix(rest, "~"), false)
		}
		if hasSpecificMaskChars(nick, false) {
			return false
		}
		if hasSpecificMaskChars(strings.TrimPrefix(user, "~"), false) {
			return false
		}
		if hasSpecificMaskChars(host, true) {
			return false
		}
		return true
	}
	return !hasSpecificMaskChars(mask, false)
}

// modeTakesParam reports whether a channel mode flag consumes a parameter when added or removed,
// consulting ISUPPORT PREFIX/CHANMODES when available and falling back to standard IRC mode arities.
func modeTakesParam(ctx ChatContextInterface, flag rune, adding bool) bool {
	if ctx != nil {
		if prefix, ok := ctx.GetServerOption("PREFIX"); ok {
			if modes, _, ok := strings.Cut(strings.TrimPrefix(prefix, "("), ")"); ok && strings.ContainsRune(modes, flag) {
				return true
			}
		}
		if chanmodes, ok := ctx.GetServerOption("CHANMODES"); ok {
			groups := strings.Split(chanmodes, ",")
			if len(groups) > 0 && strings.ContainsRune(groups[0], flag) {
				return true
			}
			if len(groups) > 1 && strings.ContainsRune(groups[1], flag) {
				return true
			}
			if len(groups) > 2 && strings.ContainsRune(groups[2], flag) {
				return adding
			}
			if len(groups) > 3 && strings.ContainsRune(groups[3], flag) {
				return false
			}
		}
	}
	switch flag {
	case 'b', 'e', 'I', 'q', 'k', 'o', 'v', 'h', 'a':
		return true
	case 'l', 'j', 'f', 'F', 'L':
		return adding
	default:
		return false
	}
}

// addedBanParams maps MODE flags to their positional parameters and returns only the
// parameters that belong to an added ban (+b; a missing sign means '+').
func addedBanParams(ctx ChatContextInterface, flags string, params []string) []string {
	type modeChange struct {
		flag   rune
		adding bool
	}
	var paramFlags []modeChange
	adding := true
	for _, r := range flags {
		switch r {
		case '+':
			adding = true
		case '-':
			adding = false
		default:
			if modeTakesParam(ctx, r, adding) {
				paramFlags = append(paramFlags, modeChange{flag: r, adding: adding})
			}
		}
	}

	var banParams []string
	paramIdx := 0
	for i, mc := range paramFlags {
		remainingNeeded := len(paramFlags) - i
		remainingParams := len(params) - paramIdx
		if remainingParams <= 0 {
			break
		}
		// Some servers allow -k without supplying the old key; when fewer params than
		// flags were provided, don't let -k swallow a subsequent +b parameter.
		if mc.flag == 'k' && !mc.adding && remainingParams < remainingNeeded {
			continue
		}
		if mc.flag == 'b' && mc.adding {
			banParams = append(banParams, params[paramIdx])
		}
		paramIdx++
	}
	return banParams
}

func hasSpecificMaskChars(part string, isHost bool) bool {
	for _, r := range part {
		switch r {
		case '*', '?':
			continue
		case '.', ':':
			if isHost {
				continue
			}
			return true
		default:
			return true
		}
	}
	return false
}

// ircTool flags tools that act on the channel; those are withheld from child
// agents. Kept beside the definitions so new tools can't skip the flag.
type ircTool struct {
	new  func() tools.Tool
	acts bool
}

var ircTools = map[string]ircTool{
	"irc__op":         {newIrcOpTool, true},
	"irc__kick":       {newIrcKickTool, true},
	"irc__ban":        {newIrcBanTool, true},
	"irc__topic":      {newIrcTopicTool, true},
	"irc__action":     {newIrcActionTool, true},
	"irc__mode_set":   {newIrcModeSetTool, true},
	"irc__invite":     {newIrcInviteTool, true},
	"irc__mode_query": {newIrcModeQueryTool, false},
	"irc__names":      {newIrcNamesTool, false},
	"irc__whois":      {newIrcWhoisTool, false},
}

// ChannelWriteTools returns the names of channel-acting IRC tools, sorted.
func ChannelWriteTools() []string {
	names := make([]string, 0, len(ircTools))
	for name, tool := range ircTools {
		if tool.acts {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// channelWriteTool tags channel-acting IRC tools via core.ChannelWriteTool so
// downstream packages (such as internal/llm) can filter them without importing internal/irc.
type channelWriteTool struct {
	tools.Tool
}

func (channelWriteTool) WritesChannel() bool { return true }

var _ core.ChannelWriteTool = channelWriteTool{}

// RegisterIRCTools registers IRC tool factories with polly's registry (opt-in via --tool).
func RegisterIRCTools(registry *tools.ToolRegistry) {
	for name, tool := range ircTools {
		factory := tool.new
		if tool.acts {
			base := factory
			factory = func() tools.Tool {
				return channelWriteTool{Tool: base()}
			}
		}
		registry.RegisterNative(name, factory)
	}
}

// adminOpToolNote tells the model that authorization is enforced in Go by validateAdminOp
// so it does not refuse admin requests after failing to see @ op status in whois/names.
const adminOpToolNote = " Bot admin authorization (against the requester's IRC hostmask, independent of channel op status) and bot op status are enforced by the tool itself; call it directly on explicit requests and report any denial it returns rather than trying to verify authorization yourself."

func newIrcOpTool() tools.Tool {
	return &tools.Func{
		Name: "irc__op",
		Desc: "Grant or revoke IRC operator status for one or more users." + adminOpToolNote,
		Params: schema.Params{
			"users": schema.Strings("List of user nicknames to op/deop"),
			"grant": schema.Bool("true to grant op, false to revoke"),
		},
		Required: []string{"users", "grant"},
		Run: func(ctx context.Context, args tools.Args) (string, error) {
			chatCtx, channel, msg, err := validateAdminOp(ctx)
			if err != nil || msg != "" {
				return msg, err
			}
			users := args.StringSlice("users")
			if len(users) == 0 {
				return "", fmt.Errorf("users must be a non-empty array of strings")
			}

			mode := "-o"
			if args.Bool("grant") {
				mode = "+o"
			}

			for _, nick := range users {
				if err := ctx.Err(); err != nil {
					return "", err
				}
				chatCtx.SetMode(channel, mode, nick)
			}

			usersStr := strings.Join(users, ", ")
			chatCtx.GetLogger().Info("irc_op", "mode", mode, "users", usersStr, "channel", channel)
			return fmt.Sprintf("Set mode %s for %s", mode, usersStr), nil
		},
	}
}

func newIrcKickTool() tools.Tool {
	return &tools.Func{
		Name: "irc__kick",
		Desc: "Kick one or more users from the IRC channel." + adminOpToolNote,
		Params: schema.Params{
			"users":  schema.Strings("List of user nicknames to kick"),
			"reason": schema.S("The reason for kicking"),
		},
		Required: []string{"users", "reason"},
		Run: func(ctx context.Context, args tools.Args) (string, error) {
			chatCtx, channel, msg, err := validateAdminOp(ctx)
			if err != nil || msg != "" {
				return msg, err
			}

			users := args.StringSlice("users")
			if len(users) == 0 {
				return "", fmt.Errorf("users must be a non-empty array of strings")
			}
			reason := args.String("reason")

			for _, nick := range users {
				if err := ctx.Err(); err != nil {
					return "", err
				}
				chatCtx.Kick(channel, nick, reason)
			}

			usersStr := strings.Join(users, ", ")
			chatCtx.GetLogger().Info("irc_kick", "users", usersStr, "channel", channel, "reason", reason)
			return fmt.Sprintf("Kicked %s: %s", usersStr, reason), nil
		},
	}
}

func newIrcBanTool() tools.Tool {
	return &tools.Func{
		Name: "irc__ban",
		Desc: "Ban or unban a user from the IRC channel." + adminOpToolNote,
		Params: schema.Params{
			"target": schema.S("The nick or hostmask to ban/unban"),
			"ban":    schema.Bool("true to ban, false to unban"),
		},
		Required: []string{"target", "ban"},
		Run: func(ctx context.Context, args tools.Args) (string, error) {
			chatCtx, channel, msg, err := validateAdminOp(ctx)
			if err != nil || msg != "" {
				return msg, err
			}

			target := strings.TrimSpace(args.String("target"))
			if err := validateBanTarget(target); err != nil {
				return "", err
			}
			ban := args.Bool("ban")

			action := "Unbanned"
			if ban {
				action = "Banned"
			}

			// If target doesn't contain wildcards or !/@, assume it's a nick and convert to hostmask.
			// Prefer *!ident@host (specific) over *!*@host (banning everyone on the host).
			banMask := target
			if !strings.ContainsAny(target, "!@*?") {
				if user := chatCtx.GetUser(target); user != nil && user.Ident != "" && user.Host != "" {
					banMask = fmt.Sprintf("*!%s@%s", user.Ident, user.Host)
					chatCtx.GetLogger().Info("irc_ban_lookup", "target", target, "ident", user.Ident, "host", user.Host, "ban_mask", banMask, "found", true)
				} else {
					banMask = target + "!*@*"
					chatCtx.GetLogger().Info("irc_ban_lookup", "target", target, "ban_mask", banMask, "found", false)
				}
			}

			if err := validateBanTarget(banMask); err != nil {
				return "", err
			}

			if ban {
				chatCtx.Ban(channel, banMask)
			} else {
				chatCtx.Unban(channel, banMask)
			}

			chatCtx.GetLogger().Info("irc_ban", "action", action, "ban_mask", banMask, "channel", channel)
			return fmt.Sprintf("%s %s", action, banMask), nil
		},
	}
}

func newIrcTopicTool() tools.Tool {
	return &tools.Func{
		Name: "irc__topic",
		Desc: "Set the IRC channel topic." + adminOpToolNote,
		Params: schema.Params{
			"topic": schema.S("The new topic for the channel"),
		},
		Required: []string{"topic"},
		Run: func(ctx context.Context, args tools.Args) (string, error) {
			chatCtx, channel, msg, err := validateAdminOp(ctx)
			if err != nil || msg != "" {
				return msg, err
			}

			topic := args.String("topic")
			chatCtx.Topic(channel, topic)

			chatCtx.GetLogger().Info("irc_topic", "channel", channel, "topic", topic)
			return fmt.Sprintf("Set topic: %s", topic), nil
		},
	}
}

func newIrcActionTool() tools.Tool {
	return &tools.Func{
		Name: "irc__action",
		Desc: "Send an action message to the current IRC conversation",
		Params: schema.Params{
			"message": schema.S("The action message to send"),
		},
		Required: []string{"message"},
		Run: func(ctx context.Context, args tools.Args) (string, error) {
			chatCtx, err := validateContext(ctx)
			if err != nil {
				return "", err
			}

			message := args.String("message")
			if strings.TrimSpace(message) == "" {
				return "", fmt.Errorf("action message cannot be empty")
			}

			// Always target the originating conversation (channel or PM), never a hardcoded channel.
			chatCtx.ReplyAction(message)

			chatCtx.GetLogger().Info("irc_action", "message", message, "private", chatCtx.IsPrivate())
			return fmt.Sprintf("* %s", message), nil
		},
	}
}

func newIrcModeSetTool() tools.Tool {
	return &tools.Func{
		Name: "irc__mode_set",
		Desc: "Set or unset channel-wide modes like +m (moderated), +t (topic protection), +n (no external messages), +i (invite only), +k (channel key), +l (user limit)." + adminOpToolNote,
		Params: schema.Params{
			"modes": schema.S("The mode string to set, e.g., '+m', '-t', '+mnt', '+k password', '+l 50'"),
		},
		Required: []string{"modes"},
		Run: func(ctx context.Context, args tools.Args) (string, error) {
			chatCtx, channel, msg, err := validateAdminOp(ctx)
			if err != nil || msg != "" {
				return msg, err
			}

			modes := args.String("modes")
			parts := strings.Fields(modes)
			if len(parts) == 0 {
				return "", fmt.Errorf("modes string cannot be empty")
			}

			modeFlags := parts[0]
			modeParams := parts[1:]

			// irc__ban's guard must not be bypassable by setting +b here instead.
			for _, param := range addedBanParams(chatCtx, modeFlags, modeParams) {
				if isOverlyBroadBanMask(param) {
					return "", fmt.Errorf("ban target %q is overly broad", param)
				}
			}

			if len(modeParams) > 0 {
				chatCtx.SetMode(channel, modeFlags, modeParams...)
			} else {
				chatCtx.SetMode(channel, modeFlags)
			}

			chatCtx.GetLogger().Info("irc_mode_set", "modes", modes, "channel", channel)
			return fmt.Sprintf("Set channel mode %s on %s", modes, channel), nil
		},
	}
}

func newIrcModeQueryTool() tools.Tool {
	return &tools.Func{
		Name:   "irc__mode_query",
		Desc:   "Query the current channel modes (uses cached state, instant response)",
		Params: schema.Params{},
		Run: func(ctx context.Context, args tools.Args) (string, error) {
			chatCtx, err := validateContext(ctx)
			if err != nil {
				return "", err
			}

			channel := activeChannel(chatCtx)
			if !canQueryChannelState(chatCtx, channel) {
				return "You are not authorized to query channel modes from a private message", nil
			}

			ch := chatCtx.GetChannel(channel)
			if ch == nil {
				return fmt.Sprintf("Channel %s not found in state (not joined yet?)", channel), nil
			}

			modeStr := ch.Modes
			if modeStr == "" {
				return fmt.Sprintf("Channel %s has no modes set", channel), nil
			}

			chatCtx.GetLogger().Info("irc_mode_query", "channel", channel, "modes", modeStr)
			return fmt.Sprintf("Channel %s modes: %s", channel, modeStr), nil
		},
	}
}

func newIrcInviteTool() tools.Tool {
	return &tools.Func{
		Name: "irc__invite",
		Desc: "Invite one or more users to the IRC channel." + adminOpToolNote,
		Params: schema.Params{
			"users": schema.Strings("List of user nicknames to invite"),
		},
		Required: []string{"users"},
		Run: func(ctx context.Context, args tools.Args) (string, error) {
			chatCtx, channel, msg, err := validateAdminOp(ctx)
			if err != nil || msg != "" {
				return msg, err
			}

			users := args.StringSlice("users")
			if len(users) == 0 {
				return "", fmt.Errorf("users must be a non-empty array of strings")
			}

			for _, user := range users {
				if err := ctx.Err(); err != nil {
					return "", err
				}
				chatCtx.Invite(channel, user)
			}

			usersStr := strings.Join(users, ", ")
			chatCtx.GetLogger().Info("irc_invite", "users", usersStr, "channel", channel)
			return fmt.Sprintf("Invited %s to %s", usersStr, channel), nil
		},
	}
}

func newIrcNamesTool() tools.Tool {
	return &tools.Func{
		Name:   "irc__names",
		Desc:   "List all users currently in the IRC channel (uses cached state, instant response)",
		Params: schema.Params{},
		Run: func(ctx context.Context, args tools.Args) (string, error) {
			chatCtx, err := validateContext(ctx)
			if err != nil {
				return "", err
			}

			channel := activeChannel(chatCtx)
			if !canQueryChannelState(chatCtx, channel) {
				return "You are not authorized to query the channel user list from a private message", nil
			}

			users := chatCtx.GetChannelUsers(channel)
			if users == nil {
				return fmt.Sprintf("Channel %s not found in state (not joined yet?)", channel), nil
			}
			if len(users) == 0 {
				return fmt.Sprintf("No users found in %s", channel), nil
			}

			nicks := make([]string, 0, len(users))
			for _, user := range users {
				prefix := ""
				if user.IsOp {
					prefix = "@"
				} else if user.IsVoice {
					prefix = "+"
				}
				nicks = append(nicks, prefix+user.Nick)
			}

			nicksStr := strings.Join(nicks, ", ")
			chatCtx.GetLogger().Info("irc_names", "channel", channel, "count", len(users), "nicks", nicksStr)
			return fmt.Sprintf("Users in %s (%d): %s", channel, len(users), nicksStr), nil
		},
	}
}

func newIrcWhoisTool() tools.Tool {
	return &tools.Func{
		Name: "irc__whois",
		Desc: "Get detailed information about a user (uses cached state, instant response)",
		Params: schema.Params{
			"nick": schema.S("The nickname to look up"),
		},
		Required: []string{"nick"},
		Run: func(ctx context.Context, args tools.Args) (string, error) {
			chatCtx, err := validateContext(ctx)
			if err != nil {
				return "", err
			}

			channel := activeChannel(chatCtx)
			if !canQueryChannelState(chatCtx, channel) {
				return "You are not authorized to query user information from a private message", nil
			}

			nick := args.String("nick")
			user := chatCtx.GetUser(nick)
			if user == nil {
				return fmt.Sprintf("User %s not found in cached state", nick), nil
			}

			var info strings.Builder
			fmt.Fprintf(&info, "User: %s\n", user.Nick)
			fmt.Fprintf(&info, "Hostmask: %s!%s@%s\n", user.Nick, user.Ident, user.Host)
			if user.RealName != "" {
				fmt.Fprintf(&info, "Real name: %s\n", user.RealName)
			}
			if user.Account != "" {
				fmt.Fprintf(&info, "Account: %s (authenticated)\n", user.Account)
			}
			if user.Away != "" {
				fmt.Fprintf(&info, "Away: %s\n", user.Away)
			}
			if len(user.Channels) > 0 {
				fmt.Fprintf(&info, "Channels (%d): %s\n", len(user.Channels), strings.Join(user.Channels, ", "))
			}

			chatCtx.GetLogger().Info("irc_whois", "nick", nick)
			return strings.TrimSpace(info.String()), nil
		},
	}
}
