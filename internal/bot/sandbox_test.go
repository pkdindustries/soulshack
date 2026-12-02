package bot

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/tools/sandbox"

	mocktest "pkdindustries/soulshack/internal/testutil"
)

type stubSandbox struct {
	wrapped int
}

func (s *stubSandbox) Wrap(_ *exec.Cmd) error {
	s.wrapped++
	return nil
}

func TestDefaultSandboxHooksWired(t *testing.T) {
	if reflect.ValueOf(newSandbox).Pointer() != reflect.ValueOf(sandbox.New).Pointer() {
		t.Fatal("newSandbox default hook must be sandbox.New")
	}
	if reflect.ValueOf(probeSandbox).Pointer() != reflect.ValueOf(sandbox.Probe).Pointer() {
		t.Fatal("probeSandbox default hook must be sandbox.Probe")
	}
}

func TestNewSystemFailsWhenSandboxUnavailable(t *testing.T) {
	origNew := newSandbox
	origProbe := probeSandbox
	probeCalled := false
	newSandbox = func(sandbox.Config) (sandbox.Sandbox, error) {
		return nil, errors.New("bwrap missing")
	}
	probeSandbox = func(sandbox.Sandbox) error {
		probeCalled = true
		return nil
	}
	t.Cleanup(func() {
		newSandbox = origNew
		probeSandbox = origProbe
	})

	cfg := mocktest.DefaultTestConfig()
	cfg.Bot.Sandbox = true
	sys, err := NewSystem(cfg)
	if err == nil {
		_ = sys.Close(context.Background())
		t.Fatal("expected NewSystem to fail when sandbox setup fails")
	}
	if !strings.Contains(err.Error(), "bwrap missing") {
		t.Fatalf("error = %v, want underlying sandbox error", err)
	}
	if !strings.Contains(err.Error(), "--sandbox=false") {
		t.Fatalf("error = %v, want actionable hint mentioning --sandbox=false", err)
	}
	if probeCalled {
		t.Fatal("probeSandbox should not be called when newSandbox fails")
	}
}

func TestNewSystemProbesSandboxAtStartup(t *testing.T) {
	t.Run("probe failure aborts startup with actionable error", func(t *testing.T) {
		origNew := newSandbox
		origProbe := probeSandbox
		sb := &stubSandbox{}
		var probed sandbox.Sandbox
		newSandbox = func(sandbox.Config) (sandbox.Sandbox, error) {
			return sb, nil
		}
		probeSandbox = func(got sandbox.Sandbox) error {
			probed = got
			return errors.New("operation not permitted")
		}
		t.Cleanup(func() {
			newSandbox = origNew
			probeSandbox = origProbe
		})

		cfg := mocktest.DefaultTestConfig()
		cfg.Bot.Sandbox = true
		sys, err := NewSystem(cfg)
		if err == nil {
			_ = sys.Close(context.Background())
			t.Fatal("expected NewSystem to fail when sandbox probe fails")
		}
		if probed != sb {
			t.Fatalf("probeSandbox received %v, want created sandbox %v", probed, sb)
		}
		if !strings.Contains(err.Error(), "sandbox probe failed") || !strings.Contains(err.Error(), "operation not permitted") {
			t.Fatalf("error = %v, want probe failure details", err)
		}
		if !strings.Contains(err.Error(), "--sandbox=false") {
			t.Fatalf("error = %v, want actionable hint mentioning --sandbox=false", err)
		}
	})

	t.Run("probe runs when sandbox enabled and succeeds", func(t *testing.T) {
		origNew := newSandbox
		origProbe := probeSandbox
		sb := &stubSandbox{}
		probeCount := 0
		newSandbox = func(sandbox.Config) (sandbox.Sandbox, error) {
			return sb, nil
		}
		probeSandbox = func(got sandbox.Sandbox) error {
			probeCount++
			if got != sb {
				t.Errorf("probeSandbox received %v, want %v", got, sb)
			}
			return nil
		}
		t.Cleanup(func() {
			newSandbox = origNew
			probeSandbox = origProbe
		})

		cfg := mocktest.DefaultTestConfig()
		cfg.Bot.Sandbox = true
		sys, err := NewSystem(cfg)
		if err != nil {
			t.Fatalf("NewSystem failed: %v", err)
		}
		t.Cleanup(func() { _ = sys.Close(context.Background()) })

		if probeCount != 1 {
			t.Fatalf("probeCount = %d, want 1", probeCount)
		}
	})

	t.Run("probe skipped when sandbox disabled", func(t *testing.T) {
		origProbe := probeSandbox
		probeCalled := false
		probeSandbox = func(sandbox.Sandbox) error {
			probeCalled = true
			return nil
		}
		t.Cleanup(func() { probeSandbox = origProbe })

		cfg := mocktest.DefaultTestConfig()
		cfg.Bot.Sandbox = false
		sys, err := NewSystem(cfg)
		if err != nil {
			t.Fatalf("NewSystem failed: %v", err)
		}
		t.Cleanup(func() { _ = sys.Close(context.Background()) })

		if probeCalled {
			t.Fatal("probeSandbox must not be called when Sandbox is false")
		}
	})
}

func TestNewSystemScrubsSoulshackEnvForSubprocesses(t *testing.T) {
	for _, sandboxed := range []bool{false, true} {
		name := "unsandboxed"
		if sandboxed {
			name = "sandboxed"
		}
		t.Run(name, func(t *testing.T) {
			if sandboxed {
				origNew := newSandbox
				origProbe := probeSandbox
				sb := &stubSandbox{}
				newSandbox = func(sandbox.Config) (sandbox.Sandbox, error) { return sb, nil }
				probeSandbox = func(sandbox.Sandbox) error { return nil }
				t.Cleanup(func() {
					newSandbox = origNew
					probeSandbox = origProbe
				})
			}

			t.Setenv("SOULSHACK_OPENAIKEY", "sk-secret-openai")
			t.Setenv("SOULSHACK_ANTHROPICKEY", "sk-secret-anthropic")
			t.Setenv("SOULSHACK_SASLPASS", "super-secret-sasl")
			t.Setenv("SOULSHACK_CHANNELKEY", "super-secret-channel")
			t.Setenv("SOULSHACK_TEST_NONSECRET_KEEP", "keep-visible")

			// Non-SOULSHACK non-sensitive variable should remain visible to subprocesses.
			t.Setenv("SOULSHACK_DUMMY_CHECK", "should-be-scrubbed")
			t.Setenv("TEST_VISIBLE_ENV", "hello-world")

			// Create a tiny shell script tool that fails --schema if any secret leaked and
			// reports env vars during --execute.
			scriptPath := filepath.Join(t.TempDir(), "envprobe.sh")
			script := `#!/bin/sh
if [ "$1" = "--schema" ]; then
  if [ -n "$SOULSHACK_OPENAIKEY" ] || [ -n "$SOULSHACK_SASLPASS" ] || [ -n "$SOULSHACK_CHANNELKEY" ]; then
    echo "secret leaked to --schema" >&2
    exit 1
  fi
  printf '{"title":"envprobe","description":"probe env","type":"object","properties":{}}'
  exit 0
fi
printf 'openai=%s|anthropic=%s|sasl=%s|chan=%s|dummy=%s|visible=%s' \
  "$SOULSHACK_OPENAIKEY" "$SOULSHACK_ANTHROPICKEY" "$SOULSHACK_SASLPASS" \
  "$SOULSHACK_CHANNELKEY" "$SOULSHACK_DUMMY_CHECK" "$TEST_VISIBLE_ENV"
`
			if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}

			cfg := mocktest.DefaultTestConfig()
			cfg.Bot.Sandbox = sandboxed
			cfg.Bot.Tools = []string{"bash", scriptPath}

			sys, err := NewSystem(cfg)
			if err != nil {
				t.Fatalf("NewSystem failed: %v", err)
			}
			t.Cleanup(func() { _ = sys.Close(context.Background()) })

			// Process environment itself must have all SOULSHACK_* vars scrubbed.
			for _, key := range []string{
				"SOULSHACK_OPENAIKEY",
				"SOULSHACK_ANTHROPICKEY",
				"SOULSHACK_SASLPASS",
				"SOULSHACK_CHANNELKEY",
				"SOULSHACK_DUMMY_CHECK",
			} {
				if v, ok := os.LookupEnv(key); ok {
					t.Fatalf("env %s still present after NewSystem: %q", key, v)
				}
			}

			// Verify bash tool subprocess cannot read any SOULSHACK_* secrets.
			bashTool, ok := sys.GetToolRegistry().Get("bash")
			if !ok {
				t.Fatal("bash tool was not loaded")
			}
			out, err := bashTool.Execute(context.Background(), map[string]any{
				"command": `printf 'openai=%s|anthropic=%s|sasl=%s|chan=%s|visible=%s' "$SOULSHACK_OPENAIKEY" "$SOULSHACK_ANTHROPICKEY" "$SOULSHACK_SASLPASS" "$SOULSHACK_CHANNELKEY" "$TEST_VISIBLE_ENV"`,
			})
			if err != nil {
				t.Fatalf("bash tool execute failed: %v", err)
			}
			wantBash := "openai=|anthropic=|sasl=|chan=|visible=hello-world"
			if out != wantBash {
				t.Fatalf("bash subprocess env = %q, want %q", out, wantBash)
			}

			// Verify external shell tool subprocess cannot read any SOULSHACK_* secrets.
			probeTool, ok := sys.GetToolRegistry().Get("envprobe__envprobe")
			if !ok {
				probeTool, ok = sys.GetToolRegistry().Get("envprobe")
			}
			if !ok {
				var names []string
				for _, tl := range sys.GetToolRegistry().All() {
					names = append(names, tl.GetName())
				}
				t.Fatalf("envprobe shell tool was not loaded (loaded: %v)", names)
			}
			probeOut, err := probeTool.Execute(context.Background(), map[string]any{})
			if err != nil {
				t.Fatalf("envprobe tool execute failed: %v", err)
			}
			wantProbe := "openai=|anthropic=|sasl=|chan=|dummy=|visible=hello-world"
			if probeOut != wantProbe {
				t.Fatalf("shell tool subprocess env = %q, want %q", probeOut, wantProbe)
			}
		})
	}
}

func TestSandboxSetupHintIsPlatformSpecific(t *testing.T) {
	for goos, want := range map[string]string{
		"windows": "no sandbox backend on Windows",
		"linux":   "/usr/bin/bwrap",
		"darwin":  "install the platform sandbox backend",
		"freebsd": "no sandbox backend on freebsd",
		"openbsd": "no sandbox backend on openbsd",
	} {
		hint := sandboxSetupHint(nil, goos)
		if !strings.Contains(hint, want) || !strings.Contains(hint, "--sandbox=false") {
			t.Errorf("sandboxSetupHint(nil, %q) = %q, want %q and the --sandbox=false opt-out", goos, hint, want)
		}
	}
	if hint := sandboxSetupHint(sandbox.ErrUnsupportedPlatform, "plan9"); !strings.Contains(hint, "no sandbox backend on plan9") || !strings.Contains(hint, "--sandbox=false") {
		t.Errorf("sandboxSetupHint(ErrUnsupportedPlatform, plan9) = %q", hint)
	}
}
