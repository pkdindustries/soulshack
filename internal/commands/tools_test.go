package commands

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/subagent"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"pkdindustries/soulshack/internal/config"
	"pkdindustries/soulshack/internal/llm"
	"pkdindustries/soulshack/internal/subagents"
	mocktest "pkdindustries/soulshack/internal/testutil"
)

func TestToolsCommand_ListEmpty(t *testing.T) {
	mockSys := mocktest.NewMockSystem(t)
	// Registry is empty by default

	ctx := mocktest.NewTurnContext(t, mockSys, "test").
		WithArgs("/tools", "list")

	cmd := &ToolsCommand{}
	cmd.Execute(ctx.Turn())

	if ctx.ReplyCount() != 1 {
		t.Fatalf("expected 1 reply, got %d", ctx.ReplyCount())
	}
	if !strings.Contains(ctx.LastReply(), "No tools") {
		t.Errorf("expected 'No tools' message, got: %s", ctx.LastReply())
	}
}

func TestToolsCommand_ListTools(t *testing.T) {
	mockSys := mocktest.NewMockSystem(t)

	// Register and load a mock tool with full namespaced name
	mockSys.ToolRegistry.RegisterNative("native__test_tool", func() tools.Tool {
		return &mockTool{name: "native__test_tool"}
	})
	// LoadToolAuto instantiates the native tool from the factory
	mockSys.ToolRegistry.LoadToolAuto("native__test_tool")

	ctx := mocktest.NewTurnContext(t, mockSys, "test").
		WithArgs("/tools", "list")

	cmd := &ToolsCommand{}
	cmd.Execute(ctx.Turn())

	if ctx.ReplyCount() != 1 {
		t.Fatalf("expected 1 reply, got %d", ctx.ReplyCount())
	}
	// Tools are grouped by namespace; native tools are prefixed with "native__"
	if !strings.Contains(ctx.LastReply(), "native") {
		t.Errorf("expected tool list to contain namespace 'native', got: %s", ctx.LastReply())
	}
}

func TestToolsCommand_BareListsTools(t *testing.T) {
	mockSys := mocktest.NewMockSystem(t)
	mockSys.ToolRegistry.Register(&mockTool{name: "bash"})

	ctx := mocktest.NewTurnContext(t, mockSys, "test").
		WithArgs("/tools")

	(&ToolsCommand{}).Execute(ctx.Turn())

	if got := ctx.LastReply(); !strings.Contains(got, "other (1 tool)") {
		t.Fatalf("bare /tools = %q, want tool summary", got)
	}

	ctx.WithArgs("/tools", "list", "other")
	(&ToolsCommand{}).Execute(ctx.Turn())
	if got := ctx.LastReply(); got != "bash" {
		t.Fatalf("/tools list other = %q, want %q", got, "bash")
	}
}

func TestToolsCommand_RemoveExactAndNamespace(t *testing.T) {
	mockSys := mocktest.NewMockSystem(t)
	mockSys.ToolRegistry.Register(&mockTool{name: "bash"})
	mockSys.ToolRegistry.Register(&mockTool{name: "irc__op"})
	mockSys.ToolRegistry.Register(&mockTool{name: "irc__names"})

	// Exact removal of a non-namespaced tool.
	ctx := mocktest.NewTurnContext(t, mockSys, "test").
		WithAdmin(true).
		WithArgs("/tools", "remove", "bash")
	(&ToolsCommand{}).Execute(ctx.Turn())
	if got := ctx.LastReply(); got != "Removed: bash" {
		t.Fatalf("remove bash reply = %q, want %q", got, "Removed: bash")
	}
	if _, ok := mockSys.ToolRegistry.Get("bash"); ok {
		t.Fatal("bash was not removed")
	}

	// Namespace removal still works for a bare namespace name.
	ctx.WithArgs("/tools", "remove", "irc")
	(&ToolsCommand{}).Execute(ctx.Turn())
	if got := ctx.LastReply(); got != "Removed: irc" {
		t.Fatalf("remove irc reply = %q, want %q", got, "Removed: irc")
	}
	if len(mockSys.ToolRegistry.All()) != 0 {
		t.Fatalf("expected all irc tools removed, remaining: %d", len(mockSys.ToolRegistry.All()))
	}
}

func TestToolsCommand_AddRequiresAdmin(t *testing.T) {
	mockSys := mocktest.NewMockSystem(t)

	ctx := mocktest.NewTurnContext(t, mockSys, "test").
		WithAdmin(false).
		WithArgs("/tools", "add", "/some/path")

	cmd := &ToolsCommand{}
	cmd.Execute(ctx.Turn())

	if ctx.ReplyCount() != 1 {
		t.Fatalf("expected 1 reply, got %d", ctx.ReplyCount())
	}
	if !strings.Contains(ctx.LastReply(), "permission") {
		t.Errorf("expected permission error, got: %s", ctx.LastReply())
	}
}

func TestToolsCommand_RemoveRequiresAdmin(t *testing.T) {
	mockSys := mocktest.NewMockSystem(t)

	ctx := mocktest.NewTurnContext(t, mockSys, "test").
		WithAdmin(false).
		WithArgs("/tools", "remove", "some_tool")

	cmd := &ToolsCommand{}
	cmd.Execute(ctx.Turn())

	if ctx.ReplyCount() != 1 {
		t.Fatalf("expected 1 reply, got %d", ctx.ReplyCount())
	}
	if !strings.Contains(ctx.LastReply(), "permission") {
		t.Errorf("expected permission error, got: %s", ctx.LastReply())
	}
}

// mockTool implements tools.Tool for testing
type mockTool struct {
	name string
}

func (t *mockTool) GetName() string                                             { return t.name }
func (t *mockTool) GetSchema() *schema.ToolSchema                               { return nil }
func (t *mockTool) GetType() string                                             { return "native" }
func (t *mockTool) GetSource() string                                           { return "test" }
func (t *mockTool) Execute(_ context.Context, _ map[string]any) (string, error) { return "", nil }

var _ tools.Tool = (*mockTool)(nil)

func TestToolsCommand_AddRefusesToolsThatOutgrowMaxContext(t *testing.T) {
	mockSys := mocktest.NewMockSystem(t)
	mockSys.ToolRegistry = tools.NewToolRegistry([]tools.Tool{}, tools.WithUnsafeNoSandbox(), tools.WithNativeTools())
	least := llm.MinContext(mockSys.GetConfig(), mockSys.GetToolRegistry())
	mocktest.SetConfig(t, mockSys, func(c *config.Configuration) { c.Session.MaxContext = least })

	ctx := mocktest.NewTurnContext(t, mockSys, "test").
		WithAdmin(true).
		WithArgs("/tools", "add", "bash")
	(&ToolsCommand{}).Execute(ctx.Turn())

	if !strings.HasPrefix(ctx.LastReply(), "Not added:") {
		t.Fatalf("reply = %q", ctx.LastReply())
	}
	if _, ok := mockSys.ToolRegistry.Get("bash"); ok {
		t.Fatal("the refused tool stayed loaded")
	}
}

func TestToolsCommand_Reload(t *testing.T) {
	for _, rejected := range []bool{true, false} {
		name := "fits"
		if rejected {
			name = "over budget"
		}
		t.Run(name, func(t *testing.T) {
			sys := mocktest.NewMockSystem(t)
			registry := sys.ToolRegistry
			defer registry.Close()
			description, reply := "Look up a value.", "original"
			registry.RegisterNative("example__lookup", func() tools.Tool {
				return lookupTool(description, reply)
			})
			if _, err := registry.LoadToolAuto("example__lookup"); err != nil {
				t.Fatal(err)
			}
			original, _ := registry.Get("example__lookup")
			least := llm.MinContext(sys.GetConfig(), registry)
			mocktest.SetConfig(t, sys, func(c *config.Configuration) { c.Session.MaxContext = least })
			reply = "replacement"
			if rejected {
				description = strings.Repeat("Large replacement schema. ", 1000)
			}

			ctx := mocktest.NewTurnContext(t, sys, "test").
				WithAdmin(true).
				WithArgs("/tools", "add", "example__lookup")
			(&ToolsCommand{}).Execute(ctx.Turn())

			prefix, want := "Added:", "replacement"
			if rejected {
				prefix, want = "Not added:", "original"
			}
			if !strings.HasPrefix(ctx.LastReply(), prefix) {
				t.Fatalf("reply = %q, want %q", ctx.LastReply(), prefix)
			}
			loaded, ok := registry.Get("example__lookup")
			if !ok {
				t.Fatal("reload removed the working tool")
			}
			if (loaded == original) != rejected {
				t.Fatalf("original instance retained = %t, want %t", loaded == original, rejected)
			}
			if got, err := loaded.Execute(context.Background(), nil); err != nil || got != want {
				t.Fatalf("tool result = %q, %v; want %q", got, err, want)
			}
		})
	}
}

func TestToolsCommand_ReloadSeesChangesWhileLoading(t *testing.T) {
	for _, update := range []string{"tools", "config"} {
		t.Run(update, func(t *testing.T) {
			sys := mocktest.NewMockSystem(t)
			registry := sys.ToolRegistry
			defer registry.Close()
			original := lookupTool("Look up a value.", "original")
			registry.Register(original)
			least := llm.MinContext(sys.GetConfig(), registry)
			mocktest.SetConfig(t, sys, func(c *config.Configuration) { c.Session.MaxContext = least })

			loading, resume := make(chan struct{}), make(chan struct{})
			registry.RegisterNative("example__lookup", func() tools.Tool {
				close(loading)
				<-resume
				return lookupTool("Look up a value.", "replacement")
			})
			ctx := mocktest.NewTurnContext(t, sys, "test").
				WithAdmin(true).
				WithArgs("/tools", "add", "example__lookup")
			done := make(chan struct{})
			go func() {
				defer close(done)
				(&ToolsCommand{}).Execute(ctx.Turn())
			}()
			<-loading
			// The old instance stays visible mid-load.
			visible, _ := registry.Get("example__lookup")
			unrelated := &tools.Func{Name: "other__tool", Desc: strings.Repeat("An unrelated tool. ", 1000)}
			if update == "tools" {
				registry.Register(unrelated)
			} else {
				mocktest.SetConfig(t, sys, func(c *config.Configuration) {
					c.Bot.Prompt = strings.Repeat("A larger prompt. ", 1000)
				})
			}
			close(resume)
			<-done

			if !strings.HasPrefix(ctx.LastReply(), "Not added:") {
				t.Fatalf("reply = %q", ctx.LastReply())
			}
			if current, _ := registry.Get("example__lookup"); current != original || visible != original {
				t.Fatal("the original was replaced during a rejected load")
			}
			if update == "tools" {
				if current, _ := registry.Get("other__tool"); current != unrelated {
					t.Fatal("rejected load reverted an unrelated registry update")
				}
			} else if !strings.HasPrefix(sys.GetConfig().Bot.Prompt, "A larger prompt.") {
				t.Fatal("rejected load reverted an unrelated config update")
			}
		})
	}
}

func TestToolsCommand_MCPReloadPreservesClientLifecycle(t *testing.T) {
	for _, rejected := range []bool{true, false} {
		name := "fits"
		if rejected {
			name = "over budget"
		}
		t.Run(name, func(t *testing.T) {
			server := mcp.NewServer(&mcp.Implementation{Name: "tools-test", Version: "1"}, nil)
			setDescription := func(description string) {
				server.AddTool(&mcp.Tool{
					Name: "lookup", Description: description,
					InputSchema: map[string]any{"type": "object"},
				}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "still usable"}}}, nil
				})
			}
			setDescription("Look up a value.")
			var closed atomic.Int32
			handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
			httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.Header.Get("Mcp-Session-Id") == "" {
					active := 0
					for range server.Sessions() {
						active++
					}
					if active > 1 {
						t.Errorf("live reload started before its trial client closed: %d active sessions", active)
					}
				}
				if r.Method == http.MethodDelete {
					closed.Add(1)
				}
				handler.ServeHTTP(w, r)
			}))
			defer func() {
				httpServer.CloseClientConnections()
				httpServer.Close()
			}()
			data, err := json.Marshal(tools.MCPServersConfig{MCPServers: map[string]tools.MCPConfig{
				"example": {Transport: "streamable", URL: httpServer.URL},
			}})
			if err != nil {
				t.Fatal(err)
			}
			configPath := filepath.Join(t.TempDir(), "mcp.json")
			if err := os.WriteFile(configPath, data, 0600); err != nil {
				t.Fatal(err)
			}

			sys := mocktest.NewMockSystem(t)
			registry := sys.ToolRegistry
			defer registry.Close()
			if _, err := registry.LoadToolAuto(configPath); err != nil {
				t.Fatal(err)
			}
			original, _ := registry.Get("example__lookup")
			least := llm.MinContext(sys.GetConfig(), registry)
			mocktest.SetConfig(t, sys, func(c *config.Configuration) {
				c.Session.MaxContext = least
				c.Bot.Tools = []string{configPath}
			})
			if rejected {
				setDescription(strings.Repeat("Large replacement schema. ", 1000))
			}
			ctx := mocktest.NewTurnContext(t, sys, "test").
				WithAdmin(true).
				WithArgs("/tools", "add", configPath)
			(&ToolsCommand{}).Execute(ctx.Turn())

			prefix, wantClosed := "Added:", int32(1) // replaced original (staged once, committed in place)
			if rejected {
				prefix, wantClosed = "Not added:", 1 // rejected staged client only
			}
			if !strings.HasPrefix(ctx.LastReply(), prefix) {
				t.Fatalf("reply = %q, want %q", ctx.LastReply(), prefix)
			}
			loaded, ok := registry.Get("example__lookup")
			if !ok || (loaded == original) != rejected {
				t.Fatal("reload did not retain/replace the original as expected")
			}
			if got, err := loaded.Execute(context.Background(), nil); err != nil || !strings.Contains(got, "still usable") {
				t.Fatalf("tool result = %q, %v", got, err)
			}
			if got := closed.Load(); got != wantClosed {
				t.Fatalf("closed clients = %d, want %d", got, wantClosed)
			}
			registry.Remove("example__lookup")
			if got := closed.Load(); got != wantClosed+1 {
				t.Fatalf("remove did not close the retained client's connection: closed = %d", got)
			}
		})
	}
}

func lookupTool(description, reply string) *tools.Func {
	return &tools.Func{
		Name: "example__lookup",
		Desc: description,
		Run:  func(context.Context, tools.Args) (string, error) { return reply, nil },
	}
}

func TestToolsCommand_AddJailAndAllowedPaths(t *testing.T) {
	allowedDir := t.TempDir()
	outsideDir := t.TempDir()

	allowedScript := filepath.Join(allowedDir, "hello.sh")
	outsideScript := filepath.Join(outsideDir, "evil.sh")
	scriptBody := "#!/bin/sh\nif [ \"$1\" = \"--schema\" ]; then echo '{\"name\":\"hello\",\"description\":\"hi\",\"parameters\":{\"type\":\"object\"}}'; else echo ok; fi\n"
	if err := os.WriteFile(allowedScript, []byte(scriptBody), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outsideScript, []byte(scriptBody), 0755); err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(allowedDir, "escape.sh")
	if err := os.Symlink(outsideScript, escapeLink); err != nil {
		t.Fatal(err)
	}

	sys := mocktest.NewMockSystem(t)
	sys.ToolRegistry = tools.NewToolRegistry([]tools.Tool{}, tools.WithUnsafeNoSandbox(), tools.WithNativeTools())
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Bot.Tools = []string{outsideScript} // configured explicitly in one test below
	})

	// 1. Default ToolsCommand (no AllowedDirs) rejects arbitrary host paths, traversal, URLs, and inline commands.
	defaultCmd := &ToolsCommand{}
	sysNoConfigured := mocktest.NewMockSystem(t)
	sysNoConfigured.ToolRegistry = tools.NewToolRegistry([]tools.Tool{}, tools.WithUnsafeNoSandbox(), tools.WithNativeTools())

	rejectedSpecs := []string{
		"/etc/passwd",
		"/bin/sh",
		outsideScript,
		"../secret.sh",
		filepath.Join(allowedDir, "..", filepath.Base(outsideDir), "evil.sh"),
		"http://evil.example/mcp",
		"stdio:sh -c id",
		"bad\x00path",
	}
	for _, spec := range rejectedSpecs {
		t.Run("default_reject/"+spec, func(t *testing.T) {
			ctx := mocktest.NewMockContext().WithSystem(sysNoConfigured).WithAdmin(true).WithArgs("/tools", "add", spec)
			defaultCmd.Execute(ctx)
			if !strings.HasPrefix(ctx.LastReply(), "Not allowed:") {
				t.Fatalf("/tools add %q reply = %q, want Not allowed:", spec, ctx.LastReply())
			}
		})
	}

	// 2. Native registered tools are allowed even without AllowedDirs.
	t.Run("native_allowed", func(t *testing.T) {
		ctx := mocktest.NewMockContext().WithSystem(sysNoConfigured).WithAdmin(true).WithArgs("/tools", "add", "bash")
		defaultCmd.Execute(ctx)
		if !strings.HasPrefix(ctx.LastReply(), "Added:") {
			t.Fatalf("/tools add bash reply = %q, want Added:", ctx.LastReply())
		}
	})

	// 3. ToolsCommand with AllowedDirs allows files inside AllowedDirs, rejects symlinks escaping AllowedDirs and traversal.
	jailedCmd := &ToolsCommand{AllowedDirs: []string{allowedDir}}
	t.Run("jailed_allows_inside_dir", func(t *testing.T) {
		if err := validateToolAddSpec(allowedScript, sysNoConfigured.GetConfig(), sysNoConfigured.GetToolRegistry(), jailedCmd.AllowedDirs); err != nil {
			t.Fatalf("expected allowedScript inside AllowedDirs to pass validation, got: %v", err)
		}
	})
	t.Run("jailed_rejects_symlink_escape", func(t *testing.T) {
		ctx := mocktest.NewMockContext().WithSystem(sysNoConfigured).WithAdmin(true).WithArgs("/tools", "add", escapeLink)
		jailedCmd.Execute(ctx)
		if !strings.HasPrefix(ctx.LastReply(), "Not allowed:") {
			t.Fatalf("symlink escape reply = %q, want Not allowed:", ctx.LastReply())
		}
	})
	t.Run("jailed_rejects_outside_dir", func(t *testing.T) {
		ctx := mocktest.NewMockContext().WithSystem(sysNoConfigured).WithAdmin(true).WithArgs("/tools", "add", outsideScript)
		jailedCmd.Execute(ctx)
		if !strings.HasPrefix(ctx.LastReply(), "Not allowed:") {
			t.Fatalf("outside dir reply = %q, want Not allowed:", ctx.LastReply())
		}
	})

	// 4. Configured tool in cfg.Bot.Tools is allowed to reload (including canonicalized/symlinked MCP JSON paths).
	t.Run("configured_tool_allowed", func(t *testing.T) {
		if err := validateToolAddSpec(outsideScript, sys.GetConfig(), sys.GetToolRegistry(), nil); err != nil {
			t.Fatalf("expected configured tool spec to pass validation, got: %v", err)
		}
	})
	t.Run("configured_mcp_json_canonical_path_allowed", func(t *testing.T) {
		mcpJSON := filepath.Join(outsideDir, "mcp.json")
		if err := os.WriteFile(mcpJSON, []byte(`{"mcpServers":{}}`), 0600); err != nil {
			t.Fatal(err)
		}
		mcpLink := filepath.Join(t.TempDir(), "mcp-link.json")
		if err := os.Symlink(mcpJSON, mcpLink); err != nil {
			t.Fatal(err)
		}
		mcpReal, err := filepath.EvalSymlinks(mcpJSON)
		if err != nil {
			t.Fatal(err)
		}
		sysMCP := mocktest.NewMockSystem(t)
		mocktest.SetConfig(t, sysMCP, func(c *config.Configuration) {
			c.Bot.Tools = []string{mcpJSON}
		})
		for _, candidate := range []string{mcpJSON, mcpReal, mcpLink} {
			if err := validateToolAddSpec(candidate, sysMCP.GetConfig(), sysMCP.GetToolRegistry(), nil); err != nil {
				t.Fatalf("expected configured MCP config %q to pass validation, got: %v", candidate, err)
			}
		}
		unconfiguredJSON := filepath.Join(outsideDir, "other.json")
		if err := os.WriteFile(unconfiguredJSON, []byte(`{"mcpServers":{}}`), 0600); err != nil {
			t.Fatal(err)
		}
		if err := validateToolAddSpec(unconfiguredJSON, sysMCP.GetConfig(), sysMCP.GetToolRegistry(), nil); err == nil {
			t.Fatalf("expected unconfigured MCP config %q to be rejected", unconfiguredJSON)
		}
	})

	// 5. MCP #servername specs are validated by their backing JSON path under --tooldir and configured specs.
	t.Run("mcp_servername_under_tooldir_and_configured", func(t *testing.T) {
		allowedMCP := filepath.Join(allowedDir, "servers.json")
		if err := os.WriteFile(allowedMCP, []byte(`{"mcpServers":{"fetch":{},"other":{}}}`), 0600); err != nil {
			t.Fatal(err)
		}
		escapeMCP := filepath.Join(allowedDir, "escape-mcp.json")
		outsideMCP := filepath.Join(outsideDir, "outside-servers.json")
		if err := os.WriteFile(outsideMCP, []byte(`{"mcpServers":{"fetch":{}}}`), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideMCP, escapeMCP); err != nil {
			t.Fatal(err)
		}

		if err := validateToolAddSpec(allowedMCP+"#fetch", sysNoConfigured.GetConfig(), sysNoConfigured.GetToolRegistry(), []string{allowedDir}); err != nil {
			t.Fatalf("expected #servername spec inside --tooldir to pass, got: %v", err)
		}
		if err := validateToolAddSpec(escapeMCP+"#fetch", sysNoConfigured.GetConfig(), sysNoConfigured.GetToolRegistry(), []string{allowedDir}); err == nil {
			t.Fatal("expected symlink-escaping #servername spec to be rejected")
		}

		// A server-pinned configured spec allows only that server, not siblings or the full file.
		sysPinned := mocktest.NewMockSystem(t)
		mocktest.SetConfig(t, sysPinned, func(c *config.Configuration) {
			c.Bot.Tools = []string{outsideMCP + "#fetch"}
		})
		if err := validateToolAddSpec(outsideMCP+"#fetch", sysPinned.GetConfig(), sysPinned.GetToolRegistry(), nil); err != nil {
			t.Fatalf("expected matching pinned #servername spec to pass, got: %v", err)
		}
		if err := validateToolAddSpec(outsideMCP+"#other", sysPinned.GetConfig(), sysPinned.GetToolRegistry(), nil); err == nil {
			t.Fatal("expected different #servername on pinned config to be rejected")
		}
		if err := validateToolAddSpec(outsideMCP, sysPinned.GetConfig(), sysPinned.GetToolRegistry(), nil); err == nil {
			t.Fatal("expected unfragmented widening of pinned #servername config to be rejected")
		}
	})

	// 6. Blank --tooldir entries are skipped rather than resolving to the working directory.
	t.Run("blank_tooldir_skipped", func(t *testing.T) {
		cwdFile := filepath.Join(".", "tools.go")
		if err := validateToolAddSpec(cwdFile, sysNoConfigured.GetConfig(), sysNoConfigured.GetToolRegistry(), []string{"", "   "}); err == nil {
			t.Fatalf("blank allowedDirs opened current working directory to %q", cwdFile)
		}
	})
}

func TestToolsCommand_AddTrialBudgetChecksYAMLAgentRegistry(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	registry := sys.ToolRegistry
	defer registry.Close()

	// Create a YAML agent with a private tool + wildcard matching the main registry,
	// so the agent's floor (not the main bot's) is the binding maxcontext constraint.
	agentReg := registry.Derive()
	defer agentReg.Close()
	agentReg.Register(&tools.Func{
		Name: "private__heavy",
		Desc: strings.Repeat("Private agent tool schema. ", 400),
		Run:  func(context.Context, tools.Args) (string, error) { return "ok", nil },
	})
	sys.AgentToolRegistry = agentReg

	description := "Small lookup."
	loadCalls := 0
	registry.RegisterNative("example__lookup", func() tools.Tool {
		loadCalls++
		return lookupTool(description, "v2")
	})
	original := lookupTool(description, "v1")
	registry.Register(original)

	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Agents = []config.AgentConfig{{
			Name:   "specialist",
			Prompt: "You are a specialist.",
			Tools:  []string{"*"},
		}}
	})
	// Set maxcontext right at the agent's current floor (still well above main bot's floor).
	least := llm.MinContextFor(sys.GetConfig(), registry, sys.GetAgentToolRegistry)
	mocktest.SetConfig(t, sys, func(c *config.Configuration) {
		c.Session.MaxContext = least
	})

	// Grow the reloaded tool enough to bust the YAML agent's floor, while staying below
	// what the main bot alone would fit.
	description = strings.Repeat("Medium replacement schema. ", 120)

	ctx := mocktest.NewTurnContext(t, sys, "test").
		WithAdmin(true).
		WithArgs("/tools", "add", "example__lookup")
	(&ToolsCommand{}).Execute(ctx.Turn())

	if !strings.HasPrefix(ctx.LastReply(), "Not added:") {
		t.Fatalf("reply = %q, want Not added: (YAML agent floor exceeded)", ctx.LastReply())
	}
	if loadCalls != 1 {
		t.Fatalf("tool factory invoked %d times, want 1 (must reject during trial load before touching live registry)", loadCalls)
	}
	if got, _ := registry.Get("example__lookup"); got != original {
		t.Fatal("rejected reload did not keep the original tool instance")
	}
}

func TestToolsCommand_RemoveProtectsBuiltinSubagentTools(t *testing.T) {
	sys := mocktest.NewMockSystem(t)
	subagents.Register(sys.ToolRegistry, subagents.NewTracker())
	sys.ToolRegistry.Register(&mockTool{name: "bash"})

	cmd := &ToolsCommand{}
	for _, pattern := range []string{subagent.ToolName, "list_agents", "*", "*_agent*"} {
		t.Run("protected/"+pattern, func(t *testing.T) {
			ctx := mocktest.NewMockContext().WithSystem(sys).WithAdmin(true).WithArgs("/tools", "remove", pattern)
			cmd.Execute(ctx)
			if !strings.Contains(ctx.LastReply(), "Cannot remove built-in tool") {
				t.Fatalf("/tools remove %q reply = %q, want built-in protection error", pattern, ctx.LastReply())
			}
			if _, ok := sys.ToolRegistry.Get(subagent.ToolName); !ok {
				t.Fatalf("%s was unexpectedly removed by pattern %q", subagent.ToolName, pattern)
			}
			if _, ok := sys.ToolRegistry.Get("list_agents"); !ok {
				t.Fatalf("list_agents was unexpectedly removed by pattern %q", pattern)
			}
		})
	}

	// Non-builtin tool can still be removed normally.
	ctx := mocktest.NewMockContext().WithSystem(sys).WithAdmin(true).WithArgs("/tools", "remove", "bash")
	cmd.Execute(ctx)
	if ctx.LastReply() != "Removed: bash" {
		t.Fatalf("/tools remove bash reply = %q, want Removed: bash", ctx.LastReply())
	}
}

func TestTruncateMessage_SmallAndUnicodeBounds(t *testing.T) {
	for _, maxLen := range []int{-5, 0, 1, 2, 3, 4, 5, 10} {
		got := truncateMessage("hello world 界🙂", maxLen)
		if !utf8.ValidString(got) {
			t.Fatalf("truncateMessage(maxLen=%d) produced invalid UTF-8: %q", maxLen, got)
		}
		if maxLen > 0 && len(got) > maxLen {
			t.Fatalf("truncateMessage(maxLen=%d) len=%d > %d: %q", maxLen, len(got), maxLen, got)
		}
	}
	if got := truncateMessage("abcdef", 3); got != "abc" {
		t.Fatalf("truncateMessage(maxLen=3) = %q, want %q", got, "abc")
	}
	if got := truncateMessage("abcdef", 4); got != "a..." {
		t.Fatalf("truncateMessage(maxLen=4) = %q, want %q", got, "a...")
	}
}
