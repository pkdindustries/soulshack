//go:build unix

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func TestIsSoulshackEnvName(t *testing.T) {
	for name, want := range map[string]bool{
		"SOULSHACK_SERVER":  true,
		"soulshack_key":     true,
		"Soulshack_Mixed":   true,
		"SOULSHACK_":        true,
		"_SOULSHACK_ENV_FD": false,
		"OTHER_SOULSHACK":   false,
		"":                  false,
	} {
		if got := isSoulshackEnvName(name); got != want {
			t.Errorf("isSoulshackEnvName(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestRestoreHandoffEnvValidationAndOversized(t *testing.T) {
	for _, bad := range []string{"", "not-a-number", "-1", "0", "1", "2"} {
		err := restoreHandoffEnv(bad)
		if !errors.Is(err, errRestoreLaunchEnv) {
			t.Fatalf("restoreHandoffEnv(%q) = %v, want errRestoreLaunchEnv", bad, err)
		}
	}

	// Unopened descriptor must fail with errRestoreLaunchEnv.
	if err := restoreHandoffEnv("999"); !errors.Is(err, errRestoreLaunchEnv) {
		t.Fatalf("restoreHandoffEnv(999) = %v, want errRestoreLaunchEnv", err)
	}

	// Payload exceeding maxEnvHandoff must error explicitly rather than truncating.
	f, err := os.CreateTemp(t.TempDir(), "oversized-*")
	if err != nil {
		t.Fatal(err)
	}
	oversized := "SOULSHACK_BIG=" + strings.Repeat("a", maxEnvHandoff+16)
	if _, err := io.WriteString(f, oversized); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		t.Fatal(err)
	}
	rawFD, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_DUPFD, 3)
	f.Close()
	if errno != 0 {
		t.Fatalf("F_DUPFD failed: %v", errno)
	}
	err = restoreHandoffEnv(strconv.Itoa(int(rawFD)))
	if !errors.Is(err, errRestoreLaunchEnv) || !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("oversized restoreHandoffEnv err = %v, want errRestoreLaunchEnv mentioning exceeded", err)
	}
}

type reexecProbeResult struct {
	Err          string            `json:"err"`
	Values       map[string]string `json:"values"`
	Present      map[string]bool   `json:"present"`
	HandoffInEnv bool              `json:"handoff_in_env"`
	LaunchHasKey bool              `json:"launch_has_key"`
	LaunchCheck  string            `json:"launch_check"`
}

func TestHideLaunchEnvSubprocessHelper(t *testing.T) {
	mode := os.Getenv("REEXEC_TEST_MODE")
	if mode == "" {
		return
	}
	outPath := os.Getenv("REEXEC_TEST_OUT")
	writeResult := func(res reexecProbeResult) {
		data, err := json.Marshal(res)
		if err != nil {
			fmt.Fprintf(os.Stderr, "marshal result: %v\n", err)
			os.Exit(2)
		}
		if err := os.WriteFile(outPath, data, 0o600); err != nil {
			fmt.Fprintf(os.Stderr, "write result: %v\n", err)
			os.Exit(2)
		}
	}

	err := hideLaunchEnv()
	res := reexecProbeResult{
		Values:  make(map[string]string),
		Present: make(map[string]bool),
	}
	if err != nil {
		res.Err = err.Error()
		writeResult(res)
		return
	}

	_, res.HandoffInEnv = os.LookupEnv(envHandoffVar)
	for _, key := range []string{
		"SOULSHACK_API_KEY",
		"SOULSHACK_MULTILINE",
		"SOULSHACK_EMPTY",
		"SOULSHACK_LARGE",
		"soulshack_lower",
		"SOULSHACK_CLOSED_STDIO",
		"SOULSHACK_SECRET",
		"KEEP_ME",
	} {
		if v, ok := os.LookupEnv(key); ok {
			res.Present[key] = true
			res.Values[key] = v
		}
	}

	// Verify the OS-level launch environment has no SOULSHACK_* entries.
	switch runtime.GOOS {
	case "linux":
		raw, readErr := os.ReadFile("/proc/self/environ")
		if readErr == nil {
			res.LaunchCheck = "proc"
			for _, entry := range strings.Split(string(raw), "\x00") {
				name, _, ok := strings.Cut(entry, "=")
				if ok && isSoulshackEnvName(name) {
					res.LaunchHasKey = true
					break
				}
			}
		}
	case "darwin":
		out, psErr := exec.Command("ps", "eww", "-p", strconv.Itoa(os.Getpid())).Output()
		if psErr == nil {
			res.LaunchCheck = "ps"
			for _, field := range strings.Fields(string(out)) {
				if name, _, ok := strings.Cut(field, "="); ok && isSoulshackEnvName(name) {
					res.LaunchHasKey = true
					res.LaunchCheck = "ps:" + name
					break
				}
			}
		}
	}

	writeResult(res)
}

func cleanBaseEnv() []string {
	var env []string
	for _, key := range []string{"PATH", "HOME", "TMPDIR", "USER", "LOGNAME", "LANG", "LC_ALL", "GORACE"} {
		if val, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+val)
		}
	}
	return env
}

func readProbeResult(t *testing.T, path string) reexecProbeResult {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read probe result %s: %v", path, err)
	}
	var res reexecProbeResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("unmarshal probe result %q: %v", string(raw), err)
	}
	return res
}

func TestHideLaunchEnvRoundTripLargeAndSpecialValues(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(t.TempDir(), "result.json")
	largeVal := strings.Repeat("x", 24*1024) // > old 16 KiB pipe cap

	cmd := exec.Command(exe, "-test.run=^TestHideLaunchEnvSubprocessHelper$")
	cmd.Env = append(cleanBaseEnv(),
		"REEXEC_TEST_MODE=roundtrip",
		"REEXEC_TEST_OUT="+outPath,
		"SOULSHACK_API_KEY=sk=a=b==",
		"SOULSHACK_MULTILINE=line1\nline2\nline3",
		"SOULSHACK_EMPTY=",
		"SOULSHACK_LARGE="+largeVal,
		"soulshack_lower=mixed",
		"KEEP_ME=visible",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("subprocess failed: %v\noutput: %s", err, out)
	}

	res := readProbeResult(t, outPath)
	if res.Err != "" {
		t.Fatalf("hideLaunchEnv error: %s", res.Err)
	}
	if res.HandoffInEnv {
		t.Fatal("_SOULSHACK_ENV_FD remained in environment after restore")
	}
	if res.LaunchHasKey {
		t.Fatalf("SOULSHACK_* remained visible in launch environment (checked via %s)", res.LaunchCheck)
	}
	want := map[string]string{
		"SOULSHACK_API_KEY":   "sk=a=b==",
		"SOULSHACK_MULTILINE": "line1\nline2\nline3",
		"SOULSHACK_EMPTY":     "",
		"SOULSHACK_LARGE":     largeVal,
		"soulshack_lower":     "mixed",
		"KEEP_ME":             "visible",
	}
	for k, w := range want {
		if !res.Present[k] {
			t.Fatalf("env %s missing after restore", k)
		}
		if res.Values[k] != w {
			t.Fatalf("env %s = %q (len %d), want len %d", k, res.Values[k], len(res.Values[k]), len(w))
		}
	}
}

func TestHideLaunchEnvWorksWithClosedStdioFDs(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(t.TempDir(), "result.json")

	// Close fds 0 and 1 before execing the test binary, simulating a daemon launcher.
	cmd := exec.Command("/bin/sh", "-c", `exec "$1" -test.run=^TestHideLaunchEnvSubprocessHelper$ 0<&- 1>&-`, "_", exe)
	cmd.Env = append(cleanBaseEnv(),
		"REEXEC_TEST_MODE=closed_stdio",
		"REEXEC_TEST_OUT="+outPath,
		"SOULSHACK_CLOSED_STDIO=ok",
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("closed-stdio subprocess failed: %v\nstderr: %s", err, stderr.String())
	}

	res := readProbeResult(t, outPath)
	if res.Err != "" {
		t.Fatalf("hideLaunchEnv failed with closed stdio FDs: %s", res.Err)
	}
	if !res.Present["SOULSHACK_CLOSED_STDIO"] || res.Values["SOULSHACK_CLOSED_STDIO"] != "ok" {
		t.Fatalf("SOULSHACK_CLOSED_STDIO not restored: present=%v val=%q", res.Present["SOULSHACK_CLOSED_STDIO"], res.Values["SOULSHACK_CLOSED_STDIO"])
	}
}

func TestHideLaunchEnvIgnoresPresetHandoffVarWhenSecretsPresent(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(t.TempDir(), "result.json")

	cmd := exec.Command(exe, "-test.run=^TestHideLaunchEnvSubprocessHelper$")
	cmd.Env = append(cleanBaseEnv(),
		"REEXEC_TEST_MODE=preset_handoff",
		"REEXEC_TEST_OUT="+outPath,
		envHandoffVar+"=999",
		"SOULSHACK_SECRET=topsecret",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("subprocess failed: %v\noutput: %s", err, out)
	}

	res := readProbeResult(t, outPath)
	if res.Err != "" {
		t.Fatalf("hideLaunchEnv error with pre-set %s: %s", envHandoffVar, res.Err)
	}
	if res.LaunchHasKey {
		t.Fatal("SOULSHACK_SECRET remained in launch environment despite pre-set handoff var")
	}
	if res.Values["SOULSHACK_SECRET"] != "topsecret" {
		t.Fatalf("SOULSHACK_SECRET = %q, want topsecret", res.Values["SOULSHACK_SECRET"])
	}
}

func TestMainExitsFatallyOnInvalidHandoffFD(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "soulshack")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}

	for _, badFD := range []string{"1", "999", "bogus"} {
		t.Run("fd="+badFD, func(t *testing.T) {
			cmd := exec.Command(bin, "--version")
			cmd.Env = append(cleanBaseEnv(), envHandoffVar+"="+badFD)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			err := cmd.Run()
			if err == nil {
				t.Fatalf("expected non-zero exit for invalid %s=%q; stdout=%q stderr=%q", envHandoffVar, badFD, stdout.String(), stderr.String())
			}
			if !strings.Contains(stderr.String(), "Error: failed to restore SOULSHACK_* configuration") {
				t.Fatalf("stderr = %q, want fatal restore error", stderr.String())
			}
			if strings.Contains(stderr.String(), "remain visible") {
				t.Fatalf("stderr = %q, must not emit misleading pass-1 warning on pass-2 failure", stderr.String())
			}
		})
	}
}
