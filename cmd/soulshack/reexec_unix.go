//go:build unix

package main

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// envHandoffVar names the inherited descriptor carrying the SOULSHACK_* variables
// across the re-exec. It deliberately lacks the SOULSHACK_ prefix so it is never
// mistaken for configuration.
const envHandoffVar = "_SOULSHACK_ENV_FD"

// maxEnvHandoff bounds the handoff file payload on both send and receive sides.
const maxEnvHandoff = 1 << 20

// hideLaunchEnv removes SOULSHACK_* variables from the environment the kernel
// recorded for this process at exec time. os.Unsetenv only edits the Go runtime's
// copy; the launch environment stays readable by same-user processes through
// /proc/<pid>/environ on Linux and the KERN_PROCARGS2 sysctl on macOS, which is how
// a tool subprocess could recover API keys the bot had already "scrubbed".
//
// The first pass writes the stripped variables into an unlinked 0600 temporary file,
// re-executes the binary in place (same PID) with those variables stripped, and hands
// the descriptor to the new image. The second pass, recognised by envHandoffVar when
// no SOULSHACK_* variables remain in the launch environment, restores them into the
// Go-level environment only, where configuration loading reads them and bot.NewSystem
// later unsets them.
//
// A pass-1 failure before the exec leaves the process running as it was, so the bot
// still starts with the weaker in-process scrub. A pass-2 restore failure wraps
// errRestoreLaunchEnv so main exits rather than running with dropped configuration.
func hideLaunchEnv() error {
	var secret, rest []string
	var fdText string
	hasHandoffVar := false
	for _, entry := range os.Environ() {
		name, value, _ := strings.Cut(entry, "=")
		if name == envHandoffVar {
			fdText = value
			hasHandoffVar = true
			continue
		}
		if isSoulshackEnvName(name) {
			secret = append(secret, entry)
		} else {
			rest = append(rest, entry)
		}
	}

	if len(secret) == 0 {
		if !hasHandoffVar {
			return nil
		}
		_ = os.Unsetenv(envHandoffVar)
		return restoreHandoffEnv(fdText)
	}

	if hasHandoffVar {
		_ = os.Unsetenv(envHandoffVar)
	}

	payload := strings.Join(secret, "\x00")
	if len(payload) > maxEnvHandoff {
		return fmt.Errorf("SOULSHACK_* environment is %d bytes, over the %d byte handoff limit", len(payload), maxEnvHandoff)
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate executable: %w", err)
	}

	f, err := os.CreateTemp("", "soulshack-env-*")
	if err != nil {
		return fmt.Errorf("create handoff file: %w", err)
	}
	if err := os.Remove(f.Name()); err != nil {
		f.Close()
		return fmt.Errorf("unlink handoff file: %w", err)
	}
	defer f.Close()

	if _, err := io.WriteString(f, payload); err != nil {
		return fmt.Errorf("write handoff file: %w", err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("seek handoff file: %w", err)
	}

	// F_DUPFD clears close-on-exec so the descriptor survives exec, and guarantees fd >= 3
	// even if stdin/stdout/stderr were closed by a daemon launcher.
	rawFD, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_DUPFD, 3)
	if errno != 0 {
		return fmt.Errorf("dup handoff file: %w", errno)
	}
	fd := int(rawFD)

	env := append(rest, envHandoffVar+"="+strconv.Itoa(fd))
	err = syscall.Exec(exe, os.Args, env)
	// Exec only returns on failure.
	_ = syscall.Close(fd)
	return fmt.Errorf("re-exec: %w", err)
}

func restoreHandoffEnv(fdText string) error {
	fd, err := strconv.Atoi(fdText)
	if err != nil || fd < 3 {
		return fmt.Errorf("%w: invalid %s value %q", errRestoreLaunchEnv, envHandoffVar, fdText)
	}
	f := os.NewFile(uintptr(fd), "env-handoff")
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxEnvHandoff+1))
	if err != nil {
		return fmt.Errorf("%w: read env handoff: %w", errRestoreLaunchEnv, err)
	}
	if len(data) > maxEnvHandoff {
		return fmt.Errorf("%w: env handoff exceeded %d byte limit", errRestoreLaunchEnv, maxEnvHandoff)
	}
	if len(data) == 0 {
		return nil
	}
	for _, entry := range strings.Split(string(data), "\x00") {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || !isSoulshackEnvName(name) {
			continue
		}
		if err := os.Setenv(name, value); err != nil {
			return fmt.Errorf("%w: restore %s: %w", errRestoreLaunchEnv, name, err)
		}
	}
	return nil
}
