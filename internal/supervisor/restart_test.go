package supervisor

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/adapter/stub"
	"github.com/venkata91/agent-kernel/internal/proc"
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
	if rows, _ := store.AuditLog(e.sv.S.DB, id, 50); !hasAction(rows, "event_dead") {
		t.Fatalf("no event_dead in the lane's history: %+v", rows)
	}
	e.tick()
	e.want(id, "running")
}

func hasAction(rows []store.AuditRow, action string) bool {
	for _, r := range rows {
		if r.Action == action {
			return true
		}
	}
	return false
}

// A claim held by a process that still runs is left to expire rather than
// handed to a second supervisor; one whose pid another process now has is
// released at once.
func TestRestartKeepsClaimOfLiveProcess(t *testing.T) {
	other := exec.Command("sleep", "60")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Process.Kill(); other.Wait() })
	pid := other.Process.Pid
	for _, c := range []struct {
		name, start string
		kept        bool
	}{
		{"live", proc.StartTime(pid), true},
		{"pid reused", proc.StartTime(pid) + "0", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, hooked, nil)
			id := e.submit("x")
			e.tick()
			e.launches(1)
			evID, err := Send(e.sv.S, e.clk.Now(), CmdCancel, id, Command{})
			if err != nil {
				t.Fatal(err)
			}
			owner := claimOwner(pid, e.sv.epoch, c.start)
			if _, err := store.Claim(e.sv.S.DB, owner, e.clk.Now(), e.sv.cfg.Visibility); err != nil {
				t.Fatal(err)
			}
			e.reopen()
			e.tick()
			if !c.kept {
				e.want(id, "cancelled")
				return
			}
			if ev, _ := store.GetEvent(e.sv.S.DB, evID); ev.Status != "claimed" || ev.ClaimedBy != owner {
				t.Fatalf("event %s by %q", ev.Status, ev.ClaimedBy)
			}
		})
	}
}

// Claim owners from before the start time was recorded match by pid.
func TestOwnerRuns(t *testing.T) {
	other := exec.Command("sleep", "60")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	pid := other.Process.Pid
	start := proc.StartTime(pid)
	for owner, want := range map[string]bool{
		claimOwner(pid, 3, start):             true,
		claimOwner(pid, 3, "Mon Nov 28 1:00"): false,
		fmt.Sprintf("sup-%d-e3", pid):         true,
		claimOwner(os.Getpid(), 3, start):     false,
		"someone":                             false,
	} {
		if got := ownerRuns(owner); got != want {
			t.Errorf("%q: %v, want %v", owner, got, want)
		}
	}
	other.Process.Kill()
	other.Wait()
	if ownerRuns(claimOwner(pid, 3, start)) || ownerRuns(fmt.Sprintf("sup-%d-e3", pid)) {
		t.Error("a gone process still runs")
	}
	// macOS start times (ps lstart) have spaces.
	const mac = "Mon Nov 28 01:00:00 2026"
	if p, s, ok := parseOwner(claimOwner(42, 3, mac)); p != 42 || s != mac || !ok {
		t.Errorf("parsed %d %q %v", p, s, ok)
	}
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

// A state change that cannot commit is retried like a handler error and goes
// dead after its attempts, instead of staying claimed.
func TestCommitFailureGoesDead(t *testing.T) {
	e := newEnv(t, hooked, func(c *Config) { c.MaxAttempts = 2 })
	id := e.submit("x")
	e.tick()
	e.launches(1)
	if _, err := e.sv.S.DB.Exec(`CREATE TRIGGER no_steer BEFORE INSERT ON audit WHEN NEW.action = 'steer'
		BEGIN SELECT RAISE(ABORT, 'no steer'); END`); err != nil {
		t.Fatal(err)
	}
	evID, err := Send(e.sv.S, e.clk.Now(), CmdSteer, id, Command{Text: "v2"})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	if ev, _ := store.GetEvent(e.sv.S.DB, evID); ev.Status != "pending" || !strings.Contains(ev.LastError, "no steer") {
		t.Fatalf("after one try: %s %q", ev.Status, ev.LastError)
	}
	e.clk.Add(10)
	e.tick()
	if ev, _ := store.GetEvent(e.sv.S.DB, evID); ev.Status != "dead" {
		t.Fatalf("after two tries: %s %q", ev.Status, ev.LastError)
	}
}

// On the first start after an upgrade, what releasing claims finds is still
// news: only what was open before is recorded silently.
func TestSeedBeforeRelease(t *testing.T) {
	out := filepath.Join(t.TempDir(), "notes")
	e := newEnv(t, hooked, func(c *Config) { c.MaxAttempts = 1; c.NotifyCmd = "cat >> " + out })
	id := e.submit("x")
	e.tick()
	e.launches(1)
	evID, err := Send(e.sv.S, e.clk.Now(), CmdCancel, id, Command{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Claim(e.sv.S.DB, "sup-999999999-e1", // no such pid
		e.clk.Now(), e.sv.cfg.Visibility); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`DROP TABLE attention`, `INSERT INTO meta (key, value) VALUES ('attention_seed', '1')`} {
		if _, err := e.sv.S.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	e.reopen()
	if ev, _ := store.GetEvent(e.sv.S.DB, evID); ev.Status != "dead" {
		t.Fatalf("event %s", ev.Status)
	}
	if seed, err := store.Meta(e.sv.S.DB, store.AttentionSeed); err != nil || seed {
		t.Fatalf("seed still set (%v): the next start would record silently again", err)
	}
	e.tick()
	waitFor(t, "the dead event's note", func() bool {
		b, _ := os.ReadFile(out)
		return strings.Contains(string(b), fmt.Sprintf(`"event":%d`, evID))
	})
}

// What reconcile finds on the first start after an upgrade is news too.
func TestSeedBeforeReconcile(t *testing.T) {
	out := filepath.Join(t.TempDir(), "notes")
	e := newEnv(t, hooked, func(c *Config) { c.NotifyCmd = "cat >> " + out })
	id := e.submit("x")
	e.tick()
	e.launches(1)
	for _, q := range []string{
		`UPDATE lanes SET relaunches = 2`,
		`UPDATE runs SET pid_start = ''`, // died before seeing its run start
		// and had already done so as often as it requeues for free
		`INSERT INTO runs (lane_id, incarnation, token, adapter, phase, started_at, end_cause)
			SELECT lane_id, incarnation - k, token || k, adapter, 'exited', started_at, '` + cutShort + `'
			FROM runs, (SELECT 1 AS k UNION SELECT 2 UNION SELECT 3)`,
		`DROP TABLE attention`,
		`INSERT INTO meta (key, value) VALUES ('attention_seed', '1')`,
	} {
		if _, err := e.sv.S.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	e.reopen()
	e.want(id, "failed")
	e.tick()
	waitFor(t, "the failed lane's note", func() bool {
		b, _ := os.ReadFile(out)
		return strings.Contains(string(b), `"kind":"failed"`)
	})
}

// A supervisor that dies between recording a run and seeing it start costs
// the lane no relaunch, up to a bound, so a launch that always takes the
// supervisor down still ends.
func TestInterruptedLaunchKeepsRelaunchBudget(t *testing.T) {
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	interrupt := func(n int) *store.Lane {
		t.Helper()
		e.tick()
		e.launches(n)
		return e.cutShort(id)
	}
	for i := 1; i <= 3; i++ {
		if l := interrupt(i); l.State != "queued" || l.Relaunches != 0 || l.NotBefore > e.clk.Now() {
			t.Fatalf("interrupt %d: %+v", i, l)
		}
	}
	if l := interrupt(4); l.State != "queued" || l.Relaunches != 1 {
		t.Fatalf("past the bound: %+v", l)
	}
	e.clk.Add(30)
	interrupt(5)
	e.clk.Add(60)
	if l := interrupt(6); l.State != "failed" || !strings.Contains(l.OutcomeReason, "relaunch budget spent") {
		t.Fatalf("a launch that always interrupts never ends: %+v", l)
	}
}

// cutShort rewinds the lane's current run to how a supervisor that died
// before seeing it start leaves it, then restarts the supervisor.
func (e *env) cutShort(id string) *store.Lane {
	e.t.Helper()
	r := e.run(e.lane(id).CurrentRunID)
	r.PID, r.PIDStart, r.Phase, r.StartedAt = 0, "", store.PhaseLaunching, 0
	if err := store.SaveRun(e.sv.S.DB, r); err != nil {
		e.t.Fatal(err)
	}
	e.reopen()
	return e.lane(id)
}

// A relaunch cut short by a restart took no prompt, so the next one still
// resumes the conversation from before it.
func TestCutShortLaunchKeepsConversation(t *testing.T) {
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	e.hook(r1, adapter.HookBusy)
	e.declare(r1, worker.Declaration{Kind: worker.NeedsDecision, Question: "Which API?"})
	e.tick()
	e.want(id, "parked/decision")
	e.send(CmdAnswer, id, Command{Answer: "v2"})
	if r2 := e.launches(2); !r2.Spec.Resume {
		t.Fatal("the answer did not resume the conversation")
	}
	for i := 3; i <= 4; i++ {
		e.cutShort(id)
		e.tick()
		if r := e.launches(i); !r.Spec.Resume || r.Spec.HarnessSessionID != r1.Spec.HarnessSessionID {
			t.Fatalf("launch %d after a cut-short one: resume=%v session=%s, want %s",
				i, r.Spec.Resume, r.Spec.HarnessSessionID, r1.Spec.HarnessSessionID)
		}
	}
}

// The free allowance counts cut-short launches since the lane last went
// live, so restarts spread over a long lane's life never spend its budget.
func TestCutShortAllowanceResetsWhenLive(t *testing.T) {
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	for i := 1; i <= 3; i++ {
		e.tick()
		e.launches(i)
		e.cutShort(id)
	}
	e.tick()
	r := e.launches(4)
	e.hook(r, adapter.HookBusy)
	e.declare(r, worker.Declaration{Kind: worker.NeedsDecision, Question: "q?"})
	e.tick()
	e.send(CmdAnswer, id, Command{Answer: "a"})
	for i := 5; i <= 7; i++ {
		e.launches(i)
		if l := e.cutShort(id); l.State != "queued" || l.Relaunches != 0 || l.NotBefore > e.clk.Now() {
			t.Fatalf("cut-short %d after the lane went live: %+v", i-4, l)
		}
		e.tick()
	}
	e.launches(8)
	if l := e.cutShort(id); l.Relaunches != 1 {
		t.Fatalf("past the bound again: %+v", l)
	}
}
