package supervisor

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	ids := []string{e.submitQueued("a"), e.submitQueued("b"), e.submitQueued("c")}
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
	id := e.submitQueued("task")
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
	timedOut, cancelled := e.submitQueued("a"), e.submitQueued("b")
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
