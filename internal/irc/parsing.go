package irc

import (
	"strings"

	"pkdindustries/soulshack/internal/config"
)

// FoldNick normalizes an IRC nickname or channel name using the server's CASEMAPPING.
// It folds only what the server itself folds, byte for byte, so two names the server
// treats as distinct never share a key: "rfc1459" (also assumed when the server
// advertises nothing) folds A-Z and []\^, the strict variant folds A-Z and []\, and
// "ascii" or any mapping soulshack does not know folds A-Z alone. Under-folding an
// unknown mapping can split one name across two keys; over-folding would merge two
// users' conversations. Non-ASCII bytes are never altered.
func FoldNick(nick, caseMapping string) string {
	switch strings.ToLower(caseMapping) {
	case "", "rfc1459":
		return strings.Map(foldRFC1459, nick)
	case "rfc1459-strict", "strict-rfc1459":
		return strings.Map(foldRFC1459Strict, nick)
	default:
		return strings.Map(foldASCII, nick)
	}
}

func foldASCII(r rune) rune {
	if r >= 'A' && r <= 'Z' {
		return r + ('a' - 'A')
	}
	return r
}

func foldRFC1459Strict(r rune) rune {
	switch r {
	case '[':
		return '{'
	case ']':
		return '}'
	case '\\':
		return '|'
	}
	return foldASCII(r)
}

func foldRFC1459(r rune) rune {
	if r == '^' {
		return '~'
	}
	return foldRFC1459Strict(r)
}

// StripAddressed checks whether message starts with botNick (compared using
// FoldNick under caseMapping) followed by end-of-string or a separator
// (space, tab, ':', or ','). When addressed, it returns the remaining trimmed
// text after the nick/separator and true.
func StripAddressed(message, botNick, caseMapping string) (string, bool) {
	if botNick == "" || len(message) < len(botNick) {
		return "", false
	}
	if FoldNick(message[:len(botNick)], caseMapping) != FoldNick(botNick, caseMapping) {
		return "", false
	}
	if len(message) == len(botNick) {
		return "", true
	}
	next := message[len(botNick)]
	switch next {
	case ' ', '\t', ':', ',':
		return strings.TrimSpace(message[len(botNick)+1:]), true
	default:
		return "", false
	}
}

// CheckAddressed returns true if message starts with botNick (case-insensitive
// RFC1459 folding) followed by a separator or end of string.
func CheckAddressed(message, botNick string) bool {
	_, ok := StripAddressed(message, botNick, "rfc1459")
	return ok
}

// CheckAdmin matches a hostmask against case-insensitive admin masks.
// Only * and ? are wildcards, and neither crosses '!' or '@'.
// Fails closed: returns false when adminList is empty.
func CheckAdmin(hostmask string, adminList []string) bool {
	if len(adminList) == 0 {
		return false
	}
	if ValidateAdminMask(hostmask) != nil {
		return false
	}
	nick, user, host := splitHostmask(hostmask)
	for _, admin := range adminList {
		if ValidateAdminMask(admin) != nil {
			continue
		}
		aNick, aUser, aHost := splitHostmask(admin)
		if matchWildcard(aNick, nick) && matchWildcard(aUser, user) && matchWildcard(aHost, host) {
			return true
		}
	}
	return false
}

func splitHostmask(mask string) (nick, user, host string) {
	nick, rest, _ := strings.Cut(mask, "!")
	user, host, _ = strings.Cut(rest, "@")
	return nick, user, host
}

// matchWildcard performs case-insensitive glob matching where '*' matches zero
// or more runes and '?' matches any single rune. All other characters are literal.
func matchWildcard(pattern, value string) bool {
	p := []rune(strings.ToLower(pattern))
	v := []rune(strings.ToLower(value))

	pi, vi := 0, 0
	starIdx := -1
	matchIdx := 0

	for vi < len(v) {
		if pi < len(p) && (p[pi] == '?' || p[pi] == v[vi]) {
			pi++
			vi++
		} else if pi < len(p) && p[pi] == '*' {
			starIdx = pi
			matchIdx = vi
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			vi = matchIdx
		} else {
			return false
		}
	}

	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

// ValidateAdminMask accepts nick!user@host masks, wildcards and cloaks included.
func ValidateAdminMask(mask string) error {
	return config.ValidateAdminMask(mask)
}

// IsChannel reports whether target names a channel rather than a nick: it starts with
// a channel prefix (#, &, + or !) and holds none of the bytes a channel name can never
// contain. Unlike girc.IsValidChannel it applies no RFC length or ':' rule, since
// servers allow longer names (64 bytes on InspIRCd and Ergo, fewer characters still in
// multi-byte scripts) and treating those channels as private messages would answer
// every line said in them.
func IsChannel(target string) bool {
	if len(target) < 2 || strings.IndexByte("#&+!", target[0]) < 0 {
		return false
	}
	return !strings.ContainsAny(target, "\x00\x07\r\n ,")
}

// CheckPrivate returns true if target is not an IRC channel.
func CheckPrivate(target string) bool {
	return !IsChannel(target)
}
