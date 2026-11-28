package supervisor

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/adapter/stub"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// claimAndDie plays a supervisor that claims the next event, does the
// handler's first side effect (stopping the session) and dies before the ack.
func (e *env) claimAndDie(wantID int64, r interface{ Crash() }) {
	e.t.Helper()
	ev, err := store.Claim(e.sv.S.DB, e.sv.owner, e.clk.Now(), e.sv.cfg.Visibility)
	if err != nil || ev == nil || ev.ID != wantID {
		e.t.Fatalf("claimed %+v %v, want event %d", ev, err, wantID)
	}
	r.Crash()
	e.reopen()
}

// removeDir plays a cleanup that died after deleting the worktree directory.
type removeDir string

func (d removeDir) Crash() { os.RemoveAll(string(d)) }

// An event the last supervisor was handling when it died runs again at once
// on restart, ahead of the run_exited that reconcile adds for its run.
func TestRestartReplaysInFlightEvent(t *testing.T) {
	t.Run("report complete", func(t *testing.T) {
		e := newEnv(t, hooked, nil)
		id := e.submitReport("Why?")
		e.tick()
		r := e.launches(1)
		e.hook(r, adapter.HookBusy)
		e.tick()
		evID := e.declare(r, worker.Declaration{Kind: worker.Complete, Note: "the findings"})
		e.claimAndDie(evID, r)
		e.tick()
		if l := e.want(id, "done"); l.Report != "the findings" || l.Relaunches != 0 {
			t.Fatalf("lane %+v", l)
		}
		if ev, _ := store.GetEvent(e.sv.S.DB, evID); ev.Status != "done" || ev.Result != "run ended: complete" {
			t.Fatalf("complete event %s %q", ev.Status, ev.Result)
		}
		e.launches(1)
	})
	t.Run("cleanup", func(t *testing.T) {
		e := newEnv(t, hooked, nil)
		id := e.submit("x")
		e.tick()
		r := e.launches(1)
		e.commit(r, "a.txt")
		e.declare(r, worker.Declaration{Kind: worker.Complete})
		e.tick()
		l := e.want(id, "done")
		evID, err := Send(e.sv.S, e.clk.Now(), CmdCleanup, id, Command{})
		if err != nil {
			t.Fatal(err)
		}
		e.claimAndDie(evID, removeDir(l.Worktree))
		e.tick()
		if l = e.want(id, "closed"); l.WorktreeState != "removed" {
			t.Fatalf("lane %+v", l)
		}
		if ev, _ := store.GetEvent(e.sv.S.DB, evID); !strings.Contains(ev.Result, "branch "+l.Branch+" kept") {
			t.Fatalf("cleanup event %s %q", ev.Status, ev.Result)
		}
		if git(t, e.repo, "branch", "--list", l.Branch) == "" || strings.Contains(git(t, e.repo, "worktree", "list"), l.Worktree) {
			t.Fatal("branch dropped, or the stale worktree entry kept")
		}
	})
	t.Run("cancel", func(t *testing.T) {
		e := newEnv(t, hooked, nil)
		id := e.submit("x")
		e.tick()
		r := e.launches(1)
		evID, err := Send(e.sv.S, e.clk.Now(), CmdCancel, id, Command{})
		if err != nil {
			t.Fatal(err)
		}
		e.claimAndDie(evID, r)
		e.tick()
		e.want(id, "cancelled")
		e.launches(1)
	})
}

type noCrash struct{}

func (noCrash) Crash() {}

// An event that kills every supervisor handling it goes dead once it has used
// its attempts, instead of being the first thing each restart runs.
func TestRestartPoisonEventGoesDead(t *testing.T) {
	e := newEnv(t, hooked, func(c *Config) { c.MaxAttempts = 3 })
	id := e.submit("x")
	e.tick()
	e.launches(1)
	evID, err := Send(e.sv.S, e.clk.Now(), CmdCancel, id, Command{})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		e.claimAndDie(evID, noCrash{})
	}
	if ev, _ := store.GetEvent(e.sv.S.DB, evID); ev.Status != "dead" || !strings.Contains(ev.LastError, "stopped while handling") {
		t.Fatalf("event %s %q", ev.Status, ev.LastError)
	}
	e.tick()
	e.want(id, "running")
}

// A claim held by a process that still runs is left to expire rather than
// handed to a second supervisor.
func TestRestartKeepsClaimOfLiveProcess(t *testing.T) {
	e := newEnv(t, hooked, nil)
	id := e.submit("x")
	e.tick()
	e.launches(1)
	evID, err := Send(e.sv.S, e.clk.Now(), CmdCancel, id, Command{})
	if err != nil {
		t.Fatal(err)
	}
	other := exec.Command("sleep", "60")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Process.Kill(); other.Wait() })
	owner := fmt.Sprintf("sup-%d-e%d", other.Process.Pid, e.sv.epoch)
	if _, err := store.Claim(e.sv.S.DB, owner, e.clk.Now(), e.sv.cfg.Visibility); err != nil {
		t.Fatal(err)
	}
	e.reopen()
	e.tick()
	if ev, _ := store.GetEvent(e.sv.S.DB, evID); ev.Status != "claimed" || ev.ClaimedBy != owner {
		t.Fatalf("event %s by %q", ev.Status, ev.ClaimedBy)
	}
	other.Process.Kill()
	other.Wait()
	e.reopen()
	e.tick()
	e.want(id, "cancelled")
}

// exitAfterSave plays a check that saved the screen and ended the session,
// then died before its ack.
type exitAfterSave struct {
	e    *env
	r    *stub.Run
	name string
}

func (x exitAfterSave) Crash() {
	run := x.e.run(x.e.lane(x.r.Spec.LaneID).CurrentRunID)
	if x.e.sv.keepScreen(run, x.name, x.e.ad.Capture(adapter.Handle{})) == "" {
		x.e.t.Fatal("no screen saved")
	}
	x.r.Crash()
	x.e.ad.Screen = " " // what a capture of the ended session gives
}

// A check that saw a login prompt and died after ending the session still
// fails the lane on replay, from the screen it saved, instead of relaunching
// or nudging a worker that cannot log in.
func TestRestartLoginCheckUsesSavedScreen(t *testing.T) {
	timerEvent := func(e *env, typ string) int64 {
		e.t.Helper()
		if _, err := e.sv.S.FireDueTimers(e.clk.Now()); err != nil {
			e.t.Fatal(err)
		}
		evs, _ := store.ListEvents(e.sv.S.DB, "pending", "", 20)
		for _, ev := range evs {
			if ev.Type == typ {
				return ev.ID
			}
		}
		e.t.Fatalf("no %s event in %+v", typ, evs)
		return 0
	}
	t.Run("launch grace", func(t *testing.T) {
		e := newEnv(t, hooked, nil)
		e.ad.Screen = "LOGIN PROMPT"
		id := e.submit("x")
		e.tick()
		r := e.launches(1)
		e.clk.Add(e.sv.cfg.LaunchGrace + 1)
		e.claimAndDie(timerEvent(e, "timer.launch_grace"), exitAfterSave{e, r, GraceCapture})
		e.tick()
		if l := e.want(id, "failed"); !strings.Contains(l.OutcomeReason, "not logged in") {
			t.Fatalf("lane %+v", l)
		}
		e.launches(1)
	})
	t.Run("idle check", func(t *testing.T) {
		e := newEnv(t, hooked, nil)
		e.ad.Screen = "LOGIN PROMPT"
		id := e.submit("x")
		e.tick()
		r := e.launches(1)
		e.hook(r, adapter.HookBusy)
		e.hook(r, adapter.HookIdle)
		e.tick()
		e.clk.Add(e.sv.cfg.IdleAfter + 1)
		e.claimAndDie(timerEvent(e, "timer.idle_check"), exitAfterSave{e, r, ExitCapture})
		e.tick()
		if l := e.want(id, "failed"); !strings.Contains(l.OutcomeReason, "not logged in") {
			t.Fatalf("lane %+v", l)
		}
		e.launches(1)
	})
}
