package commands

import (
	"strings"
	"testing"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/subagents"
	mocktest "pkdindustries/soulshack/internal/testutil"
)

func TestConfigFieldsRoundTrip(t *testing.T) {
	sys := mocktest.NewMockSystem(t)

	for name, field := range configFields {
		t.Run(name, func(t *testing.T) {
			if field.setter == nil || field.getter == nil {
				t.Fatal("field is missing a setter or a getter")
			}
			before := field.getter(sys.GetConfig())
			if strings.HasSuffix(name, "key") {
				return // masked when read back: not a value to write again
			}
			err := sys.UpdateConfig(func(c *config.Configuration) error {
				return field.setter(c, before)
			})
			if err != nil {
				t.Fatalf("%s rejects its own value %q: %v", name, before, err)
			}
			if after := field.getter(sys.GetConfig()); after != before {
				t.Fatalf("%s round-trip changed %q to %q", name, before, after)
			}
		})
	}
}

func TestConfigKeysAreSorted(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	sys.Agents = subagents.NewTracker()
	keys := configKeysFor(sys)
	if len(keys) != len(configFields) {
		t.Fatalf("listed %d keys for %d fields", len(keys), len(configFields))
	}
	for i := 1; i < len(keys); i++ {
		if keys[i-1] > keys[i] {
			t.Fatalf("keys are not sorted: %v", keys)
		}
	}
}

func TestSubagentKeysHiddenWhenDisabled(t *testing.T) {
	disabled := mocktest.NewMockSystem(t)
	for _, key := range configKeysFor(disabled) {
		if strings.HasPrefix(key, "subagent") {
			t.Fatalf("disabled system exposed subagent key %q", key)
		}
	}

	ctx := mocktest.NewTurnContext(t, disabled, "test").WithAdmin(true)
	ctx.WithArgs("/get", "subagentmodel")
	(&GetCommand{}).Execute(ctx.Turn())
	if !strings.Contains(ctx.LastReply(), "Unknown key") {
		t.Fatalf("/get subagentmodel when disabled = %q, want Unknown key", ctx.LastReply())
	}

	ctx.WithArgs("/set", "subagentmodel", "ollama/small")
	(&SetCommand{}).Execute(ctx.Turn())
	if !strings.Contains(ctx.LastReply(), "Unknown key") {
		t.Fatalf("/set subagentmodel when disabled = %q, want Unknown key", ctx.LastReply())
	}

	// Enabled system exposes them and enforces positive subagenttimeout.
	enabled := mocktest.NewMockSystem(t)
	enabled.Agents = subagents.NewTracker()
	ctxOn := mocktest.NewTurnContext(t, enabled, "test").WithAdmin(true)
	ctxOn.WithArgs("/set", "subagenttimeout", "0s")
	(&SetCommand{}).Execute(ctxOn.Turn())
	if !strings.Contains(ctxOn.LastReply(), "positive duration") {
		t.Fatalf("/set subagenttimeout 0s = %q, want positive duration error", ctxOn.LastReply())
	}
	ctxOn.WithArgs("/set", "subagentmodel", "ollama/small")
	(&SetCommand{}).Execute(ctxOn.Turn())
	if got := enabled.GetConfig().Bot.SubagentModel; got != "ollama/small" {
		t.Fatalf("subagentmodel = %q, want ollama/small", got)
	}
}

// Replies name the setting, not the parser's error.
func TestConfigFieldsRejectWithExplanation(t *testing.T) {
	tests := []struct {
		key   string
		value string
		want  string
	}{
		{"addressed", "maybe", "'true' or 'false'"},
		{"stream", "maybe", "'true' or 'false'"},
		{"maxtokens", "many", "valid integer"},
		// 0/off/default are accepted: they restore the provider default, exactly as startup allows.
		{"maxtokens", "-1", "at least 0"},
		{"maxcontext", "0", "positive integer"},
		{"maxcontext", "-5", "positive integer"},
		{"chunkmax", "-1", "at least 4"},
		{"chunkmax", "3", "at least 4"},
		{"temperature", "hot", "valid float"},
		{"temperature", "-0.5", "between 0 and 2"},
		{"temperature", "2.5", "between 0 and 2"},
		{"temperature", "NaN", "finite"},
		{"temperature", "+Inf", "finite"},
		{"temperature", "-Inf", "finite"},
		{"topp", "bad", "valid float"},
		{"topp", "-0.1", "between 0 and 1"},
		{"topp", "1.5", "between 0 and 1"},
		{"topp", "NaN", "finite"},
		{"topp", "+Inf", "finite"},
		{"topk", "many", "valid integer"},
		{"topk", "1.5", "valid integer"},
		{"topk", "-1", "non-negative integer"},
		{"minp", "bad", "valid float"},
		{"minp", "-0.1", "between 0 and 1"},
		{"minp", "1.5", "between 0 and 1"},
		{"minp", "NaN", "finite"},
		{"minp", "-Inf", "finite"},
		{"presencepenalty", "bad", "valid float"},
		{"presencepenalty", "-2.5", "between -2 and 2"},
		{"presencepenalty", "2.5", "between -2 and 2"},
		{"presencepenalty", "NaN", "finite"},
		{"presencepenalty", "+Inf", "finite"},
		{"apitimeout", "0s", "positive duration"},
		{"apitimeout", "-5m", "positive duration"},
		{"sessionduration", "10", "valid duration"},
		{"sessionduration", "-1m", "non-negative duration"},
	}

	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			ctx := mocktest.NewTurnContext(t, mocktest.NewMockSystem(t), "test").
				WithAdmin(true).
				WithArgs("/set", tt.key, tt.value)

			(&SetCommand{}).Execute(ctx.Turn())

			reply := ctx.LastReply()
			if !strings.Contains(reply, "invalid value for "+tt.key) {
				t.Errorf("reply %q does not name the setting", reply)
			}
			if !strings.Contains(reply, tt.want) {
				t.Errorf("reply %q does not explain the value (want %q)", reply, tt.want)
			}
		})
	}
}

func TestSamplingFieldsSetGetAndDefault(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	ctx := mocktest.NewTurnContext(t, sys, "test").WithAdmin(true)

	cases := []struct {
		key       string
		setVal    string
		wantShown string
	}{
		{"topp", "0.95", "0.95"},
		{"topk", "40", "40"},
		{"minp", "0.05", "0.05"},
		{"presencepenalty", "-1.25", "-1.25"},
	}

	for _, tc := range cases {
		// Initially default.
		ctx.WithArgs("/get", tc.key)
		(&GetCommand{}).Execute(ctx.Turn())
		if got, want := ctx.LastReply(), tc.key+": default"; got != want {
			t.Fatalf("/get %s initial = %q, want %q", tc.key, got, want)
		}

		// Set explicit value.
		ctx.WithArgs("/set", tc.key, tc.setVal)
		(&SetCommand{}).Execute(ctx.Turn())
		if got, want := ctx.LastReply(), tc.key+" set to: "+tc.wantShown; got != want {
			t.Fatalf("/set %s %s = %q, want %q", tc.key, tc.setVal, got, want)
		}

		// Clear back with "default".
		ctx.WithArgs("/set", tc.key, "default")
		(&SetCommand{}).Execute(ctx.Turn())
		if got, want := ctx.LastReply(), tc.key+" set to: default"; got != want {
			t.Fatalf("/set %s default = %q, want %q", tc.key, got, want)
		}

		// Set again and clear with "0".
		ctx.WithArgs("/set", tc.key, tc.setVal)
		(&SetCommand{}).Execute(ctx.Turn())
		ctx.WithArgs("/set", tc.key, "0")
		(&SetCommand{}).Execute(ctx.Turn())
		if got, want := ctx.LastReply(), tc.key+" set to: default"; got != want {
			t.Fatalf("/set %s 0 = %q, want %q", tc.key, got, want)
		}
	}

	// Negative zero normalizes to default.
	ctx.WithArgs("/set", "topp", "-0")
	(&SetCommand{}).Execute(ctx.Turn())
	if got := ctx.LastReply(); got != "topp set to: default" {
		t.Fatalf("/set topp -0 = %q, want topp set to: default", got)
	}
}

func TestEffortFieldAndThinkingEffortAlias(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	ctx := mocktest.NewTurnContext(t, sys, "test").WithAdmin(true)

	ctx.WithArgs("/set", "effort", "high")
	(&SetCommand{}).Execute(ctx.Turn())
	if got := ctx.LastReply(); got != "effort set to: high" {
		t.Fatalf("/set effort high = %q, want effort set to: high", got)
	}

	// Compat alias reads and writes the same setting.
	ctx.WithArgs("/get", "thinkingeffort")
	(&GetCommand{}).Execute(ctx.Turn())
	if got := ctx.LastReply(); got != "thinkingeffort: high" {
		t.Fatalf("/get thinkingeffort = %q, want thinkingeffort: high", got)
	}

	ctx.WithArgs("/set", "thinkingeffort", "low")
	(&SetCommand{}).Execute(ctx.Turn())
	if got := ctx.LastReply(); got != "thinkingeffort set to: low" {
		t.Fatalf("/set thinkingeffort low = %q, want thinkingeffort set to: low", got)
	}

	ctx.WithArgs("/get", "effort")
	(&GetCommand{}).Execute(ctx.Turn())
	if got := ctx.LastReply(); got != "effort: low" {
		t.Fatalf("/get effort = %q, want effort: low", got)
	}
}

func TestMaxTokensZeroAccepted(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	ctx := mocktest.NewTurnContext(t, sys, "test").WithAdmin(true)

	for _, val := range []string{"0", "off", "default"} {
		ctx.WithArgs("/set", "maxtokens", val)
		(&SetCommand{}).Execute(ctx.Turn())
		if got := ctx.LastReply(); got != "maxtokens set to: default" {
			t.Fatalf("/set maxtokens %s = %q, want %q", val, got, "maxtokens set to: default")
		}
		if got := sys.GetConfig().Model.MaxTokens; got != 0 {
			t.Fatalf("Model.MaxTokens = %d, want 0", got)
		}
	}

	ctx.WithArgs("/get", "maxtokens")
	(&GetCommand{}).Execute(ctx.Turn())
	if got := ctx.LastReply(); got != "maxtokens: default" {
		t.Fatalf("/get maxtokens = %q, want %q", got, "maxtokens: default")
	}

	for _, key := range []string{"topp", "topk", "minp", "presencepenalty"} {
		ctx.WithArgs("/set", key, "off")
		(&SetCommand{}).Execute(ctx.Turn())
		if got := ctx.LastReply(); got != key+" set to: default" {
			t.Fatalf("/set %s off = %q, want %q", key, got, key+" set to: default")
		}
	}

	ctx.WithArgs("/set", "sessionduration", "off")
	(&SetCommand{}).Execute(ctx.Turn())
	if got := ctx.LastReply(); got != "sessionduration set to: off" {
		t.Fatalf("/set sessionduration off = %q, want %q", got, "sessionduration set to: off")
	}
	ctx.WithArgs("/get", "sessionduration")
	(&GetCommand{}).Execute(ctx.Turn())
	if got := ctx.LastReply(); got != "sessionduration: off" {
		t.Fatalf("/get sessionduration = %q, want %q", got, "sessionduration: off")
	}
}

func TestTopPAlias(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	ctx := mocktest.NewTurnContext(t, sys, "test").WithAdmin(true)

	ctx.WithArgs("/set", "top_p", "0.85")
	(&SetCommand{}).Execute(ctx.Turn())
	if got := ctx.LastReply(); got != "top_p set to: 0.85" {
		t.Fatalf("/set top_p 0.85 = %q, want %q", got, "top_p set to: 0.85")
	}
	if got := sys.GetConfig().Model.TopP; got != 0.85 {
		t.Fatalf("Model.TopP = %v, want 0.85", got)
	}

	ctx.WithArgs("/get", "top_p")
	(&GetCommand{}).Execute(ctx.Turn())
	if got := ctx.LastReply(); got != "top_p: 0.85" {
		t.Fatalf("/get top_p = %q, want %q", got, "top_p: 0.85")
	}

	ctx.WithArgs("/get", "topp")
	(&GetCommand{}).Execute(ctx.Turn())
	if got := ctx.LastReply(); got != "topp: 0.85" {
		t.Fatalf("/get topp = %q, want %q", got, "topp: 0.85")
	}

	ctx.WithArgs("/set", "top_p", "default")
	(&SetCommand{}).Execute(ctx.Turn())
	if got := ctx.LastReply(); got != "top_p set to: default" {
		t.Fatalf("/set top_p default = %q, want %q", got, "top_p set to: default")
	}
	if got := sys.GetConfig().Model.TopP; got != 0 {
		t.Fatalf("Model.TopP after default = %v, want 0", got)
	}
}
