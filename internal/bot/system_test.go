package bot_test

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/subagent"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/urfave/cli/v3"

	"pkdindustries/soulshack/internal/bot"
	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/llm"
	mocktest "pkdindustries/soulshack/internal/testutil"
)

func TestNewSystemLoadsUnsandboxedTools(t *testing.T) {
	for _, atStartup := range []bool{true, false} {
		name := "runtime"
		if atStartup {
			name = "startup"
		}
		t.Run(name, func(t *testing.T) {
			cfg := mocktest.DefaultTestConfig()
			cfg.Bot.Sandbox = false
			if atStartup {
				cfg.Bot.Tools = []string{"bash"}
			}
			sys, err := bot.NewSystem(cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { sys.GetMemory().Close() })
			registry := sys.GetToolRegistry()
			if !atStartup {
				if _, err := registry.LoadToolAuto("bash"); err != nil {
					t.Fatal(err)
				}
			}
			if _, ok := registry.Get("bash"); !ok {
				t.Fatal("bash was not loaded with sandboxing disabled")
			}
		})
	}
}

func TestNewSystemOffersSpawningOnlyWhenEnabled(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		name := "disabled"
		if enabled {
			name = "enabled"
		}
		t.Run(name, func(t *testing.T) {
			cfg := mocktest.DefaultTestConfig()
			cfg.Bot.Subagents = enabled

			sys, err := bot.NewSystem(cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { sys.GetMemory().Close() })

			offered := false
			for _, tool := range sys.GetToolRegistry().All() {
				if tool.GetName() == subagent.ToolName {
					offered = true
				}
			}
			if offered != enabled {
				t.Fatalf("subagents %v but the spawning tool offered = %v", enabled, offered)
			}
			if agents := sys.GetAgents(); (agents != nil) != enabled {
				t.Fatalf("subagents %v but the agent tracker = %v", enabled, agents)
			}
		})
	}
}

func TestNewSystemRefusesMaxContextBelowTheMinimum(t *testing.T) {
	cfg := mocktest.DefaultTestConfig()
	cfg.Bot.Sandbox = false
	cfg.Session.MaxContext = 1000
	sys, err := bot.NewSystem(cfg)
	if err == nil {
		sys.GetMemory().Close()
		t.Fatal("started with a maxcontext no turn fits in")
	}
	if !strings.Contains(err.Error(), "maxcontext 1000 is below") {
		t.Fatalf("error = %v", err)
	}
}

func TestNewSystemDefaultToolsAreOptIn(t *testing.T) {
	cfg := mocktest.DefaultTestConfig()
	cfg.Bot.Sandbox = false
	sys, err := bot.NewSystem(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sys.GetMemory().Close() })

	if got := sys.GetToolRegistry().All(); len(got) != 0 {
		names := make([]string, len(got))
		for i, tool := range got {
			names[i] = tool.GetName()
		}
		t.Fatalf("expected no default active tools, got %v", names)
	}

	// Both view_image and irc__* remain loadable on opt-in.
	for _, name := range []string{"view_image", "irc__names", "irc__op"} {
		if _, err := sys.GetToolRegistry().LoadToolAuto(name); err != nil {
			t.Fatalf("LoadToolAuto(%s): %v", name, err)
		}
		if _, ok := sys.GetToolRegistry().Get(name); !ok {
			t.Fatalf("%s was not registered after LoadToolAuto", name)
		}
	}
}

func TestNewSystemTrackerActiveForYAMLAgentsEvenWhenSubagentsDisabled(t *testing.T) {
	noDelegate := false
	cfg := mocktest.DefaultTestConfig()
	cfg.Bot.Sandbox = false
	cfg.Bot.Subagents = false
	cfg.Agents = []config.AgentConfig{
		{
			Name:        "url-watcher",
			Description: "Summarizes URLs",
			Delegate:    &noDelegate,
			Triggers:    []config.AgentTriggerConfig{{Match: "^https?://"}},
		},
	}

	sys, err := bot.NewSystem(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sys.Close(t.Context()) })

	if sys.GetAgents() == nil {
		t.Fatal("expected agent tracker to be initialized when cfg.Agents is non-empty")
	}
	if _, ok := sys.GetToolRegistry().Get(subagent.ToolName); ok {
		t.Fatal("spawn_agent must not be registered when Subagents=false")
	}
	if _, ok := sys.GetToolRegistry().Get("list_agents"); ok {
		t.Fatal("list_agents must not be registered when Subagents=false")
	}
}

func TestNewSystemPassesDelegatablePresetsToSpawnAgentDescription(t *testing.T) {
	noDelegate := false
	cfg := mocktest.DefaultTestConfig()
	cfg.Bot.Sandbox = false
	cfg.Bot.Subagents = true
	cfg.Agents = []config.AgentConfig{
		{Name: "researcher", Description: "Deep research specialist"},
		{Name: "watcher", Description: "Trigger only", Delegate: &noDelegate},
	}

	sys, err := bot.NewSystem(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sys.Close(t.Context()) })

	spawner, ok := sys.GetToolRegistry().Get(subagent.ToolName)
	if !ok {
		t.Fatal("spawn_agent not registered")
	}
	desc := spawner.GetSchema().Description()
	if !strings.Contains(desc, "researcher: Deep research specialist") {
		t.Fatalf("spawn_agent description missing delegatable preset: %s", desc)
	}
	if strings.Contains(desc, "watcher") {
		t.Fatalf("spawn_agent description leaked delegate:false preset: %s", desc)
	}
}

func TestExampleChatbotYAMLAndCommentedAgentsValidateCleanly(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "examples", "chatbot.yml"))
	if err != nil {
		t.Fatalf("read examples/chatbot.yml: %v", err)
	}

	parseFile := func(path string) (*config.Configuration, error) {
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
		err := cmd.Run(context.Background(), []string{"soulshack", "--config", path})
		return got, err
	}

	// 1. As-is example config must parse and validate cleanly.
	if _, err := parseFile(filepath.Join("..", "..", "examples", "chatbot.yml")); err != nil {
		t.Fatalf("examples/chatbot.yml failed validation: %v", err)
	}

	// 2. Uncommenting the agents: block must also parse and validate cleanly with the 4 examples.
	lines := strings.Split(string(raw), "\n")
	inAgents := false
	for i, line := range lines {
		if line == "# agents:" {
			inAgents = true
		}
		if inAgents {
			if strings.HasPrefix(line, "# ===") {
				inAgents = false
				continue
			}
			if line == "#" {
				lines[i] = ""
			} else if strings.HasPrefix(line, "# ") {
				lines[i] = strings.TrimPrefix(line, "# ")
			}
		}
	}
	uncommented := filepath.Join(t.TempDir(), "chatbot-agents.yml")
	if err := os.WriteFile(uncommented, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := parseFile(uncommented)
	if err != nil {
		t.Fatalf("uncommented agents block in examples/chatbot.yml failed validation: %v", err)
	}
	wantNames := []string{"url-watcher", "op-watcher", "github-pr", "researcher"}
	if len(cfg.Agents) != len(wantNames) {
		t.Fatalf("got %d agents, want %d: %+v", len(cfg.Agents), len(wantNames), cfg.Agents)
	}
	for i, want := range wantNames {
		if cfg.Agents[i].Name != want {
			t.Errorf("agent[%d].Name = %q, want %q", i, cfg.Agents[i].Name, want)
		}
	}
}

func writeTestShellTool(t *testing.T, dir, filename, schemaTitle string) string {
	t.Helper()
	p := filepath.Join(dir, filename)
	script := `#!/bin/sh
if [ "$1" = "--schema" ]; then
  printf '{"title":"` + schemaTitle + `","description":"test tool","type":"object","properties":{"url":{"type":"string"}}}\n'
  exit 0
fi
printf 'ok\n'
`
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestNewSystemResolvesAgentToolPaths(t *testing.T) {
	dir := t.TempDir()
	sharedTool := writeTestShellTool(t, dir, "urltool", "url_summary")
	privateTool := writeTestShellTool(t, dir, "secret_fetcher.sh", "fetch_secret")
	symlinkTool := filepath.Join(dir, "urltool-link")
	if err := os.Symlink(sharedTool, symlinkTool); err != nil {
		t.Fatal(err)
	}

	t.Run("reuses tool already loaded in bot.tool including via symlink or cleaned path", func(t *testing.T) {
		cfg := mocktest.DefaultTestConfig()
		cfg.Bot.Sandbox = false
		cfg.Bot.Tools = []string{sharedTool}
		cfg.Agents = []config.AgentConfig{
			{
				Name:  "url-watcher",
				Tools: []string{sharedTool},
			},
			{
				Name:  "url-watcher-symlink",
				Tools: []string{symlinkTool},
			},
			{
				Name:  "url-watcher-unclean",
				Tools: []string{filepath.Join(dir, ".", "urltool")},
			},
		}

		sys, err := bot.NewSystem(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sys.Close(t.Context()) })

		live := sys.GetConfig()
		for _, name := range []string{"url-watcher", "url-watcher-symlink", "url-watcher-unclean"} {
			agent, ok := live.AgentByName(name)
			if !ok {
				t.Fatalf("missing agent %q", name)
			}
			if !slices.Equal(agent.Tools, []string{"urltool__url_summary"}) {
				t.Fatalf("agent %q tools = %v, want [urltool__url_summary]", name, agent.Tools)
			}
			reg := sys.GetAgentToolRegistry(name)
			if err := llm.ValidateSubagentToolsRestricted(reg, agent.Tools, true); err != nil {
				t.Fatalf("ValidateSubagentToolsRestricted(%q): %v", name, err)
			}
			if reg != sys.GetToolRegistry() {
				t.Fatalf("agent %q unexpectedly allocated a separate agent registry", name)
			}
		}
	})

	t.Run("loads agent-only tool paths without exposing them to main bot or other agents", func(t *testing.T) {
		cfg := mocktest.DefaultTestConfig()
		cfg.Bot.Sandbox = false
		cfg.Bot.Tools = []string{sharedTool}
		cfg.Agents = []config.AgentConfig{
			{
				Name:  "private-agent",
				Tools: []string{privateTool},
			},
			{
				Name:  "second-private-agent",
				Tools: []string{privateTool, sharedTool},
			},
			{
				Name:  "wildcard-agent",
				Tools: []string{"*"},
			},
		}

		sys, err := bot.NewSystem(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sys.Close(t.Context()) })

		// Main bot must not see the agent-only tool.
		if _, ok := sys.GetToolRegistry().Get("secret_fetcher__fetch_secret"); ok {
			t.Fatal("agent-only tool leaked into main bot ToolRegistry")
		}
		if _, ok := sys.GetToolRegistry().Get("urltool__url_summary"); !ok {
			t.Fatal("bot tool missing from main ToolRegistry")
		}

		// private-agent gets its resolved tool and can validate against its agent registry.
		live := sys.GetConfig()
		priv, ok := live.AgentByName("private-agent")
		if !ok {
			t.Fatal("missing private-agent")
		}
		if !slices.Equal(priv.Tools, []string{"secret_fetcher__fetch_secret"}) {
			t.Fatalf("private-agent tools = %v, want [secret_fetcher__fetch_secret]", priv.Tools)
		}
		if err := llm.ValidateSubagentToolsRestricted(sys.GetAgentToolRegistry("private-agent"), priv.Tools, true); err != nil {
			t.Fatalf("private-agent validation failed: %v", err)
		}

		// second-private-agent gets both the shared agent-only tool and the bot tool.
		second, ok := live.AgentByName("second-private-agent")
		if !ok {
			t.Fatal("missing second-private-agent")
		}
		if !slices.Equal(second.Tools, []string{"secret_fetcher__fetch_secret", "urltool__url_summary"}) {
			t.Fatalf("second-private-agent tools = %v", second.Tools)
		}
		if err := llm.ValidateSubagentToolsRestricted(sys.GetAgentToolRegistry("second-private-agent"), second.Tools, true); err != nil {
			t.Fatalf("second-private-agent validation failed: %v", err)
		}

		// wildcard-agent did not declare any agent-only path, so it only sees the main bot registry.
		if reg := sys.GetAgentToolRegistry("wildcard-agent"); reg != sys.GetToolRegistry() {
			t.Fatal("wildcard-agent should use main bot registry and not inherit another agent's private tools")
		}
	})

	t.Run("missing agent tool path fails closed on validation", func(t *testing.T) {
		missing := filepath.Join(dir, "does-not-exist")
		cfg := mocktest.DefaultTestConfig()
		cfg.Bot.Sandbox = false
		cfg.Agents = []config.AgentConfig{
			{
				Name:  "broken-agent",
				Tools: []string{missing},
			},
		}

		sys, err := bot.NewSystem(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sys.Close(t.Context()) })

		broken, ok := sys.GetConfig().AgentByName("broken-agent")
		if !ok {
			t.Fatal("missing broken-agent")
		}
		if !slices.Equal(broken.Tools, []string{missing}) {
			t.Fatalf("broken-agent tools = %v, want [%s]", broken.Tools, missing)
		}
		if err := llm.ValidateSubagentToolsRestricted(sys.GetAgentToolRegistry("broken-agent"), broken.Tools, true); err == nil {
			t.Fatal("expected broken agent tool path to fail validation")
		}
	})
}

// writeEchoShellTool writes a shell tool whose --execute output is reply.
func writeEchoShellTool(t *testing.T, path, schemaTitle, reply string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		`if [ "$1" = "--schema" ]; then` + "\n" +
		`  printf '{"title":"` + schemaTitle + `","description":"test tool","type":"object","properties":{}}\n'` + "\n" +
		"  exit 0\nfi\n" +
		"printf '" + reply + "\\n'\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// Each agent's path-loaded tools live in its own registry: a glob never reaches another
// agent's private tool, and same-named private tools do not replace each other.
func TestAgentPrivateToolsAreIsolatedPerAgent(t *testing.T) {
	dir := t.TempDir()
	alphaTool := writeEchoShellTool(t, filepath.Join(dir, "alpha", "search.sh"), "search", "alpha-ran")
	betaTool := writeEchoShellTool(t, filepath.Join(dir, "beta", "search.sh"), "search", "beta-ran")
	adminTool := writeEchoShellTool(t, filepath.Join(dir, "admin", "bravo.sh"), "run", "bravo-ran")

	cfg := mocktest.DefaultTestConfig()
	cfg.Bot.Sandbox = false
	cfg.Agents = []config.AgentConfig{
		{Name: "alpha", Tools: []string{alphaTool, "*"}},
		{Name: "beta", Tools: []string{betaTool}},
		{Name: "admin-only", Tools: []string{adminTool}},
	}
	sys, err := bot.NewSystem(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sys.Close(t.Context()) })

	alpha, beta, admin := sys.GetAgentToolRegistry("alpha"), sys.GetAgentToolRegistry("Beta"), sys.GetAgentToolRegistry("admin-only")
	if alpha == beta || alpha == admin || alpha == sys.GetToolRegistry() {
		t.Fatal("agents with private tools must each get their own registry")
	}
	if _, ok := alpha.Get("bravo__run"); ok {
		t.Fatal("alpha's registry exposes admin-only's private tool")
	}
	if _, ok := admin.Get("search__search"); ok {
		t.Fatal("admin-only's registry exposes another agent's private tool")
	}

	run := func(reg *tools.ToolRegistry) string {
		t.Helper()
		tool, ok := reg.Get("search__search")
		if !ok {
			t.Fatal("search__search missing from the agent's own registry")
		}
		out, err := tool.Execute(t.Context(), map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	if got := run(alpha); got != "alpha-ran" {
		t.Fatalf("alpha's search ran %q, want its own script", got)
	}
	if got := run(beta); got != "beta-ran" {
		t.Fatalf("beta's search ran %q, want its own script", got)
	}
}

func captureDefaultLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(orig) })
	return &buf
}

func TestAgentToolNameCollisionWarnsRegardlessOfSpecOrder(t *testing.T) {
	dir := t.TempDir()
	mainTool := writeEchoShellTool(t, filepath.Join(dir, "main", "search.sh"), "search", "main-ran")
	privA := writeEchoShellTool(t, filepath.Join(dir, "privA", "search.sh"), "search", "privA-ran")
	privB := writeEchoShellTool(t, filepath.Join(dir, "privB", "search.sh"), "search", "privB-ran")

	cases := []struct {
		name       string
		botTools   []string
		agentTools []string
		wantRun    string
	}{
		{
			name:       "main before private path",
			botTools:   []string{mainTool},
			agentTools: []string{mainTool, privA},
			wantRun:    "privA-ran",
		},
		{
			name:       "private path before main path",
			botTools:   []string{mainTool},
			agentTools: []string{privA, mainTool},
			wantRun:    "privA-ran",
		},
		{
			name:       "private path before bare tool name",
			botTools:   []string{mainTool},
			agentTools: []string{privA, "search__search"},
			wantRun:    "privA-ran",
		},
		{
			name:       "two private paths with same tool name",
			agentTools: []string{privA, privB},
			wantRun:    "privB-ran",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureDefaultLogs(t)
			cfg := mocktest.DefaultTestConfig()
			cfg.Bot.Sandbox = false
			cfg.Bot.Tools = tc.botTools
			cfg.Agents = []config.AgentConfig{
				{Name: "alpha", Tools: tc.agentTools},
			}
			sys, err := bot.NewSystem(cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sys.Close(t.Context()) })

			logged := logs.String()
			if !strings.Contains(logged, "agent_tool_name_collision") {
				t.Fatalf("expected agent_tool_name_collision warning in logs:\n%s", logged)
			}
			if !strings.Contains(logged, "tool_errors=1") {
				t.Fatalf("expected tool_errors=1 in startup summary:\n%s", logged)
			}

			tool, ok := sys.GetAgentToolRegistry("alpha").Get("search__search")
			if !ok {
				t.Fatal("search__search missing from alpha's registry")
			}
			out, err := tool.Execute(t.Context(), map[string]any{})
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.TrimSpace(out); got != tc.wantRun {
				t.Fatalf("search__search ran %q, want %q", got, tc.wantRun)
			}
		})
	}
}

func TestNewSystemWarnsOnUnsatisfiableAgentTools(t *testing.T) {
	logs := captureDefaultLogs(t)
	cfg := mocktest.DefaultTestConfig()
	cfg.Bot.Sandbox = false
	cfg.Agents = []config.AgentConfig{
		{Name: "starved", Tools: []string{"nonexistent__tool"}},
	}
	sys, err := bot.NewSystem(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sys.Close(t.Context()) })

	logged := logs.String()
	if !strings.Contains(logged, "agent_tools_unsatisfiable") {
		t.Fatalf("expected agent_tools_unsatisfiable warning in logs:\n%s", logged)
	}
	if !strings.Contains(logged, "tool_errors=1") {
		t.Fatalf("expected tool_errors=1 in startup summary:\n%s", logged)
	}
}
