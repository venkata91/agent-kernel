package supervisor

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/proc"
	"github.com/venkata91/agent-kernel/internal/store"
)

// detach starts sleep in a session of its own, as setsid or a daemon does,
// in dir with env added.
func detach(t *testing.T, dir string, env ...string) proc.P {
	t.Helper()
	cmd := exec.Command("sleep", "600")
	cmd.Dir, cmd.Env = dir, append(os.Environ(), env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go cmd.Wait()
	t.Cleanup(func() { cmd.Process.Kill() })
	return proc.P{PID: cmd.Process.Pid, Start: proc.StartTime(cmd.Process.Pid), Cmd: "sleep"}
}

// A lane doesn't relaunch into its worktree while processes from its earlier
// run, or any other process working there, are still running.
func TestRelaunchWaitsForLeftovers(t *testing.T) {
	if _, err := os.Stat("/proc/self/environ"); err != nil {
		t.Skip("needs procfs")
	}
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	e.hook(r1, adapter.HookBusy)
	// Something the worker detached and that left the worktree: it carries the
	// run's token, so the kernel ends it.
	ran := detach(t, os.TempDir(), adapter.TokenEnv+"="+r1.Spec.Token)
	// Something else working in the worktree: it may be the user's, so the
	// kernel waits for it instead.
	other := detach(t, r1.Spec.Worktree)

	crash(t, r1)
	e.tick()
	e.tick()
	e.want(id, "queued")
	e.clk.Add(30)
	e.tick()
	e.launches(1)
	if proc.Alive(ran.PID, ran.Start) {
		t.Fatal("the run's detached process survived")
	}
	if !proc.Alive(other.PID, other.Start) {
		t.Fatal("killed a process the run didn't start")
	}
	if l := e.want(id, "queued"); l.NotBefore != e.clk.Now()+30 {
		t.Fatalf("not before %d, now %d", l.NotBefore, e.clk.Now())
	}
	e.clk.Add(30)
	e.tick() // still there: one audit row, not one per try
	e.launches(1)
	var waits []string
	rows, _ := store.AuditLog(e.sv.S.DB, id, 50)
	for _, r := range rows {
		if r.Action == "relaunch_wait" {
			waits = append(waits, r.Detail)
		}
	}
	if len(waits) != 1 || !strings.Contains(waits[0], fmt.Sprintf("pid %d (sleep)", other.PID)) {
		t.Fatalf("relaunch_wait audit %q", waits)
	}

	syscall.Kill(other.PID, syscall.SIGKILL)
	if !proc.WaitGone(other.PID, other.Start, 3*time.Second) {
		t.Fatal("process survived SIGKILL")
	}
	e.clk.Add(30)
	e.tick()
	e.launches(2)
}
