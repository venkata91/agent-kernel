package supervisor

import (
	"context"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

type adoptForge struct {
	*threadForge
	pr devlane.ExistingPR
}

func (f *adoptForge) ReadPR(context.Context, string, int) (*devlane.ExistingPR, error) {
	p := f.pr
	return &p, nil
}

func TestAdoptPR(t *testing.T) {
	parallelForgeTest(t)
	e, ff := newFollowEnv(t)
	git(t, e.repo, "checkout", "-b", "hand-opened")
	git(t, e.repo, "push", "origin", "hand-opened")
	head := git(t, e.repo, "rev-parse", "HEAD")
	git(t, e.repo, "checkout", "main")
	f := &adoptForge{threadForge: &threadForge{followForge: ff}, pr: devlane.ExistingPR{
		PR:    devlane.PR{Number: 81, URL: "https://github.com/o/r/pull/81", State: "OPEN", HeadRefOid: head},
		Title: "Hand opened", Body: "Keep the accepted behavior.", Branch: "hand-opened", Base: "main",
	}}
	e.sv.cfg.Forge = f
	e.cfg.Forge = f
	id, _, err := Adopt(e.sv.S, e.clk.Now(), Command{Repo: e.repo, PR: 81})
	if err != nil {
		t.Fatal(err)
	}

	e.tick()
	l := e.want(id, "following")
	if l.Branch != "hand-opened" || l.Task != f.pr.Body || l.PRURL != f.pr.URL ||
		git(t, l.Worktree, "branch", "--show-current") != "hand-opened" {
		t.Fatalf("adopted lane: %+v", l)
	}
	if got, err := DeliveredHead(e.sv.S.DB, id); err != nil || got != head {
		t.Fatalf("head %q: %v", got, err)
	}
	e.send(CmdDiscard, id, Command{})
	e.want(id, "closed")
	if got := git(t, e.repo, "rev-parse", "refs/heads/hand-opened"); got != head {
		t.Fatal("discard deleted or changed the user's adopted branch")
	}
	readopted, _, err := Adopt(e.sv.S, e.clk.Now(), Command{Repo: e.repo, PR: 81})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	e.want(readopted, "following")
	f.pr.CrossRepo = true
	_, ev, err := Adopt(e.sv.S, e.clk.Now(), Command{Repo: e.repo, PR: 82})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	v, err := e.sv.S.DB.Query(`SELECT result FROM events WHERE id = ?`, ev)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	if !v.Next() {
		t.Fatal("missing refusal")
	}
	var result string
	if err := v.Scan(&result); err != nil || !strings.Contains(result, "fork") {
		t.Fatalf("fork refusal %q: %v", result, err)
	}
}

func TestAdoptedThreadFixSurvivesRestart(t *testing.T) {
	e, ff := newFollowEnv(t)
	git(t, e.repo, "checkout", "-b", "existing")
	git(t, e.repo, "commit", "--allow-empty", "-m", "original PR")
	git(t, e.repo, "push", "origin", "existing")
	head := git(t, e.repo, "rev-parse", "HEAD")
	git(t, e.repo, "checkout", "main")
	f := &adoptForge{threadForge: &threadForge{followForge: ff}, pr: devlane.ExistingPR{
		PR:    devlane.PR{Number: 81, URL: "https://github.com/o/r/pull/81", State: "OPEN", HeadRefOid: head},
		Title: "Existing PR", Body: "Keep existing behavior.", Branch: "existing", Base: "main",
	}}
	ff.forge.prs["existing"] = &f.pr.PR
	e.sv.cfg.Forge, e.cfg.Forge = f, f
	id, _, err := Adopt(e.sv.S, e.clk.Now(), Command{Repo: e.repo, PR: 81})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	l := e.want(id, "following")
	e.waitForge()
	e.tickOnce()
	ff.set(l.PRURL, green(l, head))
	f.threads = []devlane.PRThread{{ID: "thread-1", Comments: []devlane.ThreadComment{
		{ID: "new-comment", Author: "reviewer", Body: "Keep the guard while rebasing."},
	}}}
	e.clk.Add(1000)
	e.forgeTick()
	r := e.launches(1)
	e.hook(r, adapter.HookBusy)
	e.reopen()
	e.clk.Add(e.sv.cfg.FollowEvery)
	e.forgeTick()
	e.launches(1)
	e.hook(r, adapter.HookBusy)
	git(t, e.repo, "commit", "--allow-empty", "-m", "base advances")
	git(t, e.repo, "push", "origin", "main")
	git(t, l.Worktree, "fetch", "origin", "main")
	git(t, l.Worktree, "rebase", "origin/main")
	e.commit(r, "guard.txt")
	pushed := git(t, l.Worktree, "rev-parse", "HEAD")
	ff.set(l.PRURL, green(l, head))
	e.declare(r, worker.Declaration{Kind: worker.Complete, Note: "Kept guard after rebase",
		ThreadOutcomes: []store.ThreadOutcome{{Thread: "thread-1", Action: "fix", Reply: "Kept the guard after rebasing."}}})
	e.tick()
	e.want(id, "following")
	if got := git(t, e.origin, "rev-parse", "existing"); got != pushed {
		t.Fatalf("adopted branch has %s, want %s", got, pushed)
	}
	if ff.forge.opened() != 0 || len(f.posts()) != 1 || len(f.resolved) != 1 {
		t.Fatalf("created %d PRs, posts %q resolved %v", ff.forge.opened(), f.posts(), f.resolved)
	}
	ff.set(l.PRURL, green(l, pushed))
	e.reopen()
	e.clk.Add(e.sv.cfg.FollowEvery)
	e.forgeTick()
	e.launches(1)
	if len(f.posts()) != 1 {
		t.Fatal("restart duplicated the reply")
	}
}
