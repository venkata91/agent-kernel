// Package captain is the captain's front end for chat assistants: an MCP
// server whose tools send the same events the ak CLI sends, wait for the
// supervisor's verdict, and answer in text a model can act on.
package captain

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/venkata91/agent-kernel/internal/lock"
	"github.com/venkata91/agent-kernel/internal/proc"
	"github.com/venkata91/agent-kernel/internal/supervisor"
)

// Leader returns the live supervisor of home, or nil. It reads the owner
// record instead of probing the flock, since a probe could make a starting
// supervisor's non-blocking lock attempt fail.
func Leader(home string) *lock.Owner {
	o, err := lock.ReadOwner(supervisor.LockPath(home))
	if err != nil || o == nil || !proc.Alive(o.PID, o.PIDStart) {
		return nil
	}
	return o
}

// Starter starts `ak supervise` for a home that has no live leader.
type Starter struct {
	Home    string
	Bin     string        // the ak binary
	Args    []string      // extra supervise flags
	Timeout time.Duration // how long to wait for the new supervisor to take the lock
}

func (st Starter) LogPath() string { return filepath.Join(st.Home, "supervise.log") }

// Ensure starts a detached supervisor if none is alive. It returns the
// started process's pid, or 0 when one was already running. The leader lock
// itself is what keeps a second leader out: a supervisor started in a race
// fails to take it and exits.
func (st Starter) Ensure() (int, error) {
	if Leader(st.Home) != nil {
		return 0, nil
	}
	if err := os.MkdirAll(st.Home, 0o700); err != nil {
		return 0, err
	}
	// Serialize starters (several assistant sessions can share a home), so
	// they don't each spawn a supervisor only for all but one to exit.
	sl, err := os.OpenFile(filepath.Join(st.Home, "supervise-start.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return 0, err
	}
	defer sl.Close()
	if err := syscall.Flock(int(sl.Fd()), syscall.LOCK_EX); err != nil {
		return 0, err
	}
	if Leader(st.Home) != nil {
		return 0, nil
	}

	logf, err := os.OpenFile(st.LogPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	defer logf.Close()
	fmt.Fprintf(logf, "--- %s started by the captain MCP server (pid %d)\n", time.Now().Format(time.RFC3339), os.Getpid())
	cmd := exec.Command(st.Bin, append([]string{"supervise"}, st.Args...)...)
	cmd.Env = append(os.Environ(), "AK_HOME="+st.Home)
	cmd.Dir = st.Home
	cmd.Stdout, cmd.Stderr = logf, logf
	// Its own session, so it outlives the assistant and ignores its signals.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start supervisor: %w", err)
	}
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }() // reap it if it exits while we run

	timeout := st.Timeout
	if timeout == 0 {
		timeout = 15 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		if o := Leader(st.Home); o != nil {
			if o.PID == cmd.Process.Pid {
				return o.PID, nil
			}
			return 0, nil // another starter won; ours exits on its own
		}
		select {
		case <-exited:
			if Leader(st.Home) != nil {
				return 0, nil
			}
			return 0, fmt.Errorf("supervisor exited at start: %s", tail(st.LogPath(), 5))
		case <-time.After(100 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return 0, errors.New("supervisor did not take the leader lock in time; see " + st.LogPath())
		}
	}
}

func tail(path string, n int) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return err.Error()
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}
