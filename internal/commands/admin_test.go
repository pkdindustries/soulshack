package commands

import (
	"strings"
	"testing"

	"pkdindustries/soulshack/internal/config"
	mocktest "pkdindustries/soulshack/internal/testutil"
)

func TestAdminCommand_CaseInsensitiveAndProtectLastAdmin(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Bot.Admins = []string{"Alice!user@Trusted.Example"}
	})
	cmd := &AdminCommand{}

	// Case-insensitive duplicate detection on add.
	ctx := mocktest.NewMockContext().WithSystem(sys).WithAdmin(true).WithArgs("/admins", "add", "alice!USER@trusted.example")
	cmd.Execute(ctx)
	if !strings.Contains(ctx.LastReply(), "Already an admin") {
		t.Fatalf("duplicate add reply = %q, want Already an admin", ctx.LastReply())
	}
	if len(sys.GetConfig().Bot.Admins) != 1 {
		t.Fatalf("duplicate admin was added: %v", sys.GetConfig().Bot.Admins)
	}

	// Forbid removing the last remaining admin (even case-insensitively).
	ctx = mocktest.NewMockContext().WithSystem(sys).WithAdmin(true).WithArgs("/admins", "remove", "alice!user@trusted.example")
	cmd.Execute(ctx)
	if !strings.Contains(ctx.LastReply(), "last remaining admin") {
		t.Fatalf("remove last admin reply = %q, want last remaining admin error", ctx.LastReply())
	}
	if len(sys.GetConfig().Bot.Admins) != 1 {
		t.Fatalf("last remaining admin was removed: %v", sys.GetConfig().Bot.Admins)
	}

	// Add a second admin, then remove the first case-insensitively.
	ctx = mocktest.NewMockContext().WithSystem(sys).WithAdmin(true).WithArgs("/admins", "add", "bob!*@trusted.example")
	cmd.Execute(ctx)
	if !strings.Contains(ctx.LastReply(), "Added admin") {
		t.Fatalf("add second admin reply = %q", ctx.LastReply())
	}

	ctx = mocktest.NewMockContext().WithSystem(sys).WithAdmin(true).WithArgs("/admins", "remove", "ALICE!USER@TRUSTED.EXAMPLE")
	cmd.Execute(ctx)
	if !strings.Contains(ctx.LastReply(), "Removed admin") {
		t.Fatalf("case-insensitive remove reply = %q", ctx.LastReply())
	}
	admins := sys.GetConfig().Bot.Admins
	if len(admins) != 1 || admins[0] != "bob!*@trusted.example" {
		t.Fatalf("admins after remove = %v, want [bob!*@trusted.example]", admins)
	}
}
