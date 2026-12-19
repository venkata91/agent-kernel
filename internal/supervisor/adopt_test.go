package supervisor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

func TestAdoptRefusesRetainedWorktree(t *testing.T) {
	parallelForgeTest(t)
	for _, state := range []string{"cancelled", "failed"} {
		t.Run(state, func(t *testing.T) {
			e, threads, l, head := newThreadEnv(t)
			r := e.launches(2)
			e.hook(r, adapter.HookBusy)
			if state == "cancelled" {
				e.send(CmdCancel, l.ID, Command{})
			} else {
				e.declare(r, worker.Declaration{Kind: worker.Fail, Note: "Cannot finish this round"})
				e.tick()
			}
			l = e.want(l.ID, state)
			f := &adoptForge{threadForge: threads, pr: devlane.ExistingPR{
				PR:    devlane.PR{Number: 1, URL: l.PRURL, State: "OPEN", HeadRefOid: head},
				Title: l.Title, Body: l.Task, Branch: l.Branch, Base: l.BaseBranch,
			}}
			e.sv.cfg.Forge, e.cfg.Forge = f, f
			id, evID, err := Adopt(e.sv.S, e.clk.Now(), Command{Repo: e.repo, PR: 1})
			if err != nil {
				t.Fatal(err)
			}
			e.tick()
			ev, err := store.GetEvent(e.sv.S.DB, evID)
			if err != nil || ev.Status != "done" || ev.Attempts != 1 || !strings.Contains(ev.Result, l.ID) ||
				!strings.Contains(ev.Result, "clean up or discard") {
				t.Fatalf("adoption did not clearly refuse the retained worktree: %+v: %v", ev, err)
			}
			if _, err := store.GetLane(e.sv.S.DB, id); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("refusal created a lane: %v", err)
			}
			if _, err := os.Stat(l.Worktree); err != nil {
				t.Fatalf("refusal removed the retained worktree: %v", err)
			}
			e.send(CmdDiscard, l.ID, Command{})
			e.want(l.ID, "closed")
			readopted, _, err := Adopt(e.sv.S, e.clk.Now(), Command{Repo: e.repo, PR: 1})
			if err != nil {
				t.Fatal(err)
			}
			e.tick()
			e.want(readopted, "following")
		})
	}
}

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

func TestAdoptRefusesRegisteredWorktree(t *testing.T) {
	parallelForgeTest(t)
	for _, kind := range []string{"main checkout", "linked checkout", "stale checkout"} {
		t.Run(kind, func(t *testing.T) {
			e, ff := newFollowEnv(t)
			git(t, e.repo, "branch", "hand-opened")
			git(t, e.repo, "push", "origin", "hand-opened")
			path := e.repo
			if kind == "main checkout" {
				git(t, e.repo, "checkout", "hand-opened")
			} else {
				path = filepath.Join(e.tmp, "user \"checkout\"\n")
				git(t, e.repo, "worktree", "add", path, "hand-opened")
				if kind == "stale checkout" {
					if err := os.RemoveAll(path); err != nil {
						t.Fatal(err)
					}
				}
			}
			f := &adoptForge{threadForge: &threadForge{followForge: ff}, pr: devlane.ExistingPR{
				PR: devlane.PR{Number: 81, URL: "https://github.com/o/r/pull/81", State: "OPEN",
					HeadRefOid: git(t, e.repo, "rev-parse", "hand-opened")},
				Title: "Hand opened", Body: "Keep existing behavior.", Branch: "hand-opened", Base: "main",
			}}
			e.sv.cfg.Forge, e.cfg.Forge = f, f
			id, evID, err := Adopt(e.sv.S, e.clk.Now(), Command{Repo: e.repo, PR: 81})
			if err != nil {
				t.Fatal(err)
			}
			e.tick()
			ev, err := store.GetEvent(e.sv.S.DB, evID)
			if err != nil || ev.Status != "done" || ev.Attempts != 1 || !strings.Contains(ev.Result, strconv.Quote(path)) {
				t.Fatalf("adoption did not clearly refuse the Git-registered checkout: %+v: %v", ev, err)
			}
			if _, err := store.GetLane(e.sv.S.DB, id); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("refusal created a lane: %v", err)
			}
			if kind == "stale checkout" {
				if !strings.Contains(ev.Result, "git worktree prune") {
					t.Fatalf("stale registration has no prune advice: %s", ev.Result)
				}
				git(t, e.repo, "worktree", "prune")
				id, _, err := Adopt(e.sv.S, e.clk.Now(), Command{Repo: e.repo, PR: 81})
				if err != nil {
					t.Fatal(err)
				}
				e.tick()
				e.want(id, "following")
			}
		})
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
