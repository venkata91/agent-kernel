package testenv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/proc"
)

// WithTmux isolates socket files and disables user config, including for tmux
// launched by the real ak binary or inside a board pane.
func WithTmux(m *testing.M) int {
	tmux, err := exec.LookPath("tmux")
	if errors.Is(err, exec.ErrNotFound) {
		return m.Run()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	dir, err := os.MkdirTemp("", "aktmux")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)
	shim := "#!/bin/sh\nexec '" + strings.ReplaceAll(tmux, "'", "'\\''") + "' -f /dev/null \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(shim), 0o700); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	for k, v := range map[string]string{
		"TMUX_TMPDIR": dir,
		"PATH":        dir + string(os.PathListSeparator) + os.Getenv("PATH"),
	} {
		if err := os.Setenv(k, v); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	return m.Run()
}

// CleanupTmux registers cleanup before a test can start a server. Stop callers
// (supervisors and board servers) before their private servers: cleanups run LIFO.
// The returned function also allows a test to stop its server early.
func CleanupTmux(t *testing.T, socket string) func() {
	t.Helper()
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal(err)
	}
	// Tests may replace PATH or TMUX_TMPDIR before cleanup.
	env := os.Environ()
	run := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, tmux, append([]string{"-f", os.DevNull, "-N", "-L", socket}, args...)...)
		cmd.Env = env
		cmd.WaitDelay = time.Second
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	noServer := func(out string) bool {
		return strings.Contains(out, "no server running") || strings.Contains(out, "error connecting") ||
			strings.Contains(out, "server exited unexpectedly")
	}
	stop := func() {
		t.Helper()
		var pid int
		var start string
		out, err := run("display-message", "-p", "#{pid}")
		if err == nil {
			pid, err = strconv.Atoi(out)
			if err != nil || pid <= 0 {
				t.Errorf("tmux %s: invalid server pid %q", socket, out)
			} else {
				start = proc.StartTime(pid)
			}
		} else if !noServer(out) {
			t.Errorf("tmux %s: server pid: %v: %s", socket, err, out)
		}
		if out, err := run("kill-server"); err != nil && !noServer(out) {
			t.Errorf("tmux %s: kill-server: %v: %s", socket, err, out)
		}
		if !proc.WaitGone(pid, start, 5*time.Second) {
			t.Errorf("tmux %s: server pid %d survived kill-server", socket, pid)
		}
		if out, err := run("list-sessions"); err == nil {
			t.Errorf("tmux %s: server survived cleanup: %s", socket, out)
		} else if !noServer(out) {
			t.Errorf("tmux %s: checking cleanup: %v: %s", socket, err, out)
		}
	}
	t.Cleanup(stop)
	return stop
}
