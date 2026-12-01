package config_test

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urfave/cli/v3"

	"pkdindustries/soulshack/internal/config"
)

func parseConfigErr(args ...string) (*config.Configuration, error) {
	var got *config.Configuration
	cmd := &cli.Command{
		Name:  "soulshack",
		Flags: config.GetFlags(),
		Action: func(_ context.Context, c *cli.Command) error {
			var err error
			got, err = config.NewConfiguration(c)
			return err
		},
	}
	err := cmd.Run(context.Background(), append([]string{"soulshack"}, args...))
	return got, err
}

func parseConfig(t *testing.T, args ...string) *config.Configuration {
	t.Helper()
	got, err := parseConfigErr(args...)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func writeYAML(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSessionDurationDefaultsWithSessionDB(t *testing.T) {
	// Default in-memory mode keeps 10m idle expiry.
	inMem := parseConfig(t)
	if inMem.Session.TTL != 10*time.Minute {
		t.Fatalf("in-memory default TTL = %s, want 10m", inMem.Session.TTL)
	}

	// Persistent --sessiondb defaults to no expiry unless sessionduration is explicitly set.
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	persisted := parseConfig(t, "--sessiondb", dbPath)
	if persisted.Session.TTL != 0 {
		t.Fatalf("persisted default TTL = %s, want 0", persisted.Session.TTL)
	}

	// Explicit --sessionduration flag overrides the persisted default.
	explicitFlag := parseConfig(t, "--sessiondb", dbPath, "--sessionduration", "24h")
	if explicitFlag.Session.TTL != 24*time.Hour {
		t.Fatalf("persisted explicit flag TTL = %s, want 24h", explicitFlag.Session.TTL)
	}

	// Explicit env var also overrides the persisted default.
	t.Setenv("SOULSHACK_SESSIONDURATION", "2h")
	explicitEnv := parseConfig(t, "--sessiondb", dbPath)
	if explicitEnv.Session.TTL != 2*time.Hour {
		t.Fatalf("persisted explicit env TTL = %s, want 2h", explicitEnv.Session.TTL)
	}

	// Explicit YAML value also overrides the persisted default.
	t.Setenv("SOULSHACK_SESSIONDURATION", "")
	yamlPath := writeYAML(t, "sessiondb: "+dbPath+"\nsessionduration: 30m\n")
	t.Setenv("SOULSHACK_CONFIG", yamlPath)
	explicitYAML := parseConfig(t)
	if explicitYAML.Session.TTL != 30*time.Minute {
		t.Fatalf("persisted explicit YAML TTL = %s, want 30m", explicitYAML.Session.TTL)
	}
}

func TestSandboxDefaultsTrueAndCanBeOverridden(t *testing.T) {
	// Default is true (secure by default).
	cfg := parseConfig(t)
	if !cfg.Bot.Sandbox {
		t.Fatal("default Sandbox = false, want true")
	}

	// Empty env var must not flip sandbox to false.
	t.Setenv("SOULSHACK_SANDBOX", "")
	cfg = parseConfig(t)
	if !cfg.Bot.Sandbox {
		t.Fatal("empty SOULSHACK_SANDBOX flipped Sandbox to false")
	}

	// YAML can disable sandbox.
	yamlPath := writeYAML(t, "sandbox: false\n")
	cfg = parseConfig(t, "--config", yamlPath)
	if cfg.Bot.Sandbox {
		t.Fatal("YAML sandbox: false did not disable sandbox")
	}

	// Env overrides YAML.
	t.Setenv("SOULSHACK_SANDBOX", "true")
	cfg = parseConfig(t, "--config", yamlPath)
	if !cfg.Bot.Sandbox {
		t.Fatal("env SOULSHACK_SANDBOX=true did not override YAML sandbox: false")
	}

	// CLI overrides env.
	cfg = parseConfig(t, "--config", yamlPath, "--sandbox=false")
	if cfg.Bot.Sandbox {
		t.Fatal("CLI --sandbox=false did not override env SOULSHACK_SANDBOX=true")
	}
}

func TestYAMLFlatAndNestedFormats(t *testing.T) {
	t.Run("README nested format", func(t *testing.T) {
		yamlPath := writeYAML(t, `
server:
  nick: "soulshack"
  server: "irc.example.com"
  port: 6697
  channel: "#soulshack"
  tls: true

bot:
  admins: ["nick!user@host"]
  tools:
    - "examples/tools/datetime.sh"
    - "examples/tools/news.py"
`)
		cfg := parseConfig(t, "--config", yamlPath)
		if cfg.Server.Nick != "soulshack" || cfg.Server.Server != "irc.example.com" || cfg.Server.Port != 6697 || cfg.Server.Channel != "#soulshack" || !cfg.Server.SSL {
			t.Fatalf("unexpected server config: %+v", cfg.Server)
		}
		if !slices.Equal(cfg.Bot.Admins, []string{"nick!user@host"}) {
			t.Fatalf("admins = %v", cfg.Bot.Admins)
		}
		if !slices.Equal(cfg.Bot.Tools, []string{"examples/tools/datetime.sh", "examples/tools/news.py"}) {
			t.Fatalf("tools = %v", cfg.Bot.Tools)
		}
	})

	t.Run("all nested sections", func(t *testing.T) {
		yamlPath := writeYAML(t, `
server:
  nick: nestedbot
  server: irc.libera.chat
  port: 6697
  channel: "#ops"
  channelkey: secret
  ssl: true
  tlsinsecure: true
  saslnick: sasluser
  saslpass: saslpass
bot:
  admins:
    - "alice!*@*"
  verbose: true
  loglevel: debug
  logformat: json
  addressed: false
  prompt: "custom prompt"
  greeting: "hi"
  tools:
    - "irc__op"
  showthinkingaction: false
  showtoolactions: false
  sandbox: false
  subagents: true
  subagentmodel: "openai/gpt-5"
  subagenttimeout: 20m
  subagentmax: 8
  subagentmaxperchat: 3
model:
  model: "anthropic/claude-opus-4-5"
  maxtokens: 8192
  temperature: 0.5
  thinkingeffort: high
  stream: false
session:
  chunkmax: 300
  maxcontext: 64000
  ttl: 45m
  path: "/tmp/soulshack-test.db"
api:
  timeout: 2m
  openaikey: "sk-openai"
  openaiurl: "https://api.example.com/v1"
  anthropickey: "sk-ant"
  geminikey: "gem-key"
  ollamaurl: "http://127.0.0.1:11434"
  ollamakey: "ol-key"
  deepseekkey: "ds-key"
  openrouterkey: "or-key"
  huggingfacekey: "hf-key"
`)
		cfg := parseConfig(t, "--config", yamlPath)
		if cfg.Server.Nick != "nestedbot" || !cfg.Server.SSL || !cfg.Server.TLSInsecure || cfg.Server.ChannelKey != "secret" {
			t.Fatalf("server mismatch: %+v", cfg.Server)
		}
		if !cfg.Bot.Verbose || cfg.Bot.LogLevel != "debug" || cfg.Bot.LogFormat != "json" || cfg.Bot.Addressed || cfg.Bot.Sandbox || !cfg.Bot.Subagents || cfg.Bot.SubagentTimeout != 20*time.Minute || cfg.Bot.SubagentMax != 8 || cfg.Bot.SubagentMaxPerChat != 3 {
			t.Fatalf("bot mismatch: %+v", cfg.Bot)
		}
		if cfg.Model.Model != "anthropic/claude-opus-4-5" || cfg.Model.MaxTokens != 8192 || cfg.Model.Temperature != 0.5 || cfg.Model.ThinkingEffort != "high" || cfg.Model.Stream {
			t.Fatalf("model mismatch: %+v", cfg.Model)
		}
		if cfg.Session.ChunkMax != 300 || cfg.Session.MaxContext != 64000 || cfg.Session.TTL != 45*time.Minute || cfg.Session.Path != "/tmp/soulshack-test.db" {
			t.Fatalf("session mismatch: %+v", cfg.Session)
		}
		if cfg.API.Timeout != 2*time.Minute || cfg.API.OpenAIKey != "sk-openai" || cfg.API.OpenAIURL != "https://api.example.com/v1" || cfg.API.HuggingFaceKey != "hf-key" {
			t.Fatalf("api mismatch: %+v", cfg.API)
		}
	})

	t.Run("examples/chatbot.yml parses and validates", func(t *testing.T) {
		cfg := parseConfig(t, "--config", filepath.Join("..", "..", "examples", "chatbot.yml"))
		if cfg.Server.Nick != "chatbot" || cfg.Server.Channel != "#soulshack" {
			t.Fatalf("unexpected example config server: %+v", cfg.Server)
		}
		if cfg.Session.TTL != 30*time.Minute || cfg.Session.MaxContext != 100000 {
			t.Fatalf("unexpected example config session: %+v", cfg.Session)
		}
		if len(cfg.Bot.Tools) == 0 {
			t.Fatal("expected tools loaded from examples/chatbot.yml")
		}
	})
}

func TestYAMLNullTreatedAsUnset(t *testing.T) {
	yamlPath := writeYAML(t, `
nick:
channelkey: null
openaikey: ~
sandbox: null
sessionduration:
bot:
session: null
api: ~
server:
  saslpass:
`)
	cfg := parseConfig(t, "--config", yamlPath)
	if cfg.Server.Nick != "soulshack" {
		t.Fatalf("nick = %q, want default soulshack", cfg.Server.Nick)
	}
	if cfg.Server.ChannelKey != "" || cfg.API.OpenAIKey != "" || cfg.Server.SASLPass != "" {
		t.Fatalf("null YAML values leaked: channelkey=%q openaikey=%q saslpass=%q", cfg.Server.ChannelKey, cfg.API.OpenAIKey, cfg.Server.SASLPass)
	}
	if !cfg.Bot.Sandbox {
		t.Fatal("null sandbox should preserve default true")
	}
	if cfg.Session.TTL != 10*time.Minute {
		t.Fatalf("null sessionduration = %s, want default 10m", cfg.Session.TTL)
	}
}

func TestYAMLPreservesCommasInSlices(t *testing.T) {
	yamlPath := writeYAML(t, `
admins:
  - "alice,jr!user@host.example"
  - "bob!*@*"
tool:
  - "tools/path,with,commas/script.sh"
  - "irc__op"
`)
	cfg := parseConfig(t, "--config", yamlPath)
	wantAdmins := []string{"alice,jr!user@host.example", "bob!*@*"}
	if !slices.Equal(cfg.Bot.Admins, wantAdmins) {
		t.Fatalf("admins = %#v, want %#v", cfg.Bot.Admins, wantAdmins)
	}
	wantTools := []string{"tools/path,with,commas/script.sh", "irc__op"}
	if !slices.Equal(cfg.Bot.Tools, wantTools) {
		t.Fatalf("tools = %#v, want %#v", cfg.Bot.Tools, wantTools)
	}
}

func TestYAMLStrictErrors(t *testing.T) {
	t.Run("missing file fails fast", func(t *testing.T) {
		_, err := parseConfigErr("--config", filepath.Join(t.TempDir(), "does-not-exist.yml"))
		if err == nil {
			t.Fatal("expected error for missing config file")
		}
	})

	cases := []struct {
		name    string
		content string
		wantErr string
	}{
		{"malformed syntax", "nick: [unclosed", "parse config file"},
		{"non-mapping root", "- a\n- b\n", "must be a mapping"},
		{"multiple documents", "nick: a\n---\nnick: b\n", "multiple YAML documents"},
		{"unknown flat key", "nick: bot\nunknown_key: 123\n", "unknown configuration key"},
		{"unknown flat null key", "nick: bot\nbogus_key:\n", "unknown configuration key"},
		{"unknown nested server key", "server:\n  bogus: true\n", "unknown key"},
		{"unknown nested server null key", "server:\n  typo_port:\n", "unknown key"},
		{"unknown nested bot key", "bot:\n  bogus: true\n", "unknown key"},
		{"unknown nested bot null key", "bot:\n  typo_flag: null\n", "unknown key"},
		{"unknown nested model key", "model:\n  bogus: true\n", "unknown key"},
		{"unknown nested session key", "session:\n  bogus: true\n", "unknown key"},
		{"unknown nested api key", "api:\n  bogus: true\n", "unknown key"},
		{"duplicate flat and nested setting", "nick: flat\nserver:\n  nick: nested\n", "duplicate setting"},
		{"duplicate tool and tools", "tool: [irc__op]\ntools: [irc__names]\n", "duplicate setting"},
		{"wrong type int", "port: \"6667\"\n", "must be an integer"},
		{"wrong type bool", "tls: \"yes\"\n", "must be a boolean"},
		{"wrong type duration", "apitimeout: bogus\n", "invalid duration"},
		{"null item in slice", "tool:\n  - irc__op\n  - null\n", "cannot contain null entries"},
		{"non-mapping bot section", "bot: true\n", "must be a mapping"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeYAML(t, tc.content)
			_, err := parseConfigErr("--config", path)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestConfigPrecedenceAndPathResolution(t *testing.T) {
	envYAML := writeYAML(t, "nick: from-env-yaml\nserver: env.irc.local\n")
	cliYAML := writeYAML(t, "nick: from-cli-yaml\nserver: cli.irc.local\n")

	t.Setenv("SOULSHACK_CONFIG", envYAML)

	for _, args := range [][]string{
		{"--config", cliYAML},
		{"--config=" + cliYAML},
		{"-b", cliYAML},
		{"-b=" + cliYAML},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			cfg := parseConfig(t, args...)
			if cfg.Server.Nick != "from-cli-yaml" {
				t.Fatalf("nick = %q, want from-cli-yaml (CLI config must beat SOULSHACK_CONFIG)", cfg.Server.Nick)
			}
			// Direct helper check as well.
			fullArgs := append([]string{"soulshack"}, args...)
			if got := config.ResolveConfigPath(fullArgs); got != cliYAML {
				t.Fatalf("ResolveConfigPath(%v) = %q, want %q", fullArgs, got, cliYAML)
			}
		})
	}

	// Verify "--" stops ResolveConfigPath scanning so env is used.
	if got := config.ResolveConfigPath([]string{"soulshack", "--", "--config", cliYAML}); got != envYAML {
		t.Fatalf("ResolveConfigPath after -- = %q, want %q", got, envYAML)
	}

	// Verify CLI > Env > YAML > Default for a value flag.
	t.Setenv("SOULSHACK_NICK", "from-env")
	cfg := parseConfig(t, "--config", cliYAML)
	if cfg.Server.Nick != "from-env" || cfg.Server.Server != "cli.irc.local" {
		t.Fatalf("expected env nick + yaml server, got nick=%q server=%q", cfg.Server.Nick, cfg.Server.Server)
	}
	cfg = parseConfig(t, "--config", cliYAML, "--nick", "from-cli")
	if cfg.Server.Nick != "from-cli" {
		t.Fatalf("expected cli nick, got %q", cfg.Server.Nick)
	}
}

func TestConfigurationValidation(t *testing.T) {
	t.Run("CLI startup rejects invalid flags", func(t *testing.T) {
		badCases := []struct {
			name    string
			args    []string
			wantErr string
		}{
			{"zero apitimeout", []string{"--apitimeout", "0s"}, "apitimeout"},
			{"negative apitimeout", []string{"--apitimeout", "-5s"}, "apitimeout"},
			{"chunkmax 1", []string{"--chunkmax", "1"}, "chunkmax"},
			{"chunkmax 3", []string{"--chunkmax", "3"}, "chunkmax"},
			{"negative chunkmax", []string{"--chunkmax", "-1"}, "chunkmax"},
			{"port 0", []string{"--port", "0"}, "port"},
			{"port 70000", []string{"--port", "70000"}, "port"},
			{"negative maxtokens", []string{"--maxtokens", "-1"}, "maxtokens"},
			{"negative temperature", []string{"--temperature", "-0.1"}, "temperature"},
			{"temperature > 2", []string{"--temperature", "2.5"}, "temperature"},
			{"temperature NaN", []string{"--temperature", "NaN"}, "temperature"},
			{"temperature +Inf", []string{"--temperature", "+Inf"}, "temperature"},
			{"temperature -Inf", []string{"--temperature", "-Inf"}, "temperature"},
			{"invalid effort", []string{"--effort", "galaxybrain"}, "effort"},
			{"invalid thinkingeffort alias", []string{"--thinkingeffort", "galaxybrain"}, "effort"},
			{"negative sessionduration", []string{"--sessionduration", "-1m"}, "sessionduration"},
			{"negative maxcontext", []string{"--maxcontext", "-10"}, "maxcontext"},
			{"invalid admin hostmask", []string{"--admins", "not-a-hostmask"}, "admin hostmask"},
			{"invalid loglevel", []string{"--loglevel", "trace"}, "loglevel"},
			{"invalid logformat", []string{"--logformat", "xml"}, "logformat"},
			{"negative subagentmax", []string{"--subagentmax", "-1"}, "subagentmax"},
			{"negative subagentmaxperchat", []string{"--subagentmaxperchat", "-1"}, "subagentmaxperchat"},
			{"zero subagenttimeout when subagents enabled", []string{"--subagents", "--subagenttimeout", "0s"}, "subagenttimeout"},
			{"empty nick", []string{"--nick", ""}, "nick"},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := parseConfigErr(tc.args...)
				if err == nil {
					t.Fatalf("expected validation error for %v, got nil", tc.args)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
				}
			})
		}
	})

	t.Run("valid boundary values accepted", func(t *testing.T) {
		cfg := parseConfig(t,
			"--chunkmax", "0",
			"--maxtokens", "0",
			"--temperature", "0",
			"--thinkingeffort", "2048",
			"--sessionduration", "0s",
			"--admins", "alice!~a@host.example",
		)
		if cfg.Session.ChunkMax != 0 || cfg.Model.MaxTokens != 0 || cfg.Model.ThinkingEffort != "2048" {
			t.Fatalf("unexpected valid boundary config: %+v %+v", cfg.Session, cfg.Model)
		}

		cfg = parseConfig(t, "--chunkmax", "4", "--temperature", "2", "--effort", "high")
		if cfg.Session.ChunkMax != 4 || cfg.Model.Temperature != 2 || cfg.Model.ThinkingEffort != "high" {
			t.Fatalf("unexpected upper boundary config: %+v %+v", cfg.Session, cfg.Model)
		}
	})

	t.Run("effort flag, env, and YAML compat aliases", func(t *testing.T) {
		yamlPath := writeYAML(t, "model:\n  effort: medium\n")
		cfg := parseConfig(t, "--config", yamlPath)
		if cfg.Model.ThinkingEffort != "medium" {
			t.Fatalf("YAML model.effort = %q, want medium", cfg.Model.ThinkingEffort)
		}

		// Duplicate effort + thinkingeffort in YAML is rejected.
		dupPath := writeYAML(t, "effort: low\nthinkingeffort: high\n")
		if _, err := parseConfigErr("--config", dupPath); err == nil {
			t.Fatal("expected duplicate setting error for effort + thinkingeffort")
		}

		// SOULSHACK_THINKINGEFFORT works as fallback; SOULSHACK_EFFORT wins.
		t.Setenv("SOULSHACK_THINKINGEFFORT", "low")
		cfg = parseConfig(t)
		if cfg.Model.ThinkingEffort != "low" {
			t.Fatalf("SOULSHACK_THINKINGEFFORT = %q, want low", cfg.Model.ThinkingEffort)
		}
		t.Setenv("SOULSHACK_EFFORT", "xhigh")
		cfg = parseConfig(t)
		if cfg.Model.ThinkingEffort != "xhigh" {
			t.Fatalf("SOULSHACK_EFFORT = %q, want xhigh", cfg.Model.ThinkingEffort)
		}
	})

	t.Run("YAML NaN and Inf rejected", func(t *testing.T) {
		for _, yml := range []string{"temperature: .nan\n", "temperature: .inf\n", "temperature: -.inf\n"} {
			path := writeYAML(t, yml)
			if _, err := parseConfigErr("--config", path); err == nil {
				t.Fatalf("expected error for YAML %q", yml)
			}
		}
	})

	t.Run("exported validators", func(t *testing.T) {
		if err := config.ValidateTemperature(math.NaN()); err == nil {
			t.Fatal("ValidateTemperature(NaN) should fail")
		}
		if err := config.ValidateTemperature(math.Inf(1)); err == nil {
			t.Fatal("ValidateTemperature(+Inf) should fail")
		}
		if err := config.ValidateChunkMax(3); err == nil {
			t.Fatal("ValidateChunkMax(3) should fail")
		}
		if err := config.ValidateChunkMax(4); err != nil {
			t.Fatalf("ValidateChunkMax(4) failed: %v", err)
		}
		if err := config.ValidateAdminMask("nick!user@host"); err != nil {
			t.Fatalf("ValidateAdminMask valid mask failed: %v", err)
		}
		if err := config.ValidateAdminMask("badmask"); err == nil {
			t.Fatal("ValidateAdminMask invalid mask should fail")
		}
	})
}

func TestSamplingConfigPrecedenceYAMLAndValidation(t *testing.T) {
	t.Run("defaults are zero", func(t *testing.T) {
		cfg := parseConfig(t)
		if cfg.Model.TopP != 0 || cfg.Model.TopK != 0 || cfg.Model.MinP != 0 || cfg.Model.PresencePenalty != 0 {
			t.Fatalf("default sampling = %+v, want all zero", cfg.Model)
		}
	})

	t.Run("precedence CLI > Env > YAML (nested and flat with aliases)", func(t *testing.T) {
		nested := writeYAML(t, `
model:
  topp: 0.9
  top_k: 40
  minp: 0.05
  presence_penalty: 1.25
`)
		cfg := parseConfig(t, "--config", nested)
		if cfg.Model.TopP != 0.9 || cfg.Model.TopK != 40 || cfg.Model.MinP != 0.05 || cfg.Model.PresencePenalty != 1.25 {
			t.Fatalf("nested YAML sampling = %+v", cfg.Model)
		}

		flat := writeYAML(t, `
top_p: 0.85
topk: 32
min_p: 0.1
presencepenalty: -1.5
`)
		cfg = parseConfig(t, "--config", flat)
		if cfg.Model.TopP != 0.85 || cfg.Model.TopK != 32 || cfg.Model.MinP != 0.1 || cfg.Model.PresencePenalty != -1.5 {
			t.Fatalf("flat YAML sampling = %+v", cfg.Model)
		}

		t.Setenv("SOULSHACK_TOPP", "0.75")
		t.Setenv("SOULSHACK_TOPK", "20")
		t.Setenv("SOULSHACK_MINP", "0.02")
		t.Setenv("SOULSHACK_PRESENCEPENALTY", "0.5")
		cfg = parseConfig(t, "--config", flat)
		if cfg.Model.TopP != 0.75 || cfg.Model.TopK != 20 || cfg.Model.MinP != 0.02 || cfg.Model.PresencePenalty != 0.5 {
			t.Fatalf("env override sampling = %+v", cfg.Model)
		}

		cfg = parseConfig(t, "--config", flat,
			"--topp", "0.95",
			"--topk", "64",
			"--minp", "0.08",
			"--presencepenalty", "-0.75",
		)
		if cfg.Model.TopP != 0.95 || cfg.Model.TopK != 64 || cfg.Model.MinP != 0.08 || cfg.Model.PresencePenalty != -0.75 {
			t.Fatalf("CLI override sampling = %+v", cfg.Model)
		}
	})

	t.Run("duplicate sampling aliases rejected", func(t *testing.T) {
		for _, yml := range []string{
			"topp: 0.9\ntop_p: 0.8\n",
			"topk: 40\ntop_k: 20\n",
			"minp: 0.1\nmin_p: 0.2\n",
			"presencepenalty: 0.5\npresence_penalty: 1.0\n",
			"model:\n  topp: 0.9\ntop_p: 0.8\n",
		} {
			path := writeYAML(t, yml)
			if _, err := parseConfigErr("--config", path); err == nil || !strings.Contains(err.Error(), "duplicate setting") {
				t.Fatalf("YAML %q: err = %v, want duplicate setting", yml, err)
			}
		}
	})

	t.Run("boundaries and invalid values", func(t *testing.T) {
		cfg := parseConfig(t, "--topp", "1", "--topk", "0", "--minp", "1", "--presencepenalty", "-2")
		if cfg.Model.TopP != 1 || cfg.Model.TopK != 0 || cfg.Model.MinP != 1 || cfg.Model.PresencePenalty != -2 {
			t.Fatalf("boundary sampling = %+v", cfg.Model)
		}
		cfg = parseConfig(t, "--presencepenalty", "2")
		if cfg.Model.PresencePenalty != 2 {
			t.Fatalf("PresencePenalty = %v, want 2", cfg.Model.PresencePenalty)
		}

		badCLI := []struct {
			args    []string
			wantErr string
		}{
			{[]string{"--topp", "-0.1"}, "invalid topp"},
			{[]string{"--topp", "1.1"}, "invalid topp"},
			{[]string{"--topk", "-1"}, "invalid topk"},
			{[]string{"--minp", "-0.01"}, "invalid minp"},
			{[]string{"--minp", "1.01"}, "invalid minp"},
			{[]string{"--presencepenalty", "-2.1"}, "invalid presencepenalty"},
			{[]string{"--presencepenalty", "2.1"}, "invalid presencepenalty"},
		}
		for _, tc := range badCLI {
			if _, err := parseConfigErr(tc.args...); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("args %v: err = %v, want %q", tc.args, err, tc.wantErr)
			}
		}

		for _, yml := range []string{
			"topp: .nan\n", "topp: .inf\n",
			"minp: .nan\n", "minp: -.inf\n",
			"presencepenalty: .nan\n", "presencepenalty: .inf\n",
			"topk: 1.5\n",
		} {
			path := writeYAML(t, yml)
			if _, err := parseConfigErr("--config", path); err == nil {
				t.Fatalf("expected error for YAML %q", yml)
			}
		}

		if err := config.ValidateTopP(math.NaN()); err == nil {
			t.Fatal("ValidateTopP(NaN) should fail")
		}
		if err := config.ValidateTopK(-1); err == nil {
			t.Fatal("ValidateTopK(-1) should fail")
		}
		if err := config.ValidateMinP(math.Inf(1)); err == nil {
			t.Fatal("ValidateMinP(+Inf) should fail")
		}
		if err := config.ValidatePresencePenalty(math.Inf(-1)); err == nil {
			t.Fatal("ValidatePresencePenalty(-Inf) should fail")
		}
	})
}
