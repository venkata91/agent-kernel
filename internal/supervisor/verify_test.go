package supervisor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/adapter/stub"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/proc"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// waitChecks waits for every lane's checks to end.
func (e *env) waitChecks() {
	e.t.Helper()
	e.sv.checksMu.Lock()
	jobs := make([]*checkJob, 0, len(e.sv.checks))
	for _, j := range e.sv.checks {
		jobs = append(jobs, j)
	}
	e.sv.checksMu.Unlock()
	for _, j := range jobs {
		select {
		case <-j.done:
		case <-time.After(30 * time.Second):
			e.t.Fatal("checks still running")
		}
	}
}

func (e *env) repoChecks(c devlane.RepoConfig) {
	e.t.Helper()
	// Its own store, so it works while the supervisor is closed.
	s, err := store.Open(DBPath(e.cfg.Home))
	if err != nil {
		e.t.Fatal(err)
	}
	defer s.Close()
	if err := devlane.SaveRepoConfig(s, 1, e.repo, c); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) audited(id, action, detail string) bool {
	rows, _ := store.AuditLog(e.sv.S.DB, id, 100)
	for _, a := range rows {
		if a.Action == action && strings.Contains(a.Detail, detail) {
			return true
		}
	}
	return false
}

func TestChecksReturnThenDeliver(t *testing.T) {
	e := newEnv(t, hooked, nil)
	e.repoChecks(devlane.RepoConfig{Checks: []string{"touch made-by-checks", "test -f ok.txt"}})
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	e.commit(r1, "a.txt")
	e.declare(r1, worker.Declaration{Kind: worker.Complete, Note: "added a"})
	e.tick()
	l := e.want(id, "verifying")
	if l.VerifyStep != StepChecks || l.VerifyRound != 1 || l.Summary != "added a" {
		t.Fatalf("lane %+v", l)
	}
	views, _ := Status(e.sv.S, e.clk.Now(), DefaultBusyStale)
	if views[0].Activity != "running checks" {
		t.Fatalf("activity %q", views[0].Activity)
	}
	e.waitChecks()
	e.tick()

	l = e.want(id, "running")
	log := filepath.Join(RunDir(e.cfg.Home, id, 1), devlane.CheckLog)
	if l.VerifyAttempts != 1 || l.VerifyStep != "" || !strings.Contains(l.Feedback, "`test -f ok.txt` failed with exit 1") ||
		!strings.Contains(l.Feedback, log) {
		t.Fatalf("lane %+v", l)
	}
	if b, err := os.ReadFile(log); err != nil || !strings.Contains(string(b), "$ test -f ok.txt") {
		t.Fatalf("log %q %v", b, err)
	}
	if exists(filepath.Join(l.Worktree, "made-by-checks")) {
		t.Fatal("the checks' own files were left in the worktree")
	}
	r2 := e.launches(2)
	if !strings.Contains(r2.Spec.Prompt, "ran the repo's checks") {
		t.Fatalf("prompt %s", r2.Spec.Prompt)
	}

	e.commit(r2, "ok.txt")
	e.declare(r2, worker.Declaration{Kind: worker.Complete, Note: "added ok"})
	e.tick()
	e.want(id, "verifying")
	e.waitChecks()
	e.tick()
	l = e.want(id, "done")
	head := git(t, l.Worktree, "rev-parse", "HEAD")
	if l.CheckedHead != checkKey(head, []string{"touch made-by-checks", "test -f ok.txt"}) || l.PRURL == "" || l.Feedback != "" || e.fg.creates != 1 {
		t.Fatalf("lane %+v head %s", l, head)
	}
	if !e.audited(id, "checks_started", "touch made-by-checks; test -f ok.txt (set for this repo)") ||
		!e.audited(id, "checks_passed", "checks passed in") {
		t.Fatal("audit trail lacks the checks")
	}
}

// A lane's first check result is kept: later rounds don't change it.
func TestFirstCheck(t *testing.T) {
	e := newEnv(t, hooked, nil)
	e.repoChecks(devlane.RepoConfig{Checks: []string{"test -f ok.txt"}})
	fails := e.submit("fails first")
	e.tick()
	r := e.launches(1)
	e.commit(r, "a.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	e.waitChecks()
	e.tick()
	if l := e.want(fails, "running"); l.FirstCheck != "fail" {
		t.Fatalf("after a failed check: %q", l.FirstCheck)
	}
	r = e.launches(2)
	e.commit(r, "ok.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	e.waitChecks()
	e.tick()
	if l := e.want(fails, "done"); l.FirstCheck != "fail" {
		t.Fatalf("a pass after a fail: %q", l.FirstCheck)
	}

	passes := e.submit("passes")
	e.tick()
	r = e.launches(3)
	e.commit(r, "ok.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	e.waitChecks()
	e.tick()
	if l := e.want(passes, "done"); l.FirstCheck != "pass" {
		t.Fatalf("a first pass: %q", l.FirstCheck)
	}
}

// Checks that ran but left a worktree the kernel could not reset still
// record how they went first: the lane fails for its cleanup, not its checks.
func TestFirstCheckCleanupError(t *testing.T) {
	for _, c := range []struct{ check, want string }{{"true", "pass"}, {"false", "fail"}} {
		e := newEnv(t, hooked, nil)
		e.repoChecks(devlane.RepoConfig{Checks: []string{
			`touch junk "$(git rev-parse --git-dir)/index.lock"; ` + c.check}})
		id := e.submit("task")
		e.tick()
		r := e.launches(1)
		e.commit(r, "a.txt")
		e.declare(r, worker.Declaration{Kind: worker.Complete})
		e.tick()
		e.waitChecks()
		e.tick()
		if l := e.want(id, "failed"); l.FirstCheck != c.want || !strings.HasPrefix(l.OutcomeReason, "checks could not run: ") {
			t.Fatalf("%s: first check %q, reason %q", c.check, l.FirstCheck, l.OutcomeReason)
		}
	}
}

func TestChecksFailFinal(t *testing.T) {
	e := newEnv(t, hooked, func(c *Config) { c.MaxVerifyRejects = 1 })
	e.repoChecks(devlane.RepoConfig{Checks: []string{"echo broken >&2; false"}})
	id := e.submit("task")
	e.tick()
	for i := 1; i <= 2; i++ {
		r := e.launches(i)
		e.commit(r, fmt.Sprintf("a%d.txt", i))
		e.declare(r, worker.Declaration{Kind: worker.Complete})
		e.tick()
		e.waitChecks()
		e.tick()
	}
	l := e.want(id, "failed")
	log := filepath.Join(RunDir(e.cfg.Home, id, 2), devlane.CheckLog)
	if !strings.HasPrefix(l.OutcomeReason, "failed verification: check `echo broken >&2; false` failed with exit 1; log "+log) ||
		!strings.Contains(l.Feedback, "broken") {
		t.Fatalf("lane %+v", l)
	}
	items, _, _ := Attention(e.sv.S, e.clk.Now(), DefaultBusyStale)
	if len(items) != 1 || items[0].Kind != AttnFailed {
		t.Fatalf("attention %+v", items)
	}
}

// A check whose program is not on PATH fails the lane at once, with its
// output kept. The shell's wording varies: an unsearchable PATH directory
// turns dash's "not found" into "Permission denied".
func TestChecksNotRun(t *testing.T) {
	locked := filepath.Join(t.TempDir(), "locked")
	os.Mkdir(locked, 0)
	t.Setenv("PATH", locked+string(os.PathListSeparator)+os.Getenv("PATH"))
	e := newEnv(t, hooked, nil)
	e.repoChecks(devlane.RepoConfig{Checks: []string{"mak-ak-test test"}})
	id := e.submit("task")
	e.tick()
	r := e.launches(1)
	e.commit(r, "a.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	e.waitChecks()
	e.tick()
	l := e.want(id, "failed")
	if l.VerifyAttempts != 0 || l.FirstCheck != "" ||
		!strings.HasPrefix(l.OutcomeReason, "checks could not run: check `mak-ak-test test` could not run: mak-ak-test is not on") ||
		!strings.Contains(l.Feedback, "mak-ak-test: ") || len(e.ad.Launches()) != 1 {
		t.Fatalf("lane %+v", l)
	}
}

// Checks left running by a supervisor that died are killed by the next one.
func TestChecksLeftoverKilled(t *testing.T) {
	e := newEnv(t, hooked, nil)
	e.sv.Close()
	dir := filepath.Join(RunDir(e.cfg.Home, "lgone", 1))
	os.MkdirAll(dir, 0o700)
	cmd := exec.Command("/bin/sh", "-c", "sleep 60 & sleep 60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pg := cmd.Process.Pid
	defer syscall.Kill(-pg, syscall.SIGKILL)
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }()
	os.WriteFile(filepath.Join(dir, devlane.CheckPID), []byte(fmt.Sprintf("%d %s\n", pg, proc.StartTime(pg))), 0o600)
	e.open()
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("leftover checks still running")
	}
}

// With nothing detected and nothing set, delivery goes on as before, and the
// audit trail says why no checks ran.
func TestChecksNoneDetected(t *testing.T) {
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	r := e.launches(1)
	e.commit(r, "a.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	e.want(id, "done")
	if !e.audited(id, "checks_skipped", "no checks (none detected)") {
		t.Fatal("no checks_skipped audit")
	}

	e.repoChecks(devlane.RepoConfig{Checks: []string{"false"}, NoChecks: true})
	id = e.submit("task")
	e.tick()
	r = e.launches(2)
	e.commit(r, "b.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	e.want(id, "done")
	if !e.audited(id, "checks_skipped", "no checks (turned off for this repo)") {
		t.Fatal("no checks_skipped audit")
	}
}

// Checks a stopped supervisor left run again under the next one; cancelling
// the lane stops them.
func TestChecksRestartAndCancel(t *testing.T) {
	e := newEnv(t, hooked, nil)
	e.repoChecks(devlane.RepoConfig{Checks: []string{"sleep 30"}})
	id := e.submit("task")
	e.tick()
	r := e.launches(1)
	e.commit(r, "a.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	start := time.Now()
	e.reopen()
	if len(e.sv.checks) != 0 {
		t.Fatal("a new supervisor has checks running")
	}
	e.tick()
	if len(e.sv.checks) != 1 {
		t.Fatal("checks did not restart")
	}
	if res := e.send(CmdCancel, id, Command{}); !strings.HasPrefix(res, "cancelled") {
		t.Fatalf("cancel: %q", res)
	}
	if time.Since(start) > 15*time.Second || len(e.sv.checks) != 0 {
		t.Fatalf("checks outlived the cancel (%v)", time.Since(start))
	}
	if l := e.want(id, "cancelled"); l.VerifyStep != "" {
		t.Fatalf("lane %+v", l)
	}
	ev, _ := store.ListEvents(e.sv.S.DB, "", id, 50)
	for _, x := range ev {
		if x.Type == "kernel.checked" {
			t.Fatalf("a stopped check posted a result: %+v", x)
		}
	}
}

// Repo settings that cannot be read hold the delivery, which goes
// dead for the captain to fix and redrive.
func TestChecksBadRepoConfig(t *testing.T) {
	e := newEnv(t, hooked, func(c *Config) { c.MaxAttempts = 1 })
	e.repoChecks(devlane.RepoConfig{})
	store.SetRepoConfig(e.sv.S.DB, e.repo, "{")
	id := e.submit("task")
	e.tick()
	r := e.launches(1)
	e.commit(r, "a.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	e.want(id, "verifying")
	dead, _ := store.ListEvents(e.sv.S.DB, "dead", id, 10)
	if len(dead) != 1 || !strings.Contains(dead[0].LastError, "bad settings in the registry") {
		t.Fatalf("dead %+v", dead)
	}
	items, _, _ := Attention(e.sv.S, e.clk.Now(), DefaultBusyStale)
	if len(items) != 1 || items[0].Kind != AttnDead {
		t.Fatalf("attention %+v", items)
	}
}

func TestVerifyOptions(t *testing.T) {
	c := Command{Checks: []string{" make test ", "", "  "}}
	if err := VerifyOptions(&c, false); err != nil || len(c.Checks) != 1 || c.Checks[0] != "make test" {
		t.Fatalf("%+v %v", c, err)
	}
	for _, bad := range []struct {
		c   Command
		set bool
		err string
	}{
		{Command{Checks: []string{"x"}, NoChecks: true}, false, "only one of"},
		{Command{NoChecks: true, Auto: true}, true, "only one of"},
		{Command{Auto: true}, false, "auto only"},
		{Command{Checks: []string{" "}}, true, "nothing to change"},
	} {
		if err := VerifyOptions(&bad.c, bad.set); err == nil || !strings.Contains(err.Error(), bad.err) {
			t.Errorf("%+v: %v", bad.c, err)
		}
	}
}

// A lane's own checks win over the repo's; set_checks changes them, and on a
// lane running checks starts them again with the new ones.
func TestLaneChecks(t *testing.T) {
	e := newEnv(t, hooked, nil)
	e.repoChecks(devlane.RepoConfig{Checks: []string{"false"}})
	id, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "x", Repo: e.repo, Checks: []string{"sleep 30"}})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	if l := e.lane(id); len(l.Checks) != 1 || !e.audited(id, "submit", "checks sleep 30") {
		t.Fatalf("lane %+v", l)
	}
	r := e.launches(1)
	e.commit(r, "a.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	if l := e.want(id, "verifying"); l.VerifyStep != StepChecks || l.VerifyRound != 1 {
		t.Fatalf("lane %+v", l)
	}

	// The new check waits for gate, so the lane can't pass checks and deliver
	// inside the tick below before the test sees it verifying.
	gate := filepath.Join(e.tmp, "gate")
	check := "until [ -e " + gate + " ]; do sleep 0.01; done"
	start := time.Now()
	res := e.send(CmdSetChecks, id, Command{Checks: []string{check}})
	if !strings.Contains(res, "checks: "+check+" (set for this lane)") || !strings.Contains(res, "the running checks stopped") ||
		time.Since(start) > 15*time.Second {
		t.Fatalf("set_checks: %q after %v", res, time.Since(start))
	}
	e.tick() // the queued delivery starts the new checks
	l := e.want(id, "verifying")
	if l.VerifyRound != 3 || l.VerifyStep != StepChecks {
		t.Fatalf("lane %+v", l)
	}
	if err := os.WriteFile(gate, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	e.waitChecks()
	e.tick()
	if l := e.want(id, "done"); l.CheckedHead == "" {
		t.Fatalf("lane %+v", l)
	}
	if !e.audited(id, "set_checks", check) || !e.audited(id, "checks_passed", "") {
		t.Fatal("audit trail")
	}
	if res := e.send(CmdSetChecks, id, Command{NoChecks: true}); !strings.Contains(res, "rejected: lane "+id+" is done") {
		t.Fatalf("done lane: %q", res)
	}

	// skip, then auto back to the repo's
	id2, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "x", Repo: e.repo, NoChecks: true})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	if res := e.send(CmdSetChecks, id2, Command{Auto: true}); !strings.Contains(res, "checks: false (set for this repo)") {
		t.Fatalf("auto: %q", res)
	}
	if l := e.lane(id2); l.NoChecks || l.Checks != nil {
		t.Fatalf("lane %+v", l)
	}
	if res := e.send(CmdSetChecks, id2, Command{NoChecks: true}); !strings.Contains(res, "no checks (turned off for this lane)") {
		t.Fatalf("skip: %q", res)
	}

	rep := e.submitReport("x")
	if res := e.send(CmdSetChecks, rep, Command{NoChecks: true}); !strings.Contains(res, "is a report") {
		t.Fatalf("report: %q", res)
	}
	if _, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "x", Repo: e.repo, Kind: "report",
		Checks: []string{"x"}}); err == nil || !strings.Contains(err.Error(), "runs no checks") {
		t.Fatalf("report with checks: %v", err)
	}
	if _, err := Send(e.sv.S, e.clk.Now(), CmdSetChecks, id2, Command{}); err == nil {
		t.Fatal("empty set_checks sent")
	}
}

// A supervisor from before checks would ignore a lane's check settings.
func TestChecksRefusedByOldSupervisor(t *testing.T) {
	e := newEnv(t, hooked, nil)
	id := e.submit("x")
	if _, err := e.sv.S.DB.Exec(`UPDATE leader SET verify_epoch = 0`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "x", Repo: e.repo, NoChecks: true}); err == nil ||
		!strings.Contains(err.Error(), "ignores check and review settings") {
		t.Fatalf("submit: %v", err)
	}
	if _, err := Send(e.sv.S, e.clk.Now(), CmdSetChecks, id, Command{NoChecks: true}); err == nil ||
		!strings.Contains(err.Error(), "not sent") {
		t.Fatalf("send: %v", err)
	}
	if _, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "x", Repo: e.repo, Delivery: devlane.DeliverNoMistakes}); err == nil ||
		!strings.Contains(err.Error(), "no no-mistakes delivery") {
		t.Fatalf("submit no-mistakes: %v", err)
	}
	if why := OldVerifyLeader(e.cfg.Home); !strings.Contains(why, "older ak") {
		t.Fatalf("old leader: %q", why)
	}
	e.submit("x")
}

// Checks cut off by a crash run again on the commit the worker reported, even
// if they had moved HEAD.
func TestChecksCrashKeepsHead(t *testing.T) {
	e := newEnv(t, hooked, nil)
	e.repoChecks(devlane.RepoConfig{Checks: []string{"sleep 30"}})
	id := e.submit("task")
	e.tick()
	r := e.launches(1)
	e.commit(r, "a.txt")
	head := git(t, r.Spec.Worktree, "rev-parse", "HEAD")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	if l := e.want(id, "verifying"); l.VerifyHead != head {
		t.Fatalf("lane %+v", l)
	}
	e.sv.Close()
	e.commit(r, "made-by-checks.txt")
	e.repoChecks(devlane.RepoConfig{Checks: []string{"test ! -f made-by-checks.txt"}})
	e.open()
	e.tick()
	e.waitChecks()
	e.tick()
	l := e.want(id, "done")
	if got := git(t, l.Worktree, "rev-parse", "HEAD"); got != head || l.CheckedHead != checkKey(head, []string{"test ! -f made-by-checks.txt"}) {
		t.Fatalf("delivered %s, want %s; lane %+v", got, head, l)
	}
}

// After a crash, detection reads the commit, not what the cut-off checks left.
func TestChecksCrashDetectsOnCommit(t *testing.T) {
	e := newEnv(t, hooked, nil)
	e.repoChecks(devlane.RepoConfig{Checks: []string{"sleep 30"}})
	id := e.submit("task")
	e.tick()
	r := e.launches(1)
	mk := filepath.Join(r.Spec.Worktree, "Makefile")
	os.WriteFile(mk, []byte("test:\n\ttrue\n"), 0o644)
	e.commit(r, "a.txt")
	head := git(t, r.Spec.Worktree, "rev-parse", "HEAD")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	e.want(id, "verifying")
	e.sv.Close()
	os.WriteFile(mk, []byte("test:\n\ttrue\nlint:\n\tfalse\n"), 0o644)
	e.repoChecks(devlane.RepoConfig{})
	e.open()
	e.tick()
	e.waitChecks()
	e.tick()
	if l := e.want(id, "done"); l.CheckedHead != checkKey(head, []string{"make test"}) {
		t.Fatalf("lane %+v", l)
	}
}

// A pass counts only for the commands that ran: checks changed for the repo
// run again on a retry, though the commit is the same.
func TestChecksPassKeyedToCommands(t *testing.T) {
	e := newEnv(t, hooked, nil)
	e.repoChecks(devlane.RepoConfig{Checks: []string{"true"}, Review: true})
	id := e.submit("task")
	e.tick()
	r := e.launches(1)
	e.commit(r, "a.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	e.waitChecks()
	e.tick()
	l := e.want(id, "verifying")
	if l.VerifyStep != StepReview {
		t.Fatalf("lane %+v", l)
	}
	e.tick()
	e.declare(e.launches(2), worker.Declaration{Kind: worker.Blocked, Note: "stuck"})
	e.tick()
	e.tick()
	e.want(id, "failed")

	e.repoChecks(devlane.RepoConfig{Checks: []string{"false"}})
	e.send(CmdRetry, id, Command{})
	r2 := e.launches(3)
	e.declare(r2, worker.Declaration{Kind: worker.Complete})
	e.tick()
	if l := e.want(id, "verifying"); l.VerifyStep != StepChecks {
		t.Fatalf("checks skipped: %+v", l)
	}
	e.waitChecks()
	e.tick()
	if l := e.want(id, "running"); l.VerifyAttempts != 1 {
		t.Fatalf("lane %+v", l)
	}
}

// A delivery stalled on the network gives up at DeliverTimeout, and its event
// is retried like any failed delivery.
func TestDeliverTimeout(t *testing.T) {
	e := newEnv(t, hooked, func(c *Config) { c.DeliverTimeout = time.Second })
	id := e.submit("task")
	e.tick()
	r := e.launches(1)
	e.commit(r, "a.txt")
	hang := filepath.Join(e.tmp, "hang-ssh")
	if err := os.WriteFile(hang, []byte("#!/bin/sh\nexec sleep 20\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSH_COMMAND", hang)
	e.moveOrigin(id, "ssh://hang.invalid/x.git")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	start := time.Now()
	e.tick()
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("a hung fetch ran %v past its deadline", d.Round(time.Second))
	}
	e.want(id, "verifying")
	evs, _ := store.ListEvents(e.sv.S.DB, "pending", id, 10)
	if len(evs) != 1 || evs[0].Type != "kernel.deliver" || !strings.Contains(evs[0].LastError, "deadline exceeded") {
		t.Fatalf("pending %+v", evs)
	}
}

// A delivery fetches origin once, in its precheck. Here origin's base is
// gone by the time the delivery pushes, so a second fetch would fail it.
func TestDeliverFetchesOnce(t *testing.T) {
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	r := e.launches(1)
	e.commit(r, "a.txt")
	e.sv.beforePush = func(context.Context, string) { git(t, e.origin, "update-ref", "-d", "refs/heads/main") }
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	if l := e.want(id, "done"); l.PRURL == "" {
		t.Fatalf("lane %+v has no PR", l)
	}
}

// Ctrl-C on a foreground supervisor stops a hung delivery at once. Its git
// runs in its own process group, so only Run's ctx can reach it.
func TestDeliverStopsWithRun(t *testing.T) {
	e := newEnv(t, hooked, func(c *Config) { c.DeliverTimeout = 30 * time.Second })
	id := e.submit("task")
	e.tick()
	r := e.launches(1)
	e.commit(r, "a.txt")
	hang := filepath.Join(e.tmp, "hang-ssh")
	if err := os.WriteFile(hang, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSH_COMMAND", hang)
	e.moveOrigin(id, "ssh://hang.invalid/x.git")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(time.Second, cancel)
	start := time.Now()
	if err := e.sv.Run(ctx, time.Hour); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("Run stopped %v after Ctrl-C", d.Round(time.Second))
	}
	e.want(id, "verifying")
}

func TestDeliverTimeoutUnderVisibility(t *testing.T) {
	e := newEnv(t, hooked, nil)
	e.sv.Close()
	e.cfg.DeliverTimeout = 10 * time.Minute
	if _, err := Open(e.cfg); err == nil || !strings.Contains(err.Error(), "claim visibility") {
		t.Fatalf("Open: %v", err)
	}
	e.cfg.DeliverTimeout = 0
	e.open()
}

// holdPR stalls FindPR for lane id's branch until the returned func runs.
func (e *env) holdPR(id string) (release func()) {
	held := make(chan struct{})
	e.fg.mu.Lock()
	e.fg.hold = map[string]chan struct{}{"ak/" + id: held}
	e.fg.mu.Unlock()
	return sync.OnceFunc(func() { close(held) })
}

// holdPush stalls lane id's delivery just before it pushes, until the
// returned func runs.
func (e *env) holdPush(id string) (release func()) {
	held := make(chan struct{})
	e.sv.beforePush = func(ctx context.Context, laneID string) {
		if laneID == id {
			select {
			case <-held:
			case <-ctx.Done():
			}
		}
	}
	return sync.OnceFunc(func() { close(held) })
}

// stallAfterOpen delivers lane id's work until CreatePR has opened the PR
// and stalls there.
func (e *env) stallAfterOpen(id string) {
	e.t.Helper()
	r := e.runOf(id)
	e.commit(r, "a.txt")
	e.fg.mu.Lock()
	e.fg.stallCreate = true
	e.fg.mu.Unlock()
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tickOnce()
	for i := 0; i < 250 && e.fg.opened() == 0; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if e.fg.opened() != 1 {
		e.t.Fatal("the delivery never opened its PR")
	}
}

// runOf returns the run launched in lane id's worktree.
func (e *env) runOf(id string) *stub.Run {
	e.t.Helper()
	wt := e.lane(id).Worktree
	for _, r := range e.ad.Launches() {
		if r.Spec.Worktree == wt {
			return r
		}
	}
	e.t.Fatalf("no run for lane %s", id)
	return nil
}

// A delivery stalled on the network holds up only its own lane: the tick goes
// on, and another lane's hooks, report and delivery are handled meanwhile.
func TestDeliverOffTick(t *testing.T) {
	e := newEnv(t, hooked, func(c *Config) { c.DeliverTimeout = 5 * time.Second })
	a, b := e.submit("task a"), e.submit("task b")
	e.tick()
	ra, rb := e.runOf(a), e.runOf(b)
	release := e.holdPR(a)
	defer release()
	e.commit(ra, "a.txt")
	e.declare(ra, worker.Declaration{Kind: worker.Complete})
	start := time.Now()
	e.tickOnce()
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("tick blocked %v on a stalled delivery", d.Round(time.Second))
	}
	e.want(a, "verifying")

	e.hook(rb, adapter.HookBusy)
	e.commit(rb, "b.txt")
	e.declare(rb, worker.Declaration{Kind: worker.Complete})
	for i := 0; i < 100 && e.lane(b).State != "done"; i++ {
		e.tickOnce()
		time.Sleep(20 * time.Millisecond)
	}
	if l := e.want(b, "done"); l.PRURL == "" || e.run(l.CurrentRunID).LastHook == "" {
		t.Fatalf("lane b %+v", l)
	}
	if e.want(a, "verifying"); !e.sv.delivering(a) || time.Since(start) > 5*time.Second {
		t.Fatalf("lane a's delivery ended (%v) before it was released", time.Since(start).Round(time.Second))
	}

	release()
	e.tick()
	if l := e.want(a, "done"); l.PRURL == "" || e.fg.opened() != 2 {
		t.Fatalf("lane a %+v, %d PRs", l, e.fg.opened())
	}
}

// A supervisor that stops mid-delivery leaves the event claimed; the next one
// releases it and delivers again, finding the PR the first one opened rather
// than opening another.
func TestDeliverRestartMidDelivery(t *testing.T) {
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	e.stallAfterOpen(id)
	deliver, _ := store.ListEvents(e.sv.S.DB, "claimed", id, 10)
	if len(deliver) != 1 || deliver[0].Type != "kernel.deliver" {
		t.Fatalf("claimed %+v", deliver)
	}

	e.reopen()
	e.fg.mu.Lock()
	e.fg.stallCreate = false
	e.fg.mu.Unlock()
	e.tick()
	l := e.want(id, "done")
	if l.PRURL != "https://example.invalid/pull/1" || e.fg.opened() != 1 {
		t.Fatalf("lane %+v, %d PRs opened", l, e.fg.opened())
	}
	if ev, _ := store.GetEvent(e.sv.S.DB, deliver[0].ID); ev.Status != "done" || ev.Attempts != 2 {
		t.Fatalf("deliver event %s after %d attempts: %q", ev.Status, ev.Attempts, ev.Result)
	}
}

// Cancelling a lane stops its delivery, and the delivery's result is dropped.
func TestDeliverCancelled(t *testing.T) {
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	r := e.launches(1)
	release := e.holdPush(id)
	defer release()
	e.commit(r, "a.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tickOnce()
	if res := e.send(CmdCancel, id, Command{}); res != "cancelled; worktree kept at "+e.lane(id).Worktree {
		t.Fatalf("cancel: %q", res)
	}
	e.want(id, "cancelled")
	evs, _ := store.ListEvents(e.sv.S.DB, "", id, 20)
	for _, ev := range evs {
		if ev.Type == "kernel.deliver" && ev.Result != "rejected: lane is cancelled, not verifying" {
			t.Fatalf("deliver event %s %q", ev.Status, ev.Result)
		}
	}
	if len(e.sv.deliveries) != 0 || e.fg.opened() != 0 || git(t, e.origin, "branch", "--list", "ak/"+id) != "" {
		t.Fatalf("%d deliveries left, %d PRs, or the branch was pushed", len(e.sv.deliveries), e.fg.opened())
	}
}

// Cancelling a delivery that has opened its PR can't take the PR back; the
// reply and the audit trail say what may be left.
func TestDeliverCancelledAfterPR(t *testing.T) {
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	e.stallAfterOpen(id)
	res := e.send(CmdCancel, id, Command{})
	if !strings.Contains(res, "pushed ak/"+id+" and may have opened a PR") {
		t.Fatalf("cancel: %q", res)
	}
	e.want(id, "cancelled")
	log, _ := store.AuditLog(e.sv.S.DB, id, 50)
	for _, a := range log {
		if a.Action == "cancel" && strings.Contains(a.Detail, "may have opened a PR") {
			return
		}
	}
	t.Fatalf("no cancel audit says the PR is left: %+v", log)
}

// A delivery that failed after it pushed is backing off with no job running,
// and cancel still says the branch is left.
func TestCancelAfterFailedDelivery(t *testing.T) {
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	r := e.launches(1)
	e.commit(r, "a.txt")
	e.fg.mu.Lock()
	e.fg.fail = errors.New("forge unavailable")
	e.fg.mu.Unlock()
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	if git(t, e.origin, "branch", "--list", "ak/"+id) == "" || len(e.sv.deliveries) != 0 {
		t.Fatalf("want the branch pushed and no delivery running, have %d", len(e.sv.deliveries))
	}
	if res := e.send(CmdCancel, id, Command{}); !strings.Contains(res, "its delivery pushed ak/"+id) {
		t.Fatalf("cancel: %q", res)
	}
}

// A delivery cut off by its deadline after CreatePR opened the PR leaves no
// job and no PR URL on the lane, and cancel still says a PR may be open.
func TestCancelAfterTimedOutPR(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, hooked, func(c *Config) { c.DeliverTimeout = time.Second })
		id := e.submit("task")
		e.tick()
		// Declarations go straight to the store. A socket listener would keep
		// the virtual clock from advancing while delivery waits on its timer.
		for _, b := range e.sv.brokers {
			b.Close()
		}
		e.stallAfterOpen(id)
		e.waitDeliveries()
		for _, j := range e.sv.deliveries {
			if !errors.Is(j.res.err, context.DeadlineExceeded) {
				t.Fatalf("delivery error: %v", j.res.err)
			}
		}
		e.tickOnce()
		if l := e.lane(id); l.PRURL != "" {
			t.Fatalf("lane PR URL %q", l.PRURL)
		}
		if len(e.sv.deliveries) != 0 {
			t.Fatal("the delivery is still running")
		}
		if res := e.send(CmdCancel, id, Command{}); !strings.Contains(res, "may have opened a PR") {
			t.Fatalf("cancel: %q", res)
		}
	})
}

func TestLeftBehind(t *testing.T) {
	eff := func(kind, status, ext string) store.Effect {
		return store.Effect{Kind: kind, Status: status, ExternalID: ext}
	}
	for _, c := range []struct {
		effs []store.Effect
		want string
	}{
		{nil, ""},
		{[]store.Effect{eff("push", "intent", "")}, "may have pushed ak/x;"},
		{[]store.Effect{eff("push", "intent", ""), eff("push", "done", "abc")}, "pushed ak/x; the branch is left"},
		{[]store.Effect{eff("push", "done", "abc"), eff("pr", "intent", "")}, "may have opened a PR"},
		{[]store.Effect{eff("push", "done", "abc"), eff("pr", "done", "https://example.invalid/pull/3")},
			"opened PR https://example.invalid/pull/3 from ak/x"},
		{[]store.Effect{eff("handoff", "intent", "")}, "may have handed ak/x to no-mistakes"},
		{[]store.Effect{eff("handoff", "done", "abc")}, "delivery handed ak/x to no-mistakes"},
	} {
		got := leftBehind(c.effs, "ak/x")
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%+v: got %q, want %q", c.effs, got, c.want)
		}
	}
}

// New checks set during a delivery stop it, and verification starts over with
// them before it pushes.
func TestDeliverChecksChanged(t *testing.T) {
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	r := e.launches(1)
	release := e.holdPush(id)
	e.commit(r, "a.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tickOnce()
	res := e.send(CmdSetChecks, id, Command{Checks: []string{"true"}})
	if !strings.Contains(res, "the running delivery stopped") {
		t.Fatalf("set_checks: %q", res)
	}
	if l := e.want(id, "verifying"); l.VerifyStep != StepChecks || e.fg.opened() != 0 {
		t.Fatalf("lane %+v, %d PRs", l, e.fg.opened())
	}
	if git(t, e.origin, "branch", "--list", "ak/"+id) != "" {
		t.Fatal("the stopped delivery pushed")
	}
	release()
	e.waitChecks()
	e.tick()
	e.want(id, "done")
	if e.fg.opened() != 1 {
		t.Fatalf("%d PRs", e.fg.opened())
	}
}

// New checks set once a delivery has begun pushing don't stop it: stopped, it
// would leave a pushed branch or open PR the lane doesn't record.
func TestDeliverChecksChangedWhilePushing(t *testing.T) {
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	r := e.launches(1)
	release := e.holdPR(id)
	defer release()
	e.commit(r, "a.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tickOnce()
	for i := 0; i < 250 && git(t, e.origin, "branch", "--list", "ak/"+id) == ""; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	// Not e.send: its tick would wait for the held delivery.
	evID, err := Send(e.sv.S, e.clk.Now(), CmdSetChecks, id, Command{Checks: []string{"false"}})
	if err != nil {
		t.Fatal(err)
	}
	e.tickOnce()
	if ev, _ := store.GetEvent(e.sv.S.DB, evID); !strings.Contains(ev.Result, "has begun pushing ak/"+id+", so it finishes") {
		t.Fatalf("set_checks: %q", ev.Result)
	}
	release()
	e.tick()
	if l := e.want(id, "done"); l.PRURL == "" || e.fg.opened() != 1 || !slices.Equal(l.Checks, []string{"false"}) {
		t.Fatalf("lane %+v, %d PRs", l, e.fg.opened())
	}
}
