// Package captain is the captain's front end for chat assistants: an MCP
// server whose tools send the same events the ak CLI sends, wait for the
// supervisor's verdict, and answer in text a model can act on.
package captain

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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
	// The supervisor must outlive the assistant. Its own session keeps it out
	// of the assistant's process group and signals, and a shell that exits at
	// once takes it out of the assistant's process tree: Copilot CLI kills an
	// MCP server's descendants when it exits. The shell reports the pid on fd 3.
	pr, pw, err := os.Pipe()
	if err != nil {
		return 0, err
	}
	defer pr.Close()
	cmd := exec.Command("/bin/sh", append([]string{"-c", `"$0" supervise "$@" </dev/null 3>&- & echo $! >&3`, st.Bin}, st.Args...)...)
	cmd.Env = append(os.Environ(), "AK_HOME="+st.Home)
	cmd.Dir = st.Home
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.ExtraFiles = []*os.File{pw}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	err = cmd.Start()
	pw.Close()
	if err != nil {
		return 0, fmt.Errorf("start supervisor: %w", err)
	}
	out, _ := io.ReadAll(pr)
	cmd.Wait()
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, fmt.Errorf("start supervisor: no pid from the shell (%q); see %s", out, st.LogPath())
	}
	pidStart := proc.StartTime(pid)

	timeout := st.Timeout
	if timeout == 0 {
		timeout = 15 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		if o := Leader(st.Home); o != nil {
			if o.PID == pid {
				return o.PID, nil
			}
			return 0, nil // another starter won; ours exits on its own
		}
		if !proc.Alive(pid, pidStart) {
			if Leader(st.Home) != nil {
				return 0, nil
			}
			return 0, fmt.Errorf("supervisor exited at start: %s", tail(st.LogPath(), 5))
		}
		if time.Now().After(deadline) {
			return 0, errors.New("supervisor did not take the leader lock in time; see " + st.LogPath())
		}
		time.Sleep(100 * time.Millisecond)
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
