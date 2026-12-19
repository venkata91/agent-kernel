package supervisor

import (
	"context"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// A worktree still being made doesn't hold up the tick. Its lane holds a
// slot and launches on a later tick, and a cancel in the meantime stops it.
func TestLaunchPrepOffTick(t *testing.T) {
	e := newEnv(t, hooked, func(c *Config) { c.MaxLive, c.PrepWait = 2, 10*time.Millisecond })
	release := e.release()
	e.sv.beforePrep = func(ctx context.Context, _ string) {
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	tick := func() {
		t.Helper()
		errc := make(chan error, 1)
		go func() { errc <- e.sv.Tick() }()
		select {
		case err := <-errc:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the tick waited for a worktree")
		}
	}
	ids := []string{e.submit("a"), e.submit("b"), e.submit("c")}
	tick()
	e.launches(0)
	// Two lanes take the slots, a and b, and c waits.
	var held []string
	var c string
	for _, id := range ids {
		if e.sv.preps[id] != nil {
			held = append(held, id)
		} else {
			c = id
		}
	}
	if len(held) != 2 {
		t.Fatalf("preps %v, want 2", e.sv.preps)
	}
	a, b := held[0], held[1]

	if _, err := Send(e.sv.S, e.clk.Now(), CmdCancel, b, Command{}); err != nil {
		t.Fatal(err)
	}
	tick()
	if l := e.want(b, "cancelled"); HasWorktree(l) {
		t.Fatalf("cancelled lane has a worktree at %s", l.Worktree)
	}
	if e.sv.preps[c] == nil {
		t.Fatal("c did not take b's slot")
	}

	e.unblock(release)
	for _, j := range e.sv.preps {
		<-j.done
	}
	tick()
	e.launches(2)
	for _, id := range []string{a, c} {
		l := e.want(id, "running")
		if _, err := os.Stat(l.Worktree); err != nil || l.WorktreeState != "present" {
			t.Fatalf("lane %s worktree %q: %v", id, l.WorktreeState, err)
		}
	}
}

// A shutdown that stops a lane's git while the launch waits for it answers
// nothing: the lane stays queued for the next supervisor.
func TestPrepStoppedByShutdown(t *testing.T) {
	e := newEnv(t, hooked, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.sv.ctx = ctx
	e.sv.beforePrep = func(ctx context.Context, _ string) {
		cancel()
		<-ctx.Done()
	}
	id := e.submit("task")
	e.tickOnce()
	if l := e.want(id, "queued"); l.OutcomeReason != "" || l.WorktreeState == "present" {
		t.Fatalf("lane %+v", l)
	}
	e.launches(0)
	if e.sv.preps[id] != nil {
		t.Fatal("the stopped prep was kept")
	}
}

// Cancelling a reviewed lane stops its review lane's prep before removing
// the review's worktree, so the prep can't make it again after.
func TestReviewPrepStoppedWithParent(t *testing.T) {
	e := newEnv(t, hooked, nil)
	id := e.submitReviewed("x")
	e.tick()
	r := e.launches(1)
	e.sv.cfg.PrepWait = 10 * time.Millisecond
	release := e.release()
	e.sv.beforePrep = func(ctx context.Context, lane string) {
		if lane == id {
			return
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	e.commit(r, "a.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete, Note: "did a.txt"})
	e.tick()
	rv := e.lane(e.want(id, "verifying").ReviewLane)
	if e.sv.preps[rv.ID] == nil {
		t.Fatalf("review lane %+v has no prep", rv)
	}
	// What a cancel of the parent does, without the tick's later sweep of
	// preps, which hides a prep that ends between the two.
	if _, err := e.sv.dropCurrentReview(0, e.lane(id), "the lane it reviews: cancel by captain"); err != nil {
		t.Fatal(err)
	}
	e.unblock(release)
	if j := e.sv.preps[rv.ID]; j != nil {
		<-j.done
	}
	if exists(rv.Worktree) {
		t.Fatalf("review lane left a worktree at %s", rv.Worktree)
	}
	if out := git(t, e.repo, "branch", "--list", rv.Branch); out != "" {
		t.Fatalf("review lane left branch %q", out)
	}
}

// A prep that hangs past PrepTimeout fails the lane with a reason that says
// so, and a retry prepares it again.
func TestPrepTimeout(t *testing.T) {
	e := newEnv(t, hooked, func(c *Config) { c.PrepTimeout = 50 * time.Millisecond })
	e.sv.beforePrep = func(ctx context.Context, _ string) { <-ctx.Done() }
	id := e.submit("task")
	e.tick()
	if l := e.want(id, "failed"); !strings.Contains(l.OutcomeReason, "-prep-timeout") || HasWorktree(l) {
		t.Fatalf("lane %+v", l)
	}
	e.launches(0)
	e.sv.beforePrep, e.sv.cfg.PrepTimeout = nil, time.Minute
	e.send(CmdRetry, id, Command{})
	e.want(id, "running")
	e.launches(1)
}

// hangShowRef puts a git first on PATH that hangs on show-ref once the
// returned file exists, as a git stuck on a slow disk or lock would.
func hangShowRef(t *testing.T) (on string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	on = filepath.Join(dir, "hang")
	script := "#!/bin/sh\nfor a; do [ \"$a\" = show-ref ] && [ -e " + on + " ] && exec sleep 600; done\nexec " + real + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return on
}

// A git probe in the prep that never returns stops at PrepTimeout or a
// cancel like a fetch does, so the tick never waits on it.
func TestPrepStalledProbe(t *testing.T) {
	on := hangShowRef(t)
	e := newEnv(t, hooked, func(c *Config) { c.PrepWait, c.PrepTimeout = 10*time.Millisecond, time.Second })
	tick := func() {
		t.Helper()
		errc := make(chan error, 1)
		go func() { errc <- e.sv.Tick() }()
		select {
		case err := <-errc:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("the tick waited on a stalled git")
		}
	}
	if err := os.WriteFile(on, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	timedOut, cancelled := e.submit("a"), e.submit("b")
	tick()
	if e.sv.preps[timedOut] == nil || e.sv.preps[cancelled] == nil {
		t.Fatalf("preps %v", e.sv.preps)
	}
	if _, err := Send(e.sv.S, e.clk.Now(), CmdCancel, cancelled, Command{}); err != nil {
		t.Fatal(err)
	}
	tick()
	e.want(cancelled, "cancelled")
	deadline := time.Now().Add(20 * time.Second)
	for e.lane(timedOut).State == "queued" && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
		tick()
	}
	if l := e.want(timedOut, "failed"); !strings.Contains(l.OutcomeReason, "-prep-timeout") {
		t.Fatalf("reason %q", l.OutcomeReason)
	}
}

// syncBuffer is a log sink that prep jobs can write from their goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// A lane whose worktree outlasts PrepWait shows as preparing, not as waiting
// for a slot, and the supervisor log times the fetch and the worktree add.
func TestPrepStatusAndLog(t *testing.T) {
	logs := &syncBuffer{}
	e := newEnv(t, hooked, func(c *Config) { c.PrepWait, c.Log = 10*time.Millisecond, log.New(logs, "", 0) })
	release := e.release()
	e.sv.beforePrep = func(ctx context.Context, _ string) {
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	id := e.submit("task")
	e.tickOnce()
	e.launches(0)
	view := func() LaneView {
		t.Helper()
		vs, err := Status(e.sv.S, e.clk.Now()+75, DefaultBusyStale)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range vs {
			if v.ID == id {
				return v
			}
		}
		t.Fatalf("no lane %s", id)
		return LaneView{}
	}
	if v := view(); v.PrepSince != e.clk.Now() || v.Activity != "preparing worktree for 1m" {
		t.Fatalf("activity %q, prep since %d", v.Activity, v.PrepSince)
	}
	// A later tick that finds the prep still going audits it only once.
	e.tickOnce()
	if rows, err := store.SinceMove(e.sv.S.DB, id, ActionPrep); err != nil || len(rows) != 1 {
		t.Fatalf("prep rows %+v: %v", rows, err)
	}

	e.unblock(release)
	<-e.sv.preps[id].done
	e.tickOnce()
	e.want(id, "running")
	e.launches(1)
	if v := view(); v.PrepSince != 0 || strings.HasPrefix(v.Activity, "preparing") {
		t.Fatalf("running lane activity %q, prep since %d", v.Activity, v.PrepSince)
	}
	got := logs.String()
	for _, want := range []string{
		"lane " + id + ": worktree prep (git) started",
		"lane " + id + ": fetch origin main started",
		"lane " + id + ": fetch origin main done in ",
		"lane " + id + ": worktree add started",
		"lane " + id + ": worktree add done in ",
		"lane " + id + ": worktree prep (git) done in ",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("log lacks %q:\n%s", want, got)
		}
	}
}

// A prep a dead supervisor left shows as preparing until the next one
// starts, which clears it and prepares the lane again.
func TestPrepStatusClearedOnRestart(t *testing.T) {
	e := newEnv(t, hooked, func(c *Config) { c.PrepWait = 10 * time.Millisecond })
	release := e.release()
	e.sv.beforePrep = func(ctx context.Context, _ string) {
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	id := e.submit("task")
	e.tickOnce()
	if at, err := Preparing(e.sv.S.DB, id); err != nil || at == 0 {
		t.Fatalf("preparing %d: %v", at, err)
	}
	e.cfg.PrepWait = time.Minute
	e.reopen()
	if at, err := Preparing(e.sv.S.DB, id); err != nil || at != 0 {
		t.Fatalf("preparing after a restart %d: %v", at, err)
	}
	e.tick()
	e.want(id, "running")
}

// A failed write of the preparing status neither fails the launch pass nor
// is forgotten: the next pass writes it, and the lane still launches.
func TestPrepStatusWriteRetried(t *testing.T) {
	logs := &syncBuffer{}
	e := newEnv(t, hooked, func(c *Config) { c.PrepWait, c.Log = 10*time.Millisecond, log.New(logs, "", 0) })
	release := e.release()
	e.sv.beforePrep = func(ctx context.Context, _ string) {
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	if _, err := e.sv.S.DB.Exec(`CREATE TRIGGER fail_prep BEFORE INSERT ON audit WHEN NEW.action = '` + ActionPrep +
		`' BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
		t.Fatal(err)
	}
	id := e.submit("task")
	e.tickOnce()
	e.want(id, "queued")
	if at, err := Preparing(e.sv.S.DB, id); err != nil || at != 0 {
		t.Fatalf("preparing %d: %v", at, err)
	}
	if !strings.Contains(logs.String(), "lane "+id+": auditing its worktree prep: ") {
		t.Fatalf("log:\n%s", logs.String())
	}
	if _, err := e.sv.S.DB.Exec(`DROP TRIGGER fail_prep`); err != nil {
		t.Fatal(err)
	}
	e.tickOnce()
	if at, err := Preparing(e.sv.S.DB, id); err != nil || at == 0 {
		t.Fatalf("preparing after the retry %d: %v", at, err)
	}
	e.unblock(release)
	<-e.sv.preps[id].done
	e.tickOnce()
	e.want(id, "running")
}

// A supervisor that can't end a stale preparing status still starts, and
// logs it.
func TestPrepStaleStatusWriteFails(t *testing.T) {
	e := newEnv(t, hooked, func(c *Config) { c.PrepWait = 10 * time.Millisecond })
	release := e.release()
	e.sv.beforePrep = func(ctx context.Context, _ string) {
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	id := e.submit("task")
	e.tickOnce()
	if at, err := Preparing(e.sv.S.DB, id); err != nil || at == 0 {
		t.Fatalf("preparing %d: %v", at, err)
	}
	if _, err := e.sv.S.DB.Exec(`CREATE TRIGGER fail_over BEFORE INSERT ON audit WHEN NEW.action = '` + ActionPrepOver +
		`' AND NEW.detail LIKE 'the supervisor restarted%' BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	e.cfg.Log, e.cfg.PrepWait = log.New(logs, "", 0), time.Minute
	e.reopen()
	if !strings.Contains(logs.String(), "lane "+id+": ending its stale worktree prep status: ") {
		t.Fatalf("log:\n%s", logs.String())
	}
	if _, err := e.sv.S.DB.Exec(`DROP TRIGGER fail_over`); err != nil {
		t.Fatal(err)
	}
	e.tick()
	e.want(id, "running")
}
