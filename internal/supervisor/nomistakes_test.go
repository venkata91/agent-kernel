package supervisor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// A no-mistakes lane is refused until the repo has a gate, then ends done
// with its branch on the gate and nothing on origin. The gate is a plain bare
// repo and the command a stub that records any call.
func TestNoMistakesDelivery(t *testing.T) {
	e := newEnv(t, hooked, nil)
	bin := t.TempDir()
	called := filepath.Join(e.tmp, "called")
	os.WriteFile(filepath.Join(bin, "no-mistakes"), []byte("#!/bin/sh\ntouch "+called+"\nexit 1\n"), 0o755)

	c := Command{Task: "x", Repo: e.repo, Delivery: devlane.DeliverNoMistakes, NoChecks: true}
	t.Setenv("PATH", "/usr/bin:/bin")
	if _, _, err := Submit(e.sv.S, e.clk.Now(), "", c); err == nil || !strings.Contains(err.Error(), "not on PATH") {
		t.Fatalf("no command: %v", err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	if _, _, err := Submit(e.sv.S, e.clk.Now(), "", c); err == nil || !strings.Contains(err.Error(), "no-mistakes init") {
		t.Fatalf("no gate: %v", err)
	}
	gate := filepath.Join(e.tmp, "gate.git")
	git(t, e.tmp, "init", "-q", "--bare", "-b", "main", gate)
	git(t, e.repo, "remote", "add", devlane.NoMistakesRemote, gate)

	id, _, err := Submit(e.sv.S, e.clk.Now(), "", c)
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	r := e.launches(1)
	if !strings.Contains(r.Spec.Prompt, "hands it to no-mistakes") {
		t.Fatalf("prompt:\n%s", r.Spec.Prompt)
	}
	e.commit(r, "a.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete, Note: "added a"})
	e.tick()
	l := e.want(id, "done")
	head := git(t, l.Worktree, "rev-parse", "HEAD")
	if got := git(t, gate, "rev-parse", "refs/heads/"+l.Branch); got != head || l.PRURL != "" || e.fg.creates != 0 {
		t.Fatalf("gate has %s, want %s; lane %+v", got, head, l)
	}
	if out := git(t, e.origin, "branch", "--list", l.Branch); out != "" {
		t.Fatalf("pushed to origin: %q", out)
	}
	if exists(called) {
		t.Fatal("the kernel ran no-mistakes itself")
	}

	// Cleanup waits for the pipeline to put the branch on origin.
	if res := e.send(CmdCleanup, id, Command{}); !strings.Contains(res, "not landed") {
		t.Fatalf("cleanup before the pipeline pushed: %q", res)
	}
	git(t, l.Worktree, "push", "-q", "origin", "HEAD:refs/heads/"+l.Branch)
	if res := e.send(CmdCleanup, id, Command{}); !strings.Contains(res, "worktree removed") {
		t.Fatalf("cleanup after the pipeline pushed: %q", res)
	}
	e.want(id, "closed")
}

// Checks run before the hand-off too, and a failure goes back to the worker
// with nothing pushed to the gate.
func TestNoMistakesAfterChecks(t *testing.T) {
	e := newEnv(t, hooked, nil)
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "no-mistakes"), []byte("#!/bin/sh\nexit 1\n"), 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	gate := filepath.Join(e.tmp, "gate.git")
	git(t, e.tmp, "init", "-q", "--bare", "-b", "main", gate)
	git(t, e.repo, "remote", "add", devlane.NoMistakesRemote, gate)
	id, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "x", Repo: e.repo, Delivery: devlane.DeliverNoMistakes,
		Checks: []string{"test -f ok.txt"}})

	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	r := e.launches(1)
	e.commit(r, "a.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	e.waitChecks()
	e.tick()
	l := e.want(id, "running")
	if out := git(t, gate, "branch", "--list", l.Branch); out != "" || l.VerifyAttempts != 1 {
		t.Fatalf("gate %q lane %+v", out, l)
	}
	r2 := e.launches(2)
	e.commit(r2, "ok.txt")
	e.declare(r2, worker.Declaration{Kind: worker.Complete})
	e.tick()
	e.waitChecks()
	e.tick()
	l = e.want(id, "done")
	if got := git(t, gate, "rev-parse", "refs/heads/"+l.Branch); got != git(t, l.Worktree, "rev-parse", "HEAD") {
		t.Fatalf("gate has %s", got)
	}
}

// The gate's URL is pinned at submit like origin's, so a worker that repoints
// the no-mistakes remote can't hand its branch elsewhere.
func TestNoMistakesGatePinned(t *testing.T) {
	e := newEnv(t, hooked, func(c *Config) { c.MaxAttempts = 2 })
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "no-mistakes"), []byte("#!/bin/sh\nexit 1\n"), 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	gate := filepath.Join(e.tmp, "gate.git")
	other := filepath.Join(e.tmp, "other.git")
	git(t, e.tmp, "init", "-q", "--bare", "-b", "main", gate)
	git(t, e.tmp, "init", "-q", "--bare", "-b", "main", other)
	git(t, e.repo, "remote", "add", devlane.NoMistakesRemote, gate)
	id, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "x", Repo: e.repo, Delivery: devlane.DeliverNoMistakes, NoChecks: true})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	r := e.launches(1)
	git(t, r.Spec.Worktree, "remote", "set-url", devlane.NoMistakesRemote, other)
	e.commit(r, "a.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	e.clk.Add(10)
	e.tick()
	dead, _ := store.ListEvents(e.sv.S.DB, "dead", id, 10)
	if len(dead) != 1 || !strings.Contains(dead[0].LastError, other) {
		t.Fatalf("dead %+v", dead)
	}
	if out := git(t, other, "branch", "--list"); out != "" {
		t.Fatalf("pushed to the new gate: %q", out)
	}
	git(t, e.repo, "remote", "set-url", devlane.NoMistakesRemote, gate)
	e.send(CmdRedrive, "", Command{Event: dead[0].ID})
	l := e.want(id, "done")
	if got := git(t, gate, "rev-parse", "refs/heads/"+l.Branch); got != git(t, l.Worktree, "rev-parse", "HEAD") {
		t.Fatalf("gate has %s", got)
	}
}
