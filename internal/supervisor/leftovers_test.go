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
	pid := fmt.Sprintf("pid %d \"sleep\"", other.PID)
	if len(waits) != 1 || !strings.Contains(waits[0], pid) {
		t.Fatalf("relaunch_wait audit %q", waits)
	}
	// The captain sees why the lane waits, and once it has waited a while,
	// gets an item for it.
	views, err := Status(e.sv.S, e.clk.Now(), DefaultBusyStale)
	if err != nil {
		t.Fatal(err)
	}
	if v := views[0]; !strings.Contains(v.Activity, pid) || v.RelaunchWait != waits[0] {
		t.Fatalf("activity %q, wait %q", v.Activity, v.RelaunchWait)
	}
	if items, _, _ := Attention(e.sv.S, e.clk.Now(), DefaultBusyStale); len(items) != 0 {
		t.Fatalf("attention after %ds: %+v", e.clk.Now()-views[0].WaitSince, items)
	}
	for range 4 {
		e.clk.Add(30)
		e.tick()
	}
	items, _, err := Attention(e.sv.S, e.clk.Now(), DefaultBusyStale)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Kind != AttnSilent || !strings.Contains(items[0].Note().Text, pid) {
		t.Fatalf("attention %+v", items)
	}
	e.launches(1)
	// A new wait after pause and resume is audited and timed afresh.
	e.send(CmdPause, id, Command{})
	e.send(CmdResume, id, Command{})
	e.launches(1)
	if v, _ := Status(e.sv.S, e.clk.Now(), DefaultBusyStale); v[0].WaitSince != e.clk.Now() {
		t.Fatalf("wait since %d, now %d", v[0].WaitSince, e.clk.Now())
	}

	syscall.Kill(other.PID, syscall.SIGKILL)
	if !proc.WaitGone(other.PID, other.Start, 3*time.Second) {
		t.Fatal("process survived SIGKILL")
	}
	e.clk.Add(30)
	e.tick()
	e.launches(2)
}

// A wait is re-checked on every tick, even while every slot is busy and the
// lane can't launch, so the captain sees what holds it now.
func TestRelaunchWaitRecheckedWhileSlotsBusy(t *testing.T) {
	if _, err := os.Stat("/proc/self/environ"); err != nil {
		t.Skip("needs procfs")
	}
	e := newEnv(t, hooked, func(c *Config) { c.MaxLive = 1 })
	a := e.submit("a")
	e.tick()
	ra := e.launches(1)
	e.hook(ra, adapter.HookBusy)
	view := func() LaneView {
		t.Helper()
		views, err := Status(e.sv.S, e.clk.Now(), DefaultBusyStale)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range views {
			if v.ID == a {
				return v
			}
		}
		t.Fatal("lane a missing")
		return LaneView{}
	}
	first := detach(t, ra.Spec.Worktree)
	crash(t, ra)
	e.tick()
	e.tick()
	e.clk.Add(30)
	e.tick()
	e.launches(1)
	since := e.clk.Now()
	if v := view(); !strings.Contains(v.RelaunchWait, fmt.Sprintf("pid %d ", first.PID)) {
		t.Fatalf("wait %q", v.RelaunchWait)
	}
	b := e.submit("b")
	e.tick()
	rb := e.launches(2)
	e.hook(rb, adapter.HookBusy)
	e.want(b, "running")

	second := detach(t, ra.Spec.Worktree)
	e.clk.Add(30)
	e.tick()
	if v := view(); !strings.Contains(v.RelaunchWait, fmt.Sprintf("pid %d ", second.PID)) || v.WaitSince != since {
		t.Fatalf("wait %q since %d, want both pids since %d", v.RelaunchWait, v.WaitSince, since)
	}
	for _, p := range []proc.P{first, second} {
		syscall.Kill(p.PID, syscall.SIGKILL)
		if !proc.WaitGone(p.PID, p.Start, 3*time.Second) {
			t.Fatal("process survived SIGKILL")
		}
	}
	for range 5 {
		e.clk.Add(30)
		e.tick()
	}
	e.launches(2)
	if v := view(); v.RelaunchWait != "" || strings.Contains(v.Activity, "pid") {
		t.Fatalf("stale wait %q, activity %q", v.RelaunchWait, v.Activity)
	}
	items, _, err := Attention(e.sv.S, e.clk.Now(), DefaultBusyStale)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.Lane != nil && it.Lane.ID == a {
			t.Fatalf("attention %+v", it)
		}
	}

	crash(t, rb)
	e.tick()
	e.tick()
	e.launches(3)
	e.want(a, "running")
}
