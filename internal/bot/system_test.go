package bot_test

import (
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/subagent"

	"pkdindustries/soulshack/internal/bot"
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
