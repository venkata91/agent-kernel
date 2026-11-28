package supervisor

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/devlane"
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
	if err := devlane.SaveRepoConfig(e.cfg.Home, e.repo, c); err != nil {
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
	if l.CheckedHead != head || l.PRURL == "" || l.Feedback != "" || e.fg.creates != 1 {
		t.Fatalf("lane %+v head %s", l, head)
	}
	if !e.audited(id, "checks_started", "touch made-by-checks; test -f ok.txt (set for this repo)") ||
		!e.audited(id, "checks_passed", "checks passed in") {
		t.Fatal("audit trail lacks the checks")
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

// A repo settings file that cannot be read holds the delivery, which goes
// dead for the captain to fix and redrive.
func TestChecksBadRepoConfig(t *testing.T) {
	e := newEnv(t, hooked, func(c *Config) { c.MaxAttempts = 1 })
	os.MkdirAll(e.cfg.Home, 0o700)
	os.WriteFile(devlane.RepoConfigPath(e.cfg.Home), []byte("{"), 0o600)
	id := e.submit("task")
	e.tick()
	r := e.launches(1)
	e.commit(r, "a.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	e.want(id, "verifying")
	dead, _ := store.ListEvents(e.sv.S.DB, "dead", id, 10)
	if len(dead) != 1 || !strings.Contains(dead[0].LastError, "repos.json") {
		t.Fatalf("dead %+v", dead)
	}
	items, _, _ := Attention(e.sv.S, e.clk.Now(), DefaultBusyStale)
	if len(items) != 1 || items[0].Kind != AttnDead {
		t.Fatalf("attention %+v", items)
	}
}
