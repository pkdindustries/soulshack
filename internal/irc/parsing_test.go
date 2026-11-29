package irc

import "testing"

func TestCheckAddressed(t *testing.T) {
	tests := []struct {
		name    string
		message string
		nick    string
		want    bool
	}{
		{"exact with colon", "bot: hello", "bot", true},
		{"exact with space", "bot hello", "bot", true},
		{"exact with comma", "bot, hello", "bot", true},
		{"colon no space", "bot:hi", "bot", true},
		{"comma no space", "bot,hi", "bot", true},
		{"colon command no space", "bot:/help", "bot", true},
		{"case insensitive", "Bot: hello", "bot", true},
		{"case insensitive no space", "BOT:hi", "bot", true},
		{"rfc1459 case folding", "soul{bot}: hi", "soul[bot]", true},
		{"nick prefix matches longer word", "botter hello", "bot", false},
		{"nick in middle", "hello bot", "bot", false},
		{"nick at end", "hello bot", "bot", false},
		{"empty message", "", "bot", false},
		{"empty nick", "bot: hello", "", false},
		{"just nick", "bot", "bot", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CheckAddressed(tt.message, tt.nick)
			if got != tt.want {
				t.Errorf("CheckAddressed(%q, %q) = %v, want %v", tt.message, tt.nick, got, tt.want)
			}
		})
	}
}

func TestStripAddressed(t *testing.T) {
	tests := []struct {
		name        string
		message     string
		nick        string
		caseMapping string
		wantRest    string
		wantOK      bool
	}{
		{"colon with space", "bot: hello world", "bot", "rfc1459", "hello world", true},
		{"colon without space", "bot:hi", "bot", "rfc1459", "hi", true},
		{"command without space", "Bot:/stats", "bot", "rfc1459", "/stats", true},
		{"comma without space", "bot,hey there", "bot", "rfc1459", "hey there", true},
		{"just nick", "bot", "bot", "rfc1459", "", true},
		{"nick with trailing colon", "bot:   ", "bot", "rfc1459", "", true},
		{"rfc1459 brackets match", "soul{bot}:ping", "soul[bot]", "rfc1459", "ping", true},
		{"ascii brackets distinct", "soul{bot}:ping", "soul[bot]", "ascii", "", false},
		{"prefix mismatch", "botter: hi", "bot", "rfc1459", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rest, ok := StripAddressed(tt.message, tt.nick, tt.caseMapping)
			if ok != tt.wantOK || rest != tt.wantRest {
				t.Errorf("StripAddressed(%q, %q, %q) = (%q, %v), want (%q, %v)",
					tt.message, tt.nick, tt.caseMapping, rest, ok, tt.wantRest, tt.wantOK)
			}
		})
	}
}

func TestCheckAdmin_EmptyListFailsClosed(t *testing.T) {
	if CheckAdmin("anyone!user@host.com", []string{}) {
		t.Error("CheckAdmin with empty list must fail closed (return false)")
	}
	if CheckAdmin("anyone!user@host.com", nil) {
		t.Error("CheckAdmin with nil list must fail closed (return false)")
	}
}

func TestCheckAdmin_ExactMatch(t *testing.T) {
	admins := []string{"admin!user@trusted.host"}

	tests := []struct {
		name     string
		hostmask string
		want     bool
	}{
		{"exact match", "admin!user@trusted.host", true},
		{"different nick", "other!user@trusted.host", false},
		{"different user", "admin!other@trusted.host", false},
		{"different host", "admin!user@other.host", false},
		{"partial match", "admin!user@trusted", false},
		{"empty hostmask", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CheckAdmin(tt.hostmask, admins)
			if got != tt.want {
				t.Errorf("CheckAdmin(%q, admins) = %v, want %v", tt.hostmask, got, tt.want)
			}
		})
	}
}

func TestCheckAdmin_MultipleAdmins(t *testing.T) {
	admins := []string{
		"admin1!user@host1.com",
		"admin2!user@host2.com",
		"admin3!user@host3.com",
	}

	tests := []struct {
		hostmask string
		want     bool
	}{
		{"admin1!user@host1.com", true},
		{"admin2!user@host2.com", true},
		{"admin3!user@host3.com", true},
		{"admin4!user@host4.com", false},
	}

	for _, tt := range tests {
		t.Run(tt.hostmask, func(t *testing.T) {
			got := CheckAdmin(tt.hostmask, admins)
			if got != tt.want {
				t.Errorf("CheckAdmin(%q) = %v, want %v", tt.hostmask, got, tt.want)
			}
		})
	}
}

func TestCheckPrivate(t *testing.T) {
	tests := []struct {
		target string
		want   bool
	}{
		{"#channel", false},
		{"#test", false},
		{"##double", false},
		{"&local", false},
		{"+modeless", false},
		{"!12345chan", false},
		{"#bad space", true},
		{"nickname", true},
		{"user123", true},
		{"", true},
	}

	for _, tt := range tests {
		t.Run(tt.target, func(t *testing.T) {
			got := CheckPrivate(tt.target)
			if got != tt.want {
				t.Errorf("CheckPrivate(%q) = %v, want %v", tt.target, got, tt.want)
			}
		})
	}
}

func TestCheckAdmin_Wildcards(t *testing.T) {
	for _, tt := range []struct {
		name, mask, source string
		want               bool
	}{
		{"wildcard nick and ident", "*!*@trusted.example", "alex!~alex@trusted.example", true},
		{"wildcard host", "alex!*@*", "alex!~alex@user/alex", true},
		{"subdomain", "*!*@*.trusted.example", "alex!user@a.trusted.example", true},
		{"wrong host", "*!*@trusted.example", "alex!user@evil.example", false},
		{"suffix attack", "*!*@trusted.example", "alex!user@trusted.example.evil", false},
		{"case insensitive", "Alex!User@TRUSTED.example", "alex!user@trusted.example", true},
		{"single character", "alex?!*@*", "alex1!user@host", true},
		{"single character required", "alex?!*@*", "alex!user@host", false},
		{"single character only", "alex?!*@*", "alex12!user@host", false},
		{"literal brackets", "[alex]!*@*", "[alex]!user@host", true},
		{"brackets are not a character class", "[alex]!*@*", "a!user@host", false},
		{"literal dot", "*!*@trusted.example", "alex!user@trustedXexample", false},
		{"repeated wildcard does not overlap", "a*a!*@*", "a!user@host", false},
		{"many wildcards linear time", "a*a*a*a*a*a*b!*@*", "aaaaaaaaaaaaaaaaaaaaaa!user@host", false},
		{"literal cloak", "*!*@user/alex", "alex!~alex@user/alex", true},
		{"IPv6", "*!*@2001:db8::*", "alex!user@2001:db8::123", true},
		{"missing identity", "*!*@*", "server.example", false},
		{"empty identity component", "*!*@*", "alex!@host", false},
		{"invalid configured mask", "*", "alex!user@host", false},
		{"empty configured mask", "", "alex!user@host", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := CheckAdmin(tt.source, []string{tt.mask}); got != tt.want {
				t.Fatalf("CheckAdmin(%q, %q) = %v, want %v", tt.source, tt.mask, got, tt.want)
			}
		})
	}
}

func TestValidateAdminMask(t *testing.T) {
	for _, mask := range []string{"alex!*@*", "*!*@*.trusted.example", "alex?!~*@user/alex", "[alex]!user@host", "*!*@2001:db8::*"} {
		if err := ValidateAdminMask(mask); err != nil {
			t.Errorf("valid mask %q: %v", mask, err)
		}
	}
	for _, mask := range []string{"", "*", "alex@host", "alex!user", "!user@host", "alex!@host", "alex!user@", "alex@user!host", "alex!!user@host", "alex!user@@host", "alex!user@host\n", "alex!user@bad host"} {
		if err := ValidateAdminMask(mask); err == nil {
			t.Errorf("accepted invalid mask %q", mask)
		}
	}
}
