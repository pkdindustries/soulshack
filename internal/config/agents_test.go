package config_test

import (
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"pkdindustries/soulshack/internal/config"
)

func boolPtr(b bool) *bool          { return &b }
func float32Ptr(v float32) *float32 { return &v }

func TestYAMLAgentsDeclarationOrderAndAllFields(t *testing.T) {
	yamlPath := writeYAML(t, `
server:
  nick: testbot
  server: irc.example.com
  channel: "#test"

agents:
  url-watcher:
    description: "Summarize posted URLs"
    model: "anthropic/claude-haiku-4-5"
    prompt: "Summarize the URL concisely."
    thinking_effort: low
    max_tokens: 1024
    temperature: 0.2
    tools:
      - "web__fetch"
      - "search__*"
    timeout: 45s
    max_concurrent: 2
    rate_limit: "4/8s"
    memory: scratch
    reply: direct
    delegate: false
    triggers:
      - match: 'https?://\S+'
        addressed: false
        private: false
        channels:
          - "#general"
          - "#links"
        from:
          - "*!*@trusted.example"
        fallthrough: true
  alpha-ops:
    description: "Respond when opped"
    thinkingeffort: 2048
    maxtokens: 512
    temperature: 0
    tools: []
    rate_burst: 2
    rate_interval: 10s
    memory: channel
    reply: silent
    delegate: true
    triggers:
      - event: mode
        mode: "+o"
        target_self: true
      - event: join
        target_self: true
        channels: "#ops"
      - event: topic
        match: "(?i)incident"
      - command: "!research"
        private: true
  minimal-nulls:
    description: null
    model: ~
    prompt:
    thinking_effort: null
    max_tokens: null
    temperature: null
    tools: null
    timeout: null
    max_concurrent: null
    rate_limit: null
    rate_burst: null
    rate_interval: null
    memory: null
    reply: null
    delegate: null
    triggers: null
  empty-agent:
`)

	cfg := parseConfig(t, "--config", yamlPath)

	// Declaration order must be preserved exactly (not sorted alphabetically).
	wantOrder := []string{"url-watcher", "alpha-ops", "minimal-nulls", "empty-agent"}
	gotOrder := make([]string, len(cfg.Agents))
	for i, a := range cfg.Agents {
		gotOrder[i] = a.Name
	}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("agent declaration order = %v, want %v", gotOrder, wantOrder)
	}

	// Verify url-watcher fields.
	uw := cfg.Agents[0]
	if uw.Description != "Summarize posted URLs" || uw.Model != "anthropic/claude-haiku-4-5" || uw.Prompt != "Summarize the URL concisely." {
		t.Fatalf("unexpected url-watcher basics: %+v", uw)
	}
	if uw.ThinkingEffort != "low" || uw.MaxTokens != 1024 {
		t.Fatalf("unexpected url-watcher model params: effort=%q max_tokens=%d", uw.ThinkingEffort, uw.MaxTokens)
	}
	if uw.Temperature == nil || math.Abs(float64(*uw.Temperature)-0.2) > 1e-6 {
		t.Fatalf("url-watcher temperature = %v, want 0.2", uw.Temperature)
	}
	if !slices.Equal(uw.Tools, []string{"web__fetch", "search__*"}) {
		t.Fatalf("url-watcher tools = %v", uw.Tools)
	}
	if uw.Timeout != 45*time.Second || uw.MaxConcurrent != 2 {
		t.Fatalf("url-watcher limits: timeout=%s max_concurrent=%d", uw.Timeout, uw.MaxConcurrent)
	}
	if uw.RateBurst != 4 || uw.RateInterval != 8*time.Second {
		t.Fatalf("url-watcher rate_limit = %d/%s, want 4/8s", uw.RateBurst, uw.RateInterval)
	}
	if uw.EffectiveMemory() != "scratch" || uw.EffectiveReply() != "direct" || uw.AllowsDelegation() {
		t.Fatalf("url-watcher helpers: memory=%q reply=%q delegate=%v", uw.EffectiveMemory(), uw.EffectiveReply(), uw.AllowsDelegation())
	}
	if len(uw.Triggers) != 1 {
		t.Fatalf("url-watcher triggers = %d, want 1", len(uw.Triggers))
	}
	tr := uw.Triggers[0]
	if tr.EffectiveEvent() != "privmsg" || tr.Match != `https?://\S+` || tr.Addressed == nil || *tr.Addressed != false || tr.AllowsPrivate() || !tr.Fallthrough {
		t.Fatalf("unexpected url-watcher trigger: %+v", tr)
	}
	if !slices.Equal(tr.Channels, []string{"#general", "#links"}) || !slices.Equal(tr.From, []string{"*!*@trusted.example"}) {
		t.Fatalf("unexpected url-watcher trigger filters: channels=%v from=%v", tr.Channels, tr.From)
	}

	// Verify alpha-ops aliases, zero temperature, rate_burst/rate_interval, and triggers.
	ao := cfg.Agents[1]
	if ao.ThinkingEffort != "2048" || ao.MaxTokens != 512 || ao.Temperature == nil || *ao.Temperature != 0 {
		t.Fatalf("unexpected alpha-ops model params: %+v", ao)
	}
	if ao.RateBurst != 2 || ao.RateInterval != 10*time.Second {
		t.Fatalf("alpha-ops rate limit = %d/%s, want 2/10s", ao.RateBurst, ao.RateInterval)
	}
	if ao.EffectiveMemory() != "channel" || ao.EffectiveReply() != "silent" || !ao.AllowsDelegation() {
		t.Fatalf("alpha-ops helpers: memory=%q reply=%q delegate=%v", ao.EffectiveMemory(), ao.EffectiveReply(), ao.AllowsDelegation())
	}
	if len(ao.Triggers) != 4 {
		t.Fatalf("alpha-ops triggers = %d, want 4", len(ao.Triggers))
	}
	if ao.Triggers[0].EffectiveEvent() != "mode" || ao.Triggers[0].Mode != "+o" || !ao.Triggers[0].TargetSelf {
		t.Fatalf("unexpected mode trigger: %+v", ao.Triggers[0])
	}
	if ao.Triggers[1].EffectiveEvent() != "join" || !ao.Triggers[1].TargetSelf || !slices.Equal(ao.Triggers[1].Channels, []string{"#ops"}) {
		t.Fatalf("unexpected join trigger: %+v", ao.Triggers[1])
	}
	if ao.Triggers[2].EffectiveEvent() != "topic" || ao.Triggers[2].Match != "(?i)incident" {
		t.Fatalf("unexpected topic trigger: %+v", ao.Triggers[2])
	}
	if ao.Triggers[3].EffectiveEvent() != "privmsg" || ao.Triggers[3].Command != "!research" || !ao.Triggers[3].AllowsPrivate() {
		t.Fatalf("unexpected command trigger: %+v", ao.Triggers[3])
	}

	// Verify defaults on minimal-nulls & empty-agent.
	for _, a := range cfg.Agents[2:] {
		if a.EffectiveMemory() != "scratch" || a.EffectiveReply() != "relay" || !a.AllowsDelegation() {
			t.Fatalf("unexpected defaults for %q: memory=%q reply=%q delegate=%v", a.Name, a.EffectiveMemory(), a.EffectiveReply(), a.AllowsDelegation())
		}
		if a.Temperature != nil || len(a.Tools) != 0 || len(a.Triggers) != 0 {
			t.Fatalf("expected unset fields for %q: %+v", a.Name, a)
		}
	}

	// AgentByName lookup: case-insensitive, trimmed, independent clone, missing, and nil receiver.
	found, ok := cfg.AgentByName("  URL-WATCHER  ")
	if !ok || found == nil || found.Name != "url-watcher" {
		t.Fatalf("AgentByName failed: found=%+v ok=%v", found, ok)
	}
	found.Tools[0] = "mutated"
	if cfg.Agents[0].Tools[0] != "web__fetch" {
		t.Fatal("mutating AgentByName result mutated Configuration")
	}
	if _, ok := cfg.AgentByName("missing"); ok {
		t.Fatal("AgentByName found nonexistent agent")
	}
	if _, ok := cfg.AgentByName("   "); ok {
		t.Fatal("AgentByName matched whitespace")
	}
	var nilCfg *config.Configuration
	if _, ok := nilCfg.AgentByName("url-watcher"); ok {
		t.Fatal("nil Configuration.AgentByName returned true")
	}
}

func TestYAMLAgentsNullSectionAndConflictFreeNullRateLimit(t *testing.T) {
	path := writeYAML(t, "agents: null\n")
	cfg := parseConfig(t, "--config", path)
	if len(cfg.Agents) != 0 {
		t.Fatalf("expected no agents for agents: null, got %+v", cfg.Agents)
	}

	// Null rate_limit must be treated as unset and not conflict with rate_burst/rate_interval.
	path2 := writeYAML(t, `
agents:
  helper:
    rate_limit: null
    rate_burst: 3
    rate_interval: 5s
`)
	cfg2 := parseConfig(t, "--config", path2)
	if len(cfg2.Agents) != 1 || cfg2.Agents[0].RateBurst != 3 || cfg2.Agents[0].RateInterval != 5*time.Second {
		t.Fatalf("unexpected rate limit after null rate_limit: %+v", cfg2.Agents)
	}
}

func TestYAMLAgentsStrictErrors(t *testing.T) {
	cases := []struct {
		name    string
		content string
		wantErr string
	}{
		{"non-mapping agents", "agents:\n  - foo\n", "\"agents\" must be a mapping"},
		{"non-mapping agent body", "agents:\n  foo: bar\n", "must be a mapping"},
		{"duplicate agent exact", "agents:\n  foo: {}\n  foo: {}\n", "duplicate agent"},
		{"duplicate agent case-insensitive", "agents:\n  Researcher: {}\n  researcher: {}\n", "duplicate agent"},
		{"unknown agent key", "agents:\n  foo:\n    bogus: 1\n", "unknown key"},
		{"unknown agent null key", "agents:\n  foo:\n    bogus: null\n", "unknown key"},
		{"unknown trigger key", "agents:\n  foo:\n    triggers:\n      - command: '!go'\n        bogus: true\n", "unknown key"},
		{"unknown trigger null key", "agents:\n  foo:\n    triggers:\n      - command: '!go'\n        bogus:\n", "unknown key"},
		{"duplicate alias effort and thinking_effort", "agents:\n  foo:\n    effort: low\n    thinking_effort: high\n", "duplicate setting"},
		{"duplicate alias thinking_effort", "agents:\n  foo:\n    thinking_effort: low\n    thinkingeffort: high\n", "duplicate setting"},
		{"duplicate alias max_tokens", "agents:\n  foo:\n    max_tokens: 100\n    maxtokens: 200\n", "duplicate setting"},
		{"rate_limit conflicts with rate_burst", "agents:\n  foo:\n    rate_limit: '4/8s'\n    rate_burst: 4\n", "conflicts with"},
		{"rate_burst conflicts with rate_limit", "agents:\n  foo:\n    rate_burst: 4\n    rate_limit: '4/8s'\n", "conflicts with"},
		{"rate_limit conflicts with rate_interval", "agents:\n  foo:\n    rate_limit: '4/8s'\n    rate_interval: 8s\n", "conflicts with"},
		{"non-string rate_limit", "agents:\n  foo:\n    rate_limit: 42\n", "must be a string"},
		{"bad rate_limit format", "agents:\n  foo:\n    rate_limit: '4'\n", "rate_limit"},
		{"zero rate_limit burst", "agents:\n  foo:\n    rate_limit: '0/8s'\n", "burst must be positive"},
		{"zero rate_limit interval", "agents:\n  foo:\n    rate_limit: '4/0s'\n", "interval must be positive"},
		{"negative rate_limit interval", "agents:\n  foo:\n    rate_limit: '4/-5s'\n", "interval must be positive"},
		{"explicit zero rate_burst", "agents:\n  foo:\n    rate_burst: 0\n    rate_interval: 5s\n", "rate_burst\" must be positive"},
		{"explicit zero rate_interval int", "agents:\n  foo:\n    rate_burst: 4\n    rate_interval: 0\n", "rate_interval\" must be positive"},
		{"explicit zero rate_interval duration", "agents:\n  foo:\n    rate_burst: 4\n    rate_interval: 0s\n", "rate_interval\" must be positive"},
		{"explicit zero rate_burst and rate_interval", "agents:\n  foo:\n    rate_burst: 0\n    rate_interval: 0s\n", "must be positive"},
		{"negative rate_burst", "agents:\n  foo:\n    rate_burst: -1\n    rate_interval: 5s\n", "rate_burst must be positive"},
		{"negative rate_interval", "agents:\n  foo:\n    rate_burst: 4\n    rate_interval: -5s\n", "rate_interval must be positive"},
		{"null in tools slice", "agents:\n  foo:\n    tools:\n      - search\n      - null\n", "cannot contain null entries"},
		{"non-list triggers", "agents:\n  foo:\n    triggers: 'bad'\n", "must be a list"},
		{"null entry in triggers", "agents:\n  foo:\n    triggers:\n      - null\n", "cannot contain null entries"},
		{"non-mapping entry in triggers", "agents:\n  foo:\n    triggers:\n      - '!go'\n", "must be mappings"},
		{"wrong type temperature", "agents:\n  foo:\n    temperature: '0.5'\n", "must be a number"},
		{"wrong type delegate", "agents:\n  foo:\n    delegate: 'yes'\n", "must be a boolean"},
		{"wrong type addressed", "agents:\n  foo:\n    triggers:\n      - command: '!go'\n        addressed: 'yes'\n", "must be a boolean"},
		{"NaN agent temperature", "agents:\n  foo:\n    temperature: .nan\n", "temperature"},
		{"Inf agent temperature", "agents:\n  foo:\n    temperature: .inf\n", "temperature"},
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

func TestAgentValidationRules(t *testing.T) {
	validBase := func() config.AgentConfig {
		return config.AgentConfig{Name: "researcher"}
	}

	badAgents := []struct {
		name    string
		build   func() []config.AgentConfig
		wantErr string
	}{
		{"empty name", func() []config.AgentConfig { return []config.AgentConfig{{Name: ""}} }, "cannot be empty"},
		{"invalid name spaces", func() []config.AgentConfig { return []config.AgentConfig{{Name: "bad name"}} }, "[a-zA-Z0-9_-]+"},
		{"invalid name punctuation", func() []config.AgentConfig { return []config.AgentConfig{{Name: "bad.name"}} }, "[a-zA-Z0-9_-]+"},
		{"duplicate names case-insensitive", func() []config.AgentConfig {
			return []config.AgentConfig{{Name: "Researcher"}, {Name: "researcher"}}
		}, "duplicate agent name"},
		{"invalid model whitespace", func() []config.AgentConfig {
			a := validBase()
			a.Model = "openai/gpt 5"
			return []config.AgentConfig{a}
		}, "invalid model"},
		{"invalid effort", func() []config.AgentConfig {
			a := validBase()
			a.ThinkingEffort = "galaxybrain"
			return []config.AgentConfig{a}
		}, "effort"},
		{"negative max_tokens", func() []config.AgentConfig {
			a := validBase()
			a.MaxTokens = -1
			return []config.AgentConfig{a}
		}, "max_tokens"},
		{"temperature too high", func() []config.AgentConfig {
			a := validBase()
			a.Temperature = float32Ptr(2.5)
			return []config.AgentConfig{a}
		}, "temperature"},
		{"temperature NaN", func() []config.AgentConfig {
			a := validBase()
			a.Temperature = float32Ptr(float32(math.NaN()))
			return []config.AgentConfig{a}
		}, "temperature"},
		{"bad tool glob", func() []config.AgentConfig {
			a := validBase()
			a.Tools = []string{"[unclosed"}
			return []config.AgentConfig{a}
		}, "invalid tool glob"},
		{"empty tool pattern", func() []config.AgentConfig {
			a := validBase()
			a.Tools = []string{""}
			return []config.AgentConfig{a}
		}, "cannot be empty"},
		{"whitespace tool pattern", func() []config.AgentConfig {
			a := validBase()
			a.Tools = []string{"web fetch"}
			return []config.AgentConfig{a}
		}, "whitespace"},
		{"negative timeout", func() []config.AgentConfig {
			a := validBase()
			a.Timeout = -time.Second
			return []config.AgentConfig{a}
		}, "timeout"},
		{"negative max_concurrent", func() []config.AgentConfig {
			a := validBase()
			a.MaxConcurrent = -1
			return []config.AgentConfig{a}
		}, "max_concurrent"},
		{"rate_burst without interval", func() []config.AgentConfig {
			a := validBase()
			a.RateBurst = 4
			return []config.AgentConfig{a}
		}, "rate limit"},
		{"rate_interval without burst", func() []config.AgentConfig {
			a := validBase()
			a.RateInterval = 8 * time.Second
			return []config.AgentConfig{a}
		}, "rate limit"},
		{"negative rate_burst", func() []config.AgentConfig {
			a := validBase()
			a.RateBurst = -1
			a.RateInterval = 8 * time.Second
			return []config.AgentConfig{a}
		}, "rate_burst"},
		{"invalid memory", func() []config.AgentConfig {
			a := validBase()
			a.Memory = "global"
			return []config.AgentConfig{a}
		}, "memory"},
		{"invalid reply", func() []config.AgentConfig {
			a := validBase()
			a.Reply = "whisper"
			return []config.AgentConfig{a}
		}, "reply"},
		{"empty trigger missing event", func() []config.AgentConfig {
			a := validBase()
			a.Triggers = []config.AgentTriggerConfig{{}}
			return []config.AgentConfig{a}
		}, "event is required"},
		{"unsupported trigger event", func() []config.AgentConfig {
			a := validBase()
			a.Triggers = []config.AgentTriggerConfig{{Event: "part"}}
			return []config.AgentConfig{a}
		}, "unsupported event"},
		{"empty privmsg trigger", func() []config.AgentConfig {
			a := validBase()
			a.Triggers = []config.AgentTriggerConfig{{Event: "privmsg"}}
			return []config.AgentConfig{a}
		}, "privmsg trigger requires"},
		{"invalid regex in trigger", func() []config.AgentConfig {
			a := validBase()
			a.Triggers = []config.AgentTriggerConfig{{Match: "[unclosed("}}
			return []config.AgentConfig{a}
		}, "invalid match regexp"},
		{"command with whitespace", func() []config.AgentConfig {
			a := validBase()
			a.Triggers = []config.AgentTriggerConfig{{Command: "!foo bar"}}
			return []config.AgentConfig{a}
		}, "invalid command"},
		{"command on join trigger", func() []config.AgentConfig {
			a := validBase()
			a.Triggers = []config.AgentTriggerConfig{{Event: "join", Command: "!hi"}}
			return []config.AgentConfig{a}
		}, "command is only supported on privmsg"},
		{"match on join trigger", func() []config.AgentConfig {
			a := validBase()
			a.Triggers = []config.AgentTriggerConfig{{Event: "join", Match: "hi"}}
			return []config.AgentConfig{a}
		}, "match is only supported on privmsg and topic"},
		{"mode on privmsg trigger", func() []config.AgentConfig {
			a := validBase()
			a.Triggers = []config.AgentTriggerConfig{{Event: "privmsg", Command: "!op", Mode: "+o"}}
			return []config.AgentConfig{a}
		}, "mode is only supported on mode"},
		{"invalid mode syntax", func() []config.AgentConfig {
			a := validBase()
			a.Triggers = []config.AgentTriggerConfig{{Event: "mode", Mode: "o"}}
			return []config.AgentConfig{a}
		}, "invalid mode"},
		{"invalid from hostmask", func() []config.AgentConfig {
			a := validBase()
			a.Triggers = []config.AgentTriggerConfig{{Command: "!hi", From: []string{"not-a-hostmask"}}}
			return []config.AgentConfig{a}
		}, "invalid from hostmask"},
		{"invalid empty channel", func() []config.AgentConfig {
			a := validBase()
			a.Triggers = []config.AgentTriggerConfig{{Command: "!hi", Channels: []string{""}}}
			return []config.AgentConfig{a}
		}, "invalid channel"},
	}

	for _, tc := range badAgents {
		t.Run(tc.name, func(t *testing.T) {
			err := config.ValidateAgents(tc.build())
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}

	// Verify Configuration.Validate() invokes ValidateAgents.
	cfg := parseConfig(t)
	cfg.Agents = []config.AgentConfig{{Name: "bad name"}}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "[a-zA-Z0-9_-]+") {
		t.Fatalf("Configuration.Validate() missed invalid agent: %v", err)
	}

	// Verify exported ValidateHostmask and ParseRateLimit directly.
	if err := config.ValidateHostmask("nick!user@host"); err != nil {
		t.Fatalf("ValidateHostmask valid failed: %v", err)
	}
	if err := config.ValidateHostmask("badmask"); err == nil {
		t.Fatal("ValidateHostmask invalid should fail")
	}
	if b, d, err := config.ParseRateLimit("4/8s"); err != nil || b != 4 || d != 8*time.Second {
		t.Fatalf("ParseRateLimit(4/8s) = (%d, %s, %v)", b, d, err)
	}
	if _, _, err := config.ParseRateLimit("4/8s/2"); err == nil {
		t.Fatal("ParseRateLimit should reject extra slash")
	}
}

func TestConfigurationCloneDeepCopiesAgentsAndStoreConcurrency(t *testing.T) {
	orig := testConfig()
	orig.Agents = []config.AgentConfig{
		{
			Name:        "watcher",
			Temperature: float32Ptr(0.3),
			Delegate:    boolPtr(false),
			Tools:       []string{"web__fetch"},
			Triggers: []config.AgentTriggerConfig{
				{
					Event:     "privmsg",
					Match:     "https?://\\S+",
					Addressed: boolPtr(false),
					Private:   boolPtr(true),
					Channels:  []string{"#test"},
					From:      []string{"alice!*@*"},
				},
			},
		},
	}

	store := config.NewStore(orig)
	snap := store.Snapshot()

	// Mutate every nested pointer and slice on the snapshot.
	*snap.Agents[0].Temperature = 1.9
	*snap.Agents[0].Delegate = true
	snap.Agents[0].Tools[0] = "mutated_tool"
	*snap.Agents[0].Triggers[0].Addressed = true
	*snap.Agents[0].Triggers[0].Private = false
	snap.Agents[0].Triggers[0].Channels[0] = "#evil"
	snap.Agents[0].Triggers[0].From[0] = "mallory!*@*"

	fresh := store.Snapshot()
	a := fresh.Agents[0]
	if *a.Temperature != 0.3 || *a.Delegate != false || a.Tools[0] != "web__fetch" {
		t.Fatalf("agent mutation leaked into store: %+v", a)
	}
	tr := a.Triggers[0]
	if *tr.Addressed != false || *tr.Private != true || tr.Channels[0] != "#test" || tr.From[0] != "alice!*@*" {
		t.Fatalf("trigger mutation leaked into store: %+v", tr)
	}

	// Concurrent snapshot reads and updates must remain race-free.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				_ = store.Update(func(c *config.Configuration) error {
					c.Agents[0].Tools = append(c.Agents[0].Tools[:1], "search")
					return nil
				})
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				s := store.Snapshot()
				if got, ok := s.AgentByName("watcher"); !ok || len(got.Tools) == 0 {
					t.Errorf("unexpected agent snapshot: %+v ok=%v", got, ok)
				}
			}
		}()
	}
	wg.Wait()
}

func TestNoLegacyWatcherCLIFlags(t *testing.T) {
	forbidden := map[string]bool{
		"urlwatcher":       true,
		"urlwatchersilent": true,
		"urlwatchertools":  true,
		"opwatcher":        true,
	}
	for _, flag := range config.GetFlags() {
		for _, name := range flag.Names() {
			if forbidden[name] {
				t.Fatalf("unexpected legacy watcher CLI flag --%s present", name)
			}
		}
	}
}

func TestLegacyWatcherYAMLKeysRejected(t *testing.T) {
	for _, key := range []string{"urlwatcher", "urlwatchersilent", "opwatcher"} {
		t.Run("flat_"+key, func(t *testing.T) {
			yamlPath := writeYAML(t, key+": true\n")
			if _, err := parseConfigErr("--config", yamlPath); err == nil {
				t.Fatalf("expected error for removed YAML key %q", key)
			}
		})
		t.Run("nested_"+key, func(t *testing.T) {
			yamlPath := writeYAML(t, "bot:\n  "+key+": true\n")
			if _, err := parseConfigErr("--config", yamlPath); err == nil {
				t.Fatalf("expected error for removed nested YAML key bot.%s", key)
			}
		})
	}
}

func TestYAMLAgentsSamplingFieldsValidationAndClone(t *testing.T) {
	yamlPath := writeYAML(t, `
agents:
  tuned:
    model: "ollama/qwen3"
    top_p: 0.95
    top_k: 20
    min_p: 0.05
    presence_penalty: 1.5
  aliases-and-zeros:
    topp: 0
    topk: 0
    minp: 0
    presencepenalty: 0
  nulls:
    top_p: null
    top_k: null
    min_p: null
    presence_penalty: null
`)
	cfg := parseConfig(t, "--config", yamlPath)
	if len(cfg.Agents) != 3 {
		t.Fatalf("len(Agents) = %d, want 3", len(cfg.Agents))
	}

	tuned := cfg.Agents[0]
	if tuned.TopP == nil || *tuned.TopP != 0.95 {
		t.Fatalf("tuned.TopP = %v, want 0.95", tuned.TopP)
	}
	if tuned.TopK == nil || *tuned.TopK != 20 {
		t.Fatalf("tuned.TopK = %v, want 20", tuned.TopK)
	}
	if tuned.MinP == nil || *tuned.MinP != 0.05 {
		t.Fatalf("tuned.MinP = %v, want 0.05", tuned.MinP)
	}
	if tuned.PresencePenalty == nil || *tuned.PresencePenalty != 1.5 {
		t.Fatalf("tuned.PresencePenalty = %v, want 1.5", tuned.PresencePenalty)
	}

	zeros := cfg.Agents[1]
	if zeros.TopP == nil || *zeros.TopP != 0 ||
		zeros.TopK == nil || *zeros.TopK != 0 ||
		zeros.MinP == nil || *zeros.MinP != 0 ||
		zeros.PresencePenalty == nil || *zeros.PresencePenalty != 0 {
		t.Fatalf("explicit zero overrides must stay non-nil: %+v", zeros)
	}

	nulls := cfg.Agents[2]
	if nulls.TopP != nil || nulls.TopK != nil || nulls.MinP != nil || nulls.PresencePenalty != nil {
		t.Fatalf("null overrides must stay nil: %+v", nulls)
	}

	// Clone must isolate all sampling pointer fields.
	cloned := tuned.Clone()
	*cloned.TopP = 0.1
	*cloned.TopK = 1
	*cloned.MinP = 0.2
	*cloned.PresencePenalty = -1.0
	if *tuned.TopP != 0.95 || *tuned.TopK != 20 || *tuned.MinP != 0.05 || *tuned.PresencePenalty != 1.5 {
		t.Fatalf("Clone mutation leaked into original agent: %+v", tuned)
	}

	badYAML := []struct {
		name string
		yml  string
		want string
	}{
		{"duplicate top_p alias", "agents:\n  a:\n    top_p: 0.9\n    topp: 0.8\n", "duplicate setting"},
		{"duplicate top_k alias", "agents:\n  a:\n    top_k: 40\n    topk: 20\n", "duplicate setting"},
		{"duplicate min_p alias", "agents:\n  a:\n    min_p: 0.1\n    minp: 0.2\n", "duplicate setting"},
		{"duplicate presence_penalty alias", "agents:\n  a:\n    presence_penalty: 0.5\n    presencepenalty: 1\n", "duplicate setting"},
		{"out of range top_p", "agents:\n  a:\n    top_p: 1.5\n", "invalid top_p"},
		{"negative top_k", "agents:\n  a:\n    top_k: -1\n", "invalid top_k"},
		{"float top_k", "agents:\n  a:\n    top_k: 1.5\n", "must be an integer"},
		{"out of range min_p", "agents:\n  a:\n    min_p: -0.1\n", "invalid min_p"},
		{"out of range presence_penalty", "agents:\n  a:\n    presence_penalty: 2.5\n", "invalid presence_penalty"},
		{"NaN top_p", "agents:\n  a:\n    top_p: .nan\n", "invalid top_p"},
	}
	for _, tc := range badYAML {
		t.Run(tc.name, func(t *testing.T) {
			p := writeYAML(t, tc.yml)
			if _, err := parseConfigErr("--config", p); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestValidateRejectsBlankToolDir(t *testing.T) {
	for _, dirs := range [][]string{{""}, {"/srv/tools", ""}, {"  "}} {
		cfg := parseConfig(t)
		cfg.Bot.ToolDirs = dirs
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "tooldir") {
			t.Errorf("Validate() with tooldir %q = %v, want a tooldir error", dirs, err)
		}
	}
	cfg := parseConfig(t)
	cfg.Bot.ToolDirs = []string{"/srv/tools"}
	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate() rejected a normal tooldir: %v", err)
	}
	if _, err := parseConfigErr("--tooldir", "/srv/tools,"); err == nil || !strings.Contains(err.Error(), "tooldir") {
		t.Errorf("CLI trailing comma tooldir err = %v, want a tooldir error", err)
	}
	t.Setenv("SOULSHACK_TOOLDIR", "/srv/tools,")
	if _, err := parseConfigErr(); err == nil || !strings.Contains(err.Error(), "tooldir") {
		t.Errorf("env trailing comma tooldir err = %v, want a tooldir error", err)
	}
}

func TestValidateRejectsChannelWithoutPrefix(t *testing.T) {
	cfg := parseConfig(t)
	cfg.Server.Server = "irc.example.com"
	cfg.Server.Port = 6667
	cfg.Server.Nick = "bot"

	badChannels := []string{
		"soulshack",
		"#",
		"&",
		" #soulshack",
		"#soulshack ",
		"#a b",
		"#a,b",
		"#a\r\nQUIT",
		"#a\x00b",
		"#a\x07b",
	}
	for _, bad := range badChannels {
		cfg.Server.Channel = bad
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "invalid channel") {
			t.Errorf("Validate() with Server.Channel %q = %v, want an invalid channel error", bad, err)
		}
		trig := config.AgentTriggerConfig{Event: "privmsg", Command: "!x", Channels: []string{bad}}
		if err := config.ValidateAgentTrigger(trig); err == nil || !strings.Contains(err.Error(), "invalid channel") {
			t.Errorf("ValidateAgentTrigger() with channel %q = %v, want an invalid channel error", bad, err)
		}
	}

	for _, ok := range []string{"#soulshack", "&local", "+modeless", "!12345chan", ""} {
		cfg.Server.Channel = ok
		if err := cfg.Validate(); err != nil && strings.Contains(err.Error(), "invalid channel") {
			t.Errorf("Validate() rejected channel %q: %v", ok, err)
		}
		if ok != "" {
			trig := config.AgentTriggerConfig{Event: "privmsg", Command: "!x", Channels: []string{ok}}
			if err := config.ValidateAgentTrigger(trig); err != nil {
				t.Errorf("ValidateAgentTrigger() rejected valid channel %q: %v", ok, err)
			}
		}
	}
}

func TestValidateRateLimitNegativeErrorDoesNotSuggestZero(t *testing.T) {
	if err := config.ValidateRateLimit(-1, 5*time.Second); err == nil || strings.Contains(err.Error(), "at least 0") {
		t.Fatalf("ValidateRateLimit(-1, 5s) = %v, want positive-only message", err)
	}
	if err := config.ValidateRateLimit(4, -time.Second); err == nil || strings.Contains(err.Error(), "non-negative") {
		t.Fatalf("ValidateRateLimit(4, -1s) = %v, want positive-only message", err)
	}
}

func TestAgentTriggerRejectsFiltersThatCannotApply(t *testing.T) {
	yes := true
	for name, trigger := range map[string]config.AgentTriggerConfig{
		"target_self on topic":   {Event: "topic", TargetSelf: true},
		"target_self on privmsg": {Event: "privmsg", Command: "!x", TargetSelf: true},
		"private on join":        {Event: "join", Private: &yes},
		"private on mode":        {Event: "mode", Private: &yes},
		"private on topic":       {Event: "topic", Private: &yes},
		"private with channels":  {Event: "privmsg", Command: "!x", Private: &yes, Channels: []string{"#a"}},
	} {
		if err := config.ValidateAgentTrigger(trigger); err == nil {
			t.Errorf("%s: accepted a filter that can never apply", name)
		}
	}
	for name, trigger := range map[string]config.AgentTriggerConfig{
		"target_self on join": {Event: "join", TargetSelf: true},
		"target_self on mode": {Event: "mode", TargetSelf: true},
		"private privmsg":     {Event: "privmsg", Command: "!x", Private: &yes},
	} {
		if err := config.ValidateAgentTrigger(trigger); err != nil {
			t.Errorf("%s: rejected a valid trigger: %v", name, err)
		}
	}
}
