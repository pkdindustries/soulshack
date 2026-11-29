package irc

import (
	"strings"

	"github.com/lrstanley/girc"

	"pkdindustries/soulshack/internal/config"
)

// FoldNick normalizes an IRC nickname using the server's CASEMAPPING.
func FoldNick(nick, caseMapping string) string {
	switch caseMapping {
	case "ascii":
		return strings.ToLower(nick)
	case "rfc1459-strict", "strict-rfc1459":
		return strings.NewReplacer("[", "{", "]", "}", "\\", "|").Replace(strings.ToLower(nick))
	default:
		return girc.ToRFC1459(nick)
	}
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

// CheckPrivate returns true if target is not a valid IRC channel.
func CheckPrivate(target string) bool {
	return !girc.IsValidChannel(target)
}
