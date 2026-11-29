package commands

import (
	"bytes"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/core"
	"pkdindustries/soulshack/internal/llm"
	mocktest "pkdindustries/soulshack/internal/testutil"
)

func TestSetCommand_Name(t *testing.T) {
	cmd := &SetCommand{}
	if cmd.Name() != "/set" {
		t.Errorf("expected /set, got %s", cmd.Name())
	}
}

func TestSetCommand_AdminOnly(t *testing.T) {
	cmd := &SetCommand{}
	if !cmd.AdminOnly() {
		t.Error("expected SetCommand to be admin-only")
	}
}

func TestSetCommand_MissingArgs(t *testing.T) {
	ctx := mocktest.NewMockContext().
		WithAdmin(true).
		WithArgs("/set")

	cmd := &SetCommand{}
	cmd.Execute(ctx.Turn())

	if ctx.ReplyCount() != 1 {
		t.Fatalf("expected 1 reply, got %d", ctx.ReplyCount())
	}
	if !strings.Contains(ctx.LastReply(), "Usage:") {
		t.Errorf("expected usage message, got: %s", ctx.LastReply())
	}
}

func TestSetCommand_MissingValue(t *testing.T) {
	ctx := mocktest.NewMockContext().
		WithAdmin(true).
		WithArgs("/set", "model")

	cmd := &SetCommand{}
	cmd.Execute(ctx.Turn())

	if ctx.ReplyCount() != 1 {
		t.Fatalf("expected 1 reply, got %d", ctx.ReplyCount())
	}
	if !strings.Contains(ctx.LastReply(), "Usage:") {
		t.Errorf("expected usage message, got: %s", ctx.LastReply())
	}
}

func TestSetCommand_UnknownKey(t *testing.T) {
	ctx := mocktest.NewMockContext().
		WithAdmin(true).
		WithArgs("/set", "unknownkey", "somevalue")

	cmd := &SetCommand{}
	cmd.Execute(ctx.Turn())

	if ctx.ReplyCount() != 1 {
		t.Fatalf("expected 1 reply, got %d", ctx.ReplyCount())
	}
	if !strings.Contains(ctx.LastReply(), "Unknown key") {
		t.Errorf("expected unknown key error, got: %s", ctx.LastReply())
	}
}

func TestSetCommand_SetModel(t *testing.T) {
	mockSys := mocktest.NewMockSystem(t)
	ctx := mocktest.NewTurnContext(t, mockSys, "test").
		WithAdmin(true).
		WithArgs("/set", "model", "gpt-4")

	cmd := &SetCommand{}
	cmd.Execute(ctx.Turn())

	if ctx.ReplyCount() != 1 {
		t.Fatalf("expected 1 reply, got %d", ctx.ReplyCount())
	}
	if !strings.Contains(ctx.LastReply(), "model set to:") {
		t.Errorf("expected confirmation, got: %s", ctx.LastReply())
	}
	if ctx.GetConfig().Model.Model != "gpt-4" {
		t.Errorf("expected model to be gpt-4, got: %s", ctx.GetConfig().Model.Model)
	}
}

func TestSetCommand_SetPrompt(t *testing.T) {
	mockSys := mocktest.NewMockSystem(t)
	ctx := mocktest.NewTurnContext(t, mockSys, "test").
		WithAdmin(true).
		WithArgs("/set", "prompt", "You", "are", "helpful")

	cmd := &SetCommand{}
	cmd.Execute(ctx.Turn())

	if ctx.ReplyCount() != 1 {
		t.Fatalf("expected 1 reply, got %d", ctx.ReplyCount())
	}
	// Prompt should be joined with spaces
	expected := "You are helpful"
	if ctx.GetConfig().Bot.Prompt != expected {
		t.Errorf("expected prompt %q, got: %q", expected, ctx.GetConfig().Bot.Prompt)
	}
}

func TestSetCommand_SetAddressed(t *testing.T) {
	mockSys := mocktest.NewMockSystem(t)
	ctx := mocktest.NewTurnContext(t, mockSys, "test").
		WithAdmin(true).
		WithArgs("/set", "addressed", "false")

	cmd := &SetCommand{}
	cmd.Execute(ctx.Turn())

	if ctx.ReplyCount() != 1 {
		t.Fatalf("expected 1 reply, got %d", ctx.ReplyCount())
	}
	if ctx.GetConfig().Bot.Addressed != false {
		t.Error("expected addressed to be false")
	}
}

func TestSetCommand_InvalidBoolValue(t *testing.T) {
	mockSys := mocktest.NewMockSystem(t)
	ctx := mocktest.NewTurnContext(t, mockSys, "test").
		WithAdmin(true).
		WithArgs("/set", "addressed", "notabool")

	cmd := &SetCommand{}
	cmd.Execute(ctx.Turn())

	if ctx.ReplyCount() != 1 {
		t.Fatalf("expected 1 reply, got %d", ctx.ReplyCount())
	}
	if !strings.Contains(ctx.LastReply(), "invalid") {
		t.Errorf("expected invalid value error, got: %s", ctx.LastReply())
	}
}

func TestSetCommand_SetMaxTokens(t *testing.T) {
	mockSys := mocktest.NewMockSystem(t)
	ctx := mocktest.NewTurnContext(t, mockSys, "test").
		WithAdmin(true).
		WithArgs("/set", "maxtokens", "2048")

	cmd := &SetCommand{}
	cmd.Execute(ctx.Turn())

	if ctx.ReplyCount() != 1 {
		t.Fatalf("expected 1 reply, got %d", ctx.ReplyCount())
	}
	if ctx.GetConfig().Model.MaxTokens != 2048 {
		t.Errorf("expected maxtokens to be 2048, got: %d", ctx.GetConfig().Model.MaxTokens)
	}
}

func TestSetCommand_InvalidIntValue(t *testing.T) {
	mockSys := mocktest.NewMockSystem(t)
	ctx := mocktest.NewTurnContext(t, mockSys, "test").
		WithAdmin(true).
		WithArgs("/set", "maxtokens", "notanint")

	cmd := &SetCommand{}
	cmd.Execute(ctx.Turn())

	if ctx.ReplyCount() != 1 {
		t.Fatalf("expected 1 reply, got %d", ctx.ReplyCount())
	}
	if !strings.Contains(ctx.LastReply(), "invalid") {
		t.Errorf("expected invalid value error, got: %s", ctx.LastReply())
	}
}

func TestSetCommand_InvalidDuration(t *testing.T) {
	tests := []struct {
		name  string
		value string
	}{
		{"no unit", "10"},
		{"invalid format", "abc"},
		{"spaces", "10 m"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockSys := mocktest.NewMockSystem(t)
			ctx := mocktest.NewTurnContext(t, mockSys, "test").
				WithAdmin(true).
				WithArgs("/set", "sessionduration", tt.value)

			cmd := &SetCommand{}
			cmd.Execute(ctx.Turn())

			if ctx.ReplyCount() != 1 {
				t.Fatalf("expected 1 reply, got %d", ctx.ReplyCount())
			}
			if !strings.Contains(ctx.LastReply(), "invalid") {
				t.Errorf("expected invalid duration error for %q, got: %s", tt.value, ctx.LastReply())
			}
		})
	}
}

func TestSetCommand_TopPBounds(t *testing.T) {
	tests := []struct {
		name      string
		value     string
		wantError bool
	}{
		{"valid 0", "0", false},
		{"valid 0.5", "0.5", false},
		{"valid 1", "1", false},
		{"too low", "-0.1", true},
		{"too high", "1.5", true},
		{"way too high", "2", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockSys := mocktest.NewMockSystem(t)
			ctx := mocktest.NewTurnContext(t, mockSys, "test").
				WithAdmin(true).
				WithArgs("/set", "top_p", tt.value)

			cmd := &SetCommand{}
			cmd.Execute(ctx.Turn())

			if ctx.ReplyCount() != 1 {
				t.Fatalf("expected 1 reply, got %d", ctx.ReplyCount())
			}

			hasError := strings.Contains(ctx.LastReply(), "invalid") ||
				strings.Contains(ctx.LastReply(), "between 0 and 1")
			if hasError != tt.wantError {
				t.Errorf("top_p=%s: wantError=%v but got reply: %s", tt.value, tt.wantError, ctx.LastReply())
			}
		})
	}
}

func TestSetCommand_ChunkMaxEdgeCases(t *testing.T) {
	tests := []struct {
		name      string
		value     string
		want      int
		wantError bool
	}{
		{"zero", "0", 0, false},
		{"below min", "3", 350, true},
		{"at min", "4", 4, false},
		{"small", "10", 10, false},
		{"normal", "350", 350, false},
		{"negative", "-1", 350, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := mocktest.NewTurnContext(t, mocktest.NewMockSystem(t), "test").
				WithAdmin(true).
				WithArgs("/set", "chunkmax", tt.value)

			cmd := &SetCommand{}
			cmd.Execute(ctx.Turn())

			if ctx.ReplyCount() != 1 {
				t.Fatalf("expected 1 reply, got %d", ctx.ReplyCount())
			}
			hasError := strings.Contains(ctx.LastReply(), "invalid value")
			if hasError != tt.wantError {
				t.Fatalf("chunkmax=%s: wantError=%v, got reply %q", tt.value, tt.wantError, ctx.LastReply())
			}
			if ctx.GetConfig().Session.ChunkMax != tt.want {
				t.Errorf("expected chunkmax=%d, got=%d", tt.want, ctx.GetConfig().Session.ChunkMax)
			}
		})
	}
}

// Applies to existing conversations too.
func TestSetCommand_ConversationLimitsApplyToTheMemory(t *testing.T) {
	mockSys := mocktest.NewMockSystem(t)
	ctx := mocktest.NewTurnContext(t, mockSys, "test").
		WithAdmin(true).
		WithArgs("/set", "maxcontext", "4096")

	cmd := &SetCommand{}
	cmd.Execute(ctx.Turn())
	if got := mockSys.Memory.Budget(); got != 4096 {
		t.Errorf("maxcontext did not reach the memory: %d", got)
	}

	ctx.WithArgs("/set", "sessionduration", "1h")
	cmd.Execute(ctx.Turn())
	if got := mockSys.Memory.TTL(); got != time.Hour {
		t.Errorf("sessionduration did not reach the memory: %s", got)
	}
}

func TestSetCommand_ConcurrentReadersSeeChanges(t *testing.T) {
	mockSys := mocktest.NewMockSystem(t)
	ctx := mocktest.NewTurnContext(t, mockSys, "test").
		WithAdmin(true)
	turn := ctx.Turn()
	cmd := &SetCommand{}

	stop := make(chan struct{})
	var readers sync.WaitGroup
	sawChange := make(chan struct{})
	for i := 0; i < 4; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				cfg := turn.GetConfig()
				_ = cfg.Bot.Admins
				if cfg.Model.MaxTokens == 4242 {
					select {
					case sawChange <- struct{}{}:
					default:
					}
				}
			}
		}()
	}

	ctx.WithArgs("/set", "maxtokens", "4242")
	cmd.Execute(turn)
	select {
	case <-sawChange:
	case <-time.After(time.Second):
		t.Fatal("a reader never saw the change")
	}
	close(stop)
	readers.Wait()
}

// Covers both a too-small maxcontext and a too-large prompt.
func TestSetCommand_RefusesBudgetsTurnsCannotFit(t *testing.T) {
	mockSys := mocktest.NewMockSystem(t)
	least := llm.MinContext(mockSys.GetConfig(), mockSys.GetToolRegistry())

	ctx := mocktest.NewTurnContext(t, mockSys, "test").
		WithAdmin(true).
		WithArgs("/set", "maxcontext", strconv.Itoa(least-1))
	(&SetCommand{}).Execute(ctx.Turn())
	if !strings.Contains(ctx.LastReply(), "below") || mockSys.GetConfig().Session.MaxContext == least-1 {
		t.Fatalf("maxcontext below the minimum was accepted: %q", ctx.LastReply())
	}

	mocktest.SetConfig(t, mockSys, func(c *config.Configuration) { c.Session.MaxContext = least })
	prompt := mockSys.GetConfig().Bot.Prompt
	ctx = mocktest.NewTurnContext(t, mockSys, "other").
		WithAdmin(true).
		WithArgs("/set", "prompt", strings.Repeat("be thorough ", 500))
	(&SetCommand{}).Execute(ctx.Turn())
	if !strings.Contains(ctx.LastReply(), "below") || mockSys.GetConfig().Bot.Prompt != prompt {
		t.Fatalf("a prompt that outgrew maxcontext was accepted: %q", ctx.LastReply())
	}
}

type loggerOverrideContext struct {
	core.ChatContextInterface
	logger *slog.Logger
}

func (c *loggerOverrideContext) GetLogger() *slog.Logger { return c.logger }

func TestSetCommand_RedactsSecretsBeforeDebugLogging(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	const secretVal = "sk-super-secret-value-99999"
	base := mocktest.NewMockContext().WithSystem(sys).WithAdmin(true).WithArgs("/set", "openaikey", secretVal)
	ctx := &loggerOverrideContext{ChatContextInterface: base, logger: logger}

	(&SetCommand{}).Execute(ctx)

	if strings.Contains(logBuf.String(), secretVal) {
		t.Fatalf("debug log leaked plaintext secret: %s", logBuf.String())
	}
	if !strings.Contains(logBuf.String(), "[redacted]") {
		t.Fatalf("debug log missing [redacted]: %s", logBuf.String())
	}
	if strings.Contains(base.LastReply(), secretVal) || !strings.Contains(base.LastReply(), "[redacted]") {
		t.Fatalf("reply leaked secret or missing fixed redaction: %q", base.LastReply())
	}
	if got := sys.GetConfig().API.OpenAIKey; got != secretVal {
		t.Fatalf("OpenAIKey was not stored: got %q", got)
	}
}

func TestSetAndGet_StreamSetting(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	ctx := mocktest.NewMockContext().WithSystem(sys).WithAdmin(true).WithArgs("/set", "stream", "false")
	(&SetCommand{}).Execute(ctx)
	if ctx.LastReply() != "stream set to: false" {
		t.Fatalf("/set stream false reply = %q", ctx.LastReply())
	}
	if sys.GetConfig().Model.Stream {
		t.Fatal("Model.Stream was not updated to false")
	}

	getCtx := mocktest.NewMockContext().WithSystem(sys).WithAdmin(false).WithArgs("/get", "stream")
	(&GetCommand{}).Execute(getCtx)
	if getCtx.LastReply() != "stream: false" {
		t.Fatalf("/get stream reply = %q", getCtx.LastReply())
	}
}

func TestGetCommand_RestrictsSensitiveSettingsAndFixedRedaction(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Bot.Admins = []string{"boss!u@h"}
		c.Bot.Prompt = "secret system prompt"
		c.API.OpenAIURL = "https://internal.openai.local"
		c.API.OllamaURL = "http://internal.ollama.local:11434"
		c.API.OpenAIKey = "sk-1234567890abcdef"
		c.API.AnthropicKey = "ab"
		c.API.GeminiKey = ""
	})

	restricted := []string{
		"admins", "prompt", "openaiurl", "ollamaurl",
		"openaikey", "anthropickey", "geminikey", "ollamakey",
		"deepseekkey", "openrouterkey", "huggingfacekey",
	}
	for _, key := range restricted {
		t.Run("nonadmin_blocked/"+key, func(t *testing.T) {
			ctx := mocktest.NewMockContext().WithSystem(sys).WithAdmin(false).WithArgs("/get", key)
			(&GetCommand{}).Execute(ctx)
			if !strings.Contains(ctx.LastReply(), "permission") {
				t.Fatalf("non-admin /get %s = %q, want permission denial", key, ctx.LastReply())
			}
		})
	}

	// Non-admin usage output does not advertise restricted keys.
	usageCtx := mocktest.NewMockContext().WithSystem(sys).WithAdmin(false).WithArgs("/get")
	(&GetCommand{}).Execute(usageCtx)
	for _, hidden := range []string{"openaikey", "prompt", "openaiurl", "ollamaurl"} {
		if strings.Contains(usageCtx.LastReply(), hidden) {
			t.Fatalf("non-admin /get usage exposed restricted key %q: %s", hidden, usageCtx.LastReply())
		}
	}

	// Non-admin can still read public settings.
	pubCtx := mocktest.NewMockContext().WithSystem(sys).WithAdmin(false).WithArgs("/get", "model")
	(&GetCommand{}).Execute(pubCtx)
	if !strings.HasPrefix(pubCtx.LastReply(), "model:") {
		t.Fatalf("non-admin /get model = %q", pubCtx.LastReply())
	}

	// Admin reads fixed-length redaction for keys of any length (no prefix or length leak).
	for _, key := range []string{"openaikey", "anthropickey"} {
		ctx := mocktest.NewMockContext().WithSystem(sys).WithAdmin(true).WithArgs("/get", key)
		(&GetCommand{}).Execute(ctx)
		if got, want := ctx.LastReply(), key+": [redacted]"; got != want {
			t.Fatalf("admin /get %s = %q, want %q", key, got, want)
		}
	}

	// Empty key still reports (not set).
	emptyCtx := mocktest.NewMockContext().WithSystem(sys).WithAdmin(true).WithArgs("/get", "geminikey")
	(&GetCommand{}).Execute(emptyCtx)
	if got := emptyCtx.LastReply(); got != "geminikey: (not set)" {
		t.Fatalf("admin /get geminikey = %q, want %q", got, "geminikey: (not set)")
	}

	// Admin can read admins, prompt, openaiurl, ollamaurl.
	adminCtx := mocktest.NewMockContext().WithSystem(sys).WithAdmin(true).WithArgs("/get", "admins")
	(&GetCommand{}).Execute(adminCtx)
	if adminCtx.LastReply() != "admins: boss!u@h" {
		t.Fatalf("admin /get admins = %q", adminCtx.LastReply())
	}
}
