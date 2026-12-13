package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pkdindustries/soulshack/internal/config"
)

func TestMain(m *testing.M) {
	// Keep cmd/soulshack tests isolated from SOULSHACK_* variables in the host
	// environment, except when running as the re-exec subprocess helper.
	if os.Getenv("REEXEC_TEST_MODE") == "" {
		for _, entry := range os.Environ() {
			if name, _, ok := strings.Cut(entry, "="); ok && isSoulshackEnvName(name) {
				_ = os.Unsetenv(name)
			}
		}
	}
	os.Exit(m.Run())
}

func TestRunShowsHelpWhenNoArgsAndNoEnv(t *testing.T) {
	var out, errOut bytes.Buffer
	ran := false
	err := run(context.Background(), []string{"soulshack"}, nil, func(_ context.Context, _ *config.Configuration) error {
		ran = true
		return nil
	}, &out, &errOut, true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ran {
		t.Fatal("runner should not execute when no args or env are provided")
	}
	if !strings.Contains(out.String(), "USAGE:") {
		t.Fatalf("expected usage help in stdout, got %q", out.String())
	}
	if strings.Contains(out.String(), "\x1b[") || strings.Contains(errOut.String(), "\x1b[") {
		t.Fatalf("unexpected ANSI escape in help output: out=%q err=%q", out.String(), errOut.String())
	}
}

func TestRunEnvOnlyDockerStartup(t *testing.T) {
	t.Setenv("SOULSHACK_SERVER", "irc.docker.local")
	t.Setenv("SOULSHACK_CHANNEL", "#docker")

	var out, errOut bytes.Buffer
	var got *config.Configuration
	err := run(context.Background(), []string{"soulshack"}, os.Environ(), func(_ context.Context, cfg *config.Configuration) error {
		got = cfg
		return nil
	}, &out, &errOut, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got == nil {
		t.Fatal("runner was not invoked for env-only startup")
	}
	if got.Server.Server != "irc.docker.local" || got.Server.Channel != "#docker" {
		t.Fatalf("unexpected server config: %+v", got.Server)
	}
	// Non-TTY must not emit ANSI banner.
	if strings.Contains(out.String(), "\x1b[") || strings.Contains(errOut.String(), "\x1b[") {
		t.Fatalf("unexpected ANSI banner on non-TTY: out=%q err=%q", out.String(), errOut.String())
	}
}

func TestRunEnvOnlyWithConfigFile(t *testing.T) {
	yamlPath := filepath.Join(t.TempDir(), "bot.yml")
	if err := os.WriteFile(yamlPath, []byte("server:\n  server: irc.yaml.local\n  channel: '#yaml'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SOULSHACK_CONFIG", yamlPath)

	var out, errOut bytes.Buffer
	var got *config.Configuration
	err := run(context.Background(), []string{"soulshack"}, os.Environ(), func(_ context.Context, cfg *config.Configuration) error {
		got = cfg
		return nil
	}, &out, &errOut, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got == nil || got.Server.Server != "irc.yaml.local" || got.Server.Channel != "#yaml" {
		t.Fatalf("unexpected config: %+v", got)
	}
}

func TestRunNoBannerOnHelpVersionOrJSONOrError(t *testing.T) {
	for _, args := range [][]string{
		{"soulshack", "--help"},
		{"soulshack", "--version"},
	} {
		t.Run(args[1], func(t *testing.T) {
			var out, errOut bytes.Buffer
			ran := false
			err := run(context.Background(), args, nil, func(_ context.Context, _ *config.Configuration) error {
				ran = true
				return nil
			}, &out, &errOut, true)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if ran {
				t.Fatal("runner should not execute for " + args[1])
			}
			if strings.Contains(out.String(), "\x1b[") || strings.Contains(errOut.String(), "\x1b[") {
				t.Fatalf("unexpected ANSI banner for %s", args[1])
			}
		})
	}

	t.Run("json logformat suppresses banner even on TTY", func(t *testing.T) {
		var out, errOut bytes.Buffer
		err := run(context.Background(), []string{"soulshack", "--server", "irc.local", "--logformat", "json"}, nil, func(_ context.Context, _ *config.Configuration) error {
			return nil
		}, &out, &errOut, true)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out.Len() != 0 || errOut.Len() != 0 {
			t.Fatalf("expected no banner for json logformat, got out=%q err=%q", out.String(), errOut.String())
		}
	})

	t.Run("text logformat prints banner to stderr on TTY only", func(t *testing.T) {
		var out, errOut bytes.Buffer
		err := run(context.Background(), []string{"soulshack", "--server", "irc.local"}, nil, func(_ context.Context, _ *config.Configuration) error {
			return nil
		}, &out, &errOut, true)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out.Len() != 0 {
			t.Fatalf("banner must not be written to stdout, got %q", out.String())
		}
		if !strings.Contains(errOut.String(), "\x1b[38;2;") {
			t.Fatalf("expected colorized banner on stderr for TTY, got %q", errOut.String())
		}
	})

	t.Run("validation failure suppresses banner and runner", func(t *testing.T) {
		var out, errOut bytes.Buffer
		ran := false
		err := run(context.Background(), []string{"soulshack", "--port", "99999"}, nil, func(_ context.Context, _ *config.Configuration) error {
			ran = true
			return nil
		}, &out, &errOut, true)
		if err == nil {
			t.Fatal("expected validation error for invalid port")
		}
		if ran {
			t.Fatal("runner should not execute on invalid config")
		}
		if errOut.Len() != 0 || out.Len() != 0 {
			t.Fatalf("expected no banner on error, got out=%q err=%q", out.String(), errOut.String())
		}
	})
}
