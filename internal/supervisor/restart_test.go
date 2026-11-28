package supervisor

import (
	"os"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/adapter"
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
