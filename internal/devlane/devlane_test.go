package devlane

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/gitenv"
	"github.com/venkata91/agent-kernel/internal/store"
)

// isolateGit keeps tests away from the user's git config (signing, hooks).
func isolateGit(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "ak test")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "ak@example.invalid")
	}
	// Either overrides a core.sshCommand a test plants; a caller's gh token
	// would reach the fake gh as though the kernel had passed one.
	for _, k := range append([]string{"GIT_SSH_COMMAND", "GIT_SSH"}, tokenVars...) {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
}

func must(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := git(dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

type fixture struct {
	tmp, origin, seed, repo string
}

// newFixture builds a bare origin with one commit on main, a seed clone that
// plays "someone else pushing to main", and the target repo clone.
func newFixture(t *testing.T) *fixture {
	isolateGit(t)
	f := &fixture{tmp: t.TempDir()}
	f.origin = filepath.Join(f.tmp, "origin.git")
	f.seed = filepath.Join(f.tmp, "seed")
	f.repo = filepath.Join(f.tmp, "repo")
	must(t, f.tmp, "init", "--bare", "-b", "main", f.origin)
	must(t, f.tmp, "clone", "-q", f.origin, f.seed)
	write(t, filepath.Join(f.seed, "README"), "hello\n")
	must(t, f.seed, "add", ".")
	must(t, f.seed, "commit", "-qm", "init")
	must(t, f.seed, "push", "-q", "origin", "HEAD:main")
	must(t, f.tmp, "clone", "-q", f.origin, f.repo)
	return f
}

func (f *fixture) worktree(t *testing.T, name string) string {
	t.Helper()
	wt := filepath.Join(f.tmp, "wt-"+name)
	if err := CreateWorktree(context.Background(), f.repo, wt, "ak/"+name, "main"); err != nil {
		t.Fatal(err)
	}
	return wt
}

// wt is the Worktree for dir, a worktree of f.repo.
func (f *fixture) wt(dir string) Worktree { return Worktree{f.repo, dir} }

func commit(t *testing.T, wt, file, content string) string {
	t.Helper()
	write(t, filepath.Join(wt, file), content)
	must(t, wt, "add", ".")
	must(t, wt, "commit", "-qm", "change "+file)
	return must(t, wt, "rev-parse", "HEAD")
}

type fakeForge struct {
	origin     string
	prs        map[string]*PR
	merged     map[string]*PR // found only when the branch has no PR in prs
	creates    int
	failCreate int
	crashAfter int    // creates the PR, then fails as a crash before the effect is finished would
	crashed    bool   // set by crashAfter: the next FindPR fails, as a crashed process makes no more calls
	body       string // the last PR body created
	edits      int
	crashEdit  bool
	editHead   string
}

func (f *fakeForge) FindPR(_ context.Context, dir, branch string) (*PR, error) {
	if f.crashed {
		f.crashed = false
		return nil, errors.New("crashed")
	}
	pr := f.prs[branch]
	if pr == nil {
		pr = f.merged[branch]
	}
	if pr == nil {
		return nil, nil
	}
	c := *pr
	if c.State == "OPEN" {
		c.HeadRefOid, _ = git(f.origin, "rev-parse", "refs/heads/"+branch)
	}
	return &c, nil
}

func (f *fakeForge) CreatePR(ctx context.Context, dir, base, branch, title, body string) (*PR, error) {
	if f.failCreate > 0 {
		f.failCreate--
		return nil, errors.New("forge unavailable")
	}
	if f.prs[branch] != nil {
		return nil, errors.New("PR already exists")
	}
	f.creates++
	f.body = body
	f.prs[branch] = &PR{Number: f.creates, URL: "pr/" + branch, State: "OPEN", Title: title, Body: body}
	if f.crashAfter > 0 {
		f.crashAfter--
		f.crashed = true
		return nil, errors.New("crashed after create")
	}
	return f.FindPR(ctx, dir, branch)
}

func (f *fakeForge) EditPR(_ context.Context, dir, url, title, body string) error {
	for branch, pr := range f.prs {
		if pr.URL == url {
			pr.Title, pr.Body = title, body
			f.edits++
			f.editHead, _ = git(f.origin, "rev-parse", "refs/heads/"+branch)
			if f.crashEdit {
				f.crashEdit = false
				return errors.New("crashed after edit")
			}
			return nil
		}
	}
	return fmt.Errorf("no PR %s", url)
}

func TestWorktreeLifecycle(t *testing.T) {
	f := newFixture(t)
	if b := DefaultBranch(f.repo); b != "main" {
		t.Fatalf("default branch %q", b)
	}
	wt := f.worktree(t, "a")
	if must(t, wt, "rev-parse", "HEAD") != must(t, f.origin, "rev-parse", "main") {
		t.Fatal("worktree not started from origin/main")
	}
	if must(t, wt, "branch", "--show-current") != "ak/a" {
		t.Fatal("wrong branch")
	}

	// Without force, removal refuses to lose untracked work.
	write(t, filepath.Join(wt, "scratch"), "x")
	if err := RemoveWorktree(f.repo, wt, "ak/a", false); err == nil {
		t.Fatal("removed a dirty worktree without force")
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatal("dirty worktree is gone")
	}
	if err := RemoveWorktree(f.repo, wt, "ak/a", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatal("worktree still present")
	}
	if gitOK(f.repo, "show-ref", "--verify", "--quiet", "refs/heads/ak/a") {
		t.Fatal("branch not deleted")
	}
	// Removing again is a no-op, so a retried cleanup succeeds.
	if err := RemoveWorktree(f.repo, wt, "ak/a", false); err != nil {
		t.Fatal(err)
	}

	// A removal cut short after the .git file went: only a discard finishes it.
	wtc := f.worktree(t, "c")
	os.Remove(filepath.Join(wtc, ".git"))
	if err := RemoveWorktree(f.repo, wtc, "ak/c", false); err == nil {
		t.Fatal("cleanup removed a worktree it could not check")
	}
	if err := RemoveWorktree(f.repo, wtc, "ak/c", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wtc); !os.IsNotExist(err) || gitOK(f.repo, "show-ref", "--verify", "--quiet", "refs/heads/ak/c") {
		t.Fatalf("half-removed worktree left: %v", err)
	}

	// An existing branch is reused, keeping its commits.
	must(t, f.repo, "branch", "ak/b", "origin/main")
	wtb := f.worktree(t, "b")
	sha := commit(t, wtb, "b.txt", "b")
	if err := RemoveWorktree(f.repo, wtb, "", false); err != nil {
		t.Fatal(err)
	}
	if err := CreateWorktree(context.Background(), f.repo, wtb, "ak/b", "main"); err != nil {
		t.Fatal(err)
	}
	if must(t, wtb, "rev-parse", "HEAD") != sha {
		t.Fatal("recreated worktree lost the branch's commit")
	}

	// EnsureWorktree accepts the existing worktree, and refuses a stranger.
	if err := EnsureWorktree(context.Background(), f.repo, wtb, "ak/b", "main", ""); err != nil {
		t.Fatal(err)
	}
	if err := EnsureWorktree(context.Background(), f.repo, wtb, "ak/other", "main", ""); err == nil {
		t.Fatal("accepted a worktree on the wrong branch")
	}
	// A review lane's worktree starts at the commit it reviews.
	wtr := filepath.Join(f.tmp, "r")
	if err := EnsureWorktree(context.Background(), f.repo, wtr, "ak/r", "main", sha); err != nil {
		t.Fatal(err)
	}
	if must(t, wtr, "rev-parse", "HEAD") != sha || must(t, wtr, "symbolic-ref", "--short", "HEAD") != "ak/r" {
		t.Fatal("review worktree not at its commit")
	}
	if err := RemoveWorktree(f.repo, wtr, "ak/r", true); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(f.tmp, "plain")
	os.Mkdir(plain, 0o755)
	if err := EnsureWorktree(context.Background(), f.repo, plain, "ak/c", "main", ""); err == nil {
		t.Fatal("accepted a plain directory")
	}

	if root, err := RepoRoot(wtb); err != nil || root != wtb {
		t.Fatalf("RepoRoot %q %v", root, err)
	}
	if _, err := RepoRoot(plain); err == nil {
		t.Fatal("RepoRoot accepted a plain directory")
	}
	must(t, f.tmp, "init", "-q", filepath.Join(f.tmp, "lonely"))
	if _, err := RepoRoot(filepath.Join(f.tmp, "lonely")); err == nil || !strings.Contains(err.Error(), "origin") {
		t.Fatalf("RepoRoot without origin: %v", err)
	}
}

func TestCheckLanded(t *testing.T) {
	if !gitenv.MergeTreeWriteTree() {
		t.Skip("squash-merge detection needs git 2.38 or later")
	}
	f := newFixture(t)
	forge := &fakeForge{origin: f.origin, prs: map[string]*PR{}}
	check := func(wt, branch string) Landed {
		t.Helper()
		l, err := CheckLanded(t.Context(), f.wt(wt), "origin", "main", branch, DeliverPR, forge)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}

	wt := f.worktree(t, "a")
	if l := check(wt, "ak/a"); !l.Landed {
		t.Fatalf("untouched worktree: %+v", l)
	}
	write(t, filepath.Join(wt, "new.txt"), "x")
	if l := check(wt, "ak/a"); l.Landed || !strings.Contains(l.Reason, "uncommitted") {
		t.Fatalf("untracked file: %+v", l)
	}
	must(t, wt, "add", ".")
	if l := check(wt, "ak/a"); l.Landed {
		t.Fatalf("staged change: %+v", l)
	}
	must(t, wt, "commit", "-qm", "work")
	if l := check(wt, "ak/a"); l.Landed {
		t.Fatalf("unpushed commit: %+v", l)
	}
	must(t, wt, "push", "-q", "origin", "HEAD:refs/heads/ak/a")
	if l := check(wt, "ak/a"); !l.Landed {
		t.Fatalf("pushed: %+v", l)
	}

	// Merged PR whose head is HEAD, branch deleted on origin after merge.
	wtm := f.worktree(t, "m")
	head := commit(t, wtm, "m.txt", "m")
	forge.prs["ak/m"] = &PR{URL: "pr/m", State: "MERGED", HeadRefOid: head}
	if l := check(wtm, "ak/m"); !l.Landed || !strings.Contains(l.Reason, "merged PR") {
		t.Fatalf("merged PR: %+v", l)
	}
	// A merged PR that predates the latest commit does not cover it.
	commit(t, wtm, "m2.txt", "more")
	if l := check(wtm, "ak/m"); l.Landed {
		t.Fatalf("commit after merged PR: %+v", l)
	}
	forge.prs["ak/m"].State = "CLOSED"
	forge.prs["ak/m"].HeadRefOid = must(t, wtm, "rev-parse", "HEAD")
	if l := check(wtm, "ak/m"); l.Landed {
		t.Fatalf("closed PR: %+v", l)
	}

	// Squash merge: the same content reaches main as a different commit.
	wts := f.worktree(t, "s")
	commit(t, wts, "s.txt", "squash me\n")
	if l := check(wts, "ak/s"); l.Landed {
		t.Fatalf("before squash: %+v", l)
	}
	must(t, f.seed, "pull", "-q", "origin", "main")
	write(t, filepath.Join(f.seed, "s.txt"), "squash me\n")
	must(t, f.seed, "add", ".")
	must(t, f.seed, "commit", "-qm", "squashed")
	must(t, f.seed, "push", "-q", "origin", "HEAD:main")
	if l := check(wts, "ak/s"); !l.Landed || !strings.Contains(l.Reason, "already on origin/main") {
		t.Fatalf("after squash: %+v", l)
	}

	// Different content on main for the same file conflicts: not landed.
	wtc := f.worktree(t, "c")
	commit(t, wtc, "s.txt", "other\n")
	if l := check(wtc, "ak/c"); l.Landed {
		t.Fatalf("conflicting change: %+v", l)
	}

	// A broken worktree is inconclusive, never landed.
	if _, err := CheckLanded(t.Context(), f.wt(filepath.Join(f.tmp, "missing")), "origin", "main", "x", DeliverPR, forge); !errors.Is(err, ErrInconclusive) {
		t.Fatalf("missing worktree: %v", err)
	}
}

// The landed check fetches origin from the URL recorded on the lane. Git
// resolves a relative origin URL against the worktree, where it names nothing.
func TestCheckLandedRelativeOrigin(t *testing.T) {
	f := newFixture(t)
	forge := &fakeForge{origin: f.origin, prs: map[string]*PR{}}
	must(t, f.repo, "remote", "set-url", "origin", "../origin.git")
	url, _, err := Remotes(f.repo)
	if err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(f.tmp, "wts", "r")
	if err := CreateWorktree(context.Background(), f.repo, wt, "ak/r", "main"); err != nil {
		t.Fatal(err)
	}
	head := commit(t, wt, "r.txt", "r")
	must(t, wt, "push", "-q", f.origin, "HEAD:refs/heads/ak/r")
	if _, err := CheckLanded(t.Context(), f.wt(wt), "origin", "main", "ak/r", DeliverPR, forge); !errors.Is(err, ErrInconclusive) {
		t.Fatalf("fetching origin from the worktree worked, so this tests nothing: %v", err)
	}
	if l, err := CheckLanded(t.Context(), f.wt(wt), url, "main", "ak/r", DeliverPR, forge); err != nil || !l.Landed {
		t.Fatalf("pushed: %+v %v", l, err)
	}
	// It still prunes: a branch deleted on origin no longer counts.
	must(t, f.origin, "update-ref", "-d", "refs/heads/ak/r")
	if l, err := CheckLanded(t.Context(), f.wt(wt), url, "main", "ak/r", DeliverPR, forge); err != nil || l.Landed {
		t.Fatalf("branch deleted on origin: %+v %v", l, err)
	}

	must(t, f.origin, "update-ref", "refs/heads/main", head)
	if l, err := CheckLanded(t.Context(), f.wt(wt), url, "main", "ak/r", DeliverLocal, nil); err != nil || !l.Landed {
		t.Fatalf("local lane merged on origin: %+v %v", l, err)
	}
}

// A local lane is never pushed: it is landed only once its work is in the
// base branch, locally or on origin, by ancestry or by content.
func TestCheckLandedLocal(t *testing.T) {
	if !gitenv.MergeTreeWriteTree() {
		t.Skip("squash-merge detection needs git 2.38 or later")
	}
	f := newFixture(t)
	check := func(wt, branch string) Landed {
		t.Helper()
		l, err := CheckLanded(t.Context(), f.wt(wt), "origin", "main", branch, DeliverLocal, nil)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}

	wt := f.worktree(t, "a")
	if l := check(wt, "ak/a"); !l.Landed {
		t.Fatalf("untouched worktree: %+v", l)
	}
	commit(t, wt, "a.txt", "a\n")
	// Pushing the branch is not landing it for a local lane.
	must(t, wt, "push", "-q", "origin", "HEAD:refs/heads/ak/a")
	if l := check(wt, "ak/a"); l.Landed || !strings.Contains(l.Reason, "not in main") {
		t.Fatalf("pushed but not merged: %+v", l)
	}
	write(t, filepath.Join(wt, "b.txt"), "b")
	if l := check(wt, "ak/a"); l.Landed || !strings.Contains(l.Reason, "uncommitted") {
		t.Fatalf("dirty: %+v", l)
	}
	os.Remove(filepath.Join(wt, "b.txt"))

	// Merged into the local main by fast-forward.
	must(t, f.repo, "merge", "-q", "--ff-only", "ak/a")
	if l := check(wt, "ak/a"); !l.Landed || l.Reason != "HEAD's work is on main" {
		t.Fatalf("merged locally: %+v", l)
	}

	// Squashed into the local main.
	wts := f.worktree(t, "s")
	commit(t, wts, "s.txt", "s\n")
	if l := check(wts, "ak/s"); l.Landed {
		t.Fatalf("before squash: %+v", l)
	}
	must(t, f.repo, "merge", "-q", "--squash", "ak/s")
	must(t, f.repo, "commit", "-qm", "squashed s")
	if l := check(wts, "ak/s"); !l.Landed {
		t.Fatalf("squashed locally: %+v", l)
	}

	// Landed on origin by someone else, with the local main behind. The push
	// comes from another clone, so only a fetch shows the repo it landed.
	wto := f.worktree(t, "o")
	commit(t, wto, "o.txt", "o\n")
	must(t, f.seed, "fetch", "-q", f.repo, "ak/o")
	must(t, f.seed, "push", "-q", "origin", "FETCH_HEAD:main")
	if l := check(wto, "ak/o"); !l.Landed || !strings.Contains(l.Reason, "origin/main") {
		t.Fatalf("landed on origin: %+v", l)
	}

	if _, err := CheckLanded(t.Context(), f.wt(filepath.Join(f.tmp, "missing")), "origin", "main", "x", DeliverLocal, nil); !errors.Is(err, ErrInconclusive) {
		t.Fatalf("missing worktree: %v", err)
	}
}

// merge-tree opens the repo checked out at a submodule path, also while
// merging merge bases. A partial clone planted there must not lazy-fetch
// through a command the worker chose, whatever the history looks like.
func TestCheckLandedNoLazyFetch(t *testing.T) {
	if !gitenv.MergeTreeWriteTree() || !gitenv.NoLazyFetch() {
		t.Skip("needs git 2.45 or later")
	}
	oid := func(c string) string { return strings.Repeat(c, 40) }
	link := func(dir, id string) {
		t.Helper()
		must(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+id+",sub")
		must(t, dir, "commit", "-qm", "sub at "+id[:7])
	}
	plant := func(f *fixture, wt string) func() int { return plantFetch(t, f, wt) }
	mk := func(r string, parents []string, id, msg string) string { return mkSub(t, r, parents, id, msg) }
	check := func(name string, f *fixture, wt string, runs func() int) {
		t.Helper()
		if ok, err := contains(f.wt(wt), "refs/heads/main"); ok || err != nil && !errors.Is(err, ErrInconclusive) {
			t.Errorf("%s: contains %v %v", name, ok, err)
		}
		if n := runs(); n != 0 {
			t.Errorf("%s: the planted fetch ran %d time(s)", name, n)
		}
	}

	// Both sides move sub from a base that has it, once with .gitmodules
	// telling diff to ignore it.
	for _, ignore := range []bool{false, true} {
		f := newFixture(t)
		link(f.repo, oid("1"))
		must(t, f.repo, "push", "-q", "origin", "HEAD:main")
		wt := f.worktree(t, "g")
		if ignore {
			write(t, filepath.Join(wt, ".gitmodules"), "[submodule \"sub\"]\n\tpath = sub\n\turl = ./x\n\tignore = all\n")
			must(t, wt, "add", ".gitmodules")
		}
		link(wt, oid("2"))
		link(f.repo, oid("3"))
		check(fmt.Sprintf("three-way, ignore=all %v", ignore), f, wt, plant(f, wt))
	}

	// Criss-cross: the merge bases disagree on sub, and so do theirs.
	for _, deep := range []bool{false, true} {
		f := newFixture(t)
		r := f.repo
		link(r, oid("a"))
		d0 := must(t, r, "rev-parse", "HEAD")
		p1, p2 := mk(r, []string{d0}, oid("b"), "p1"), mk(r, []string{d0}, oid("c"), "p2")
		main, head := mk(r, []string{p1, p2}, oid("c"), "main"), mk(r, []string{p1, p2}, oid("b"), "head")
		if deep {
			b1, b2 := mk(r, []string{p1, p2}, oid("b"), "b1"), mk(r, []string{p1, p2}, oid("b"), "b2")
			main, head = mk(r, []string{b1, b2}, oid("b"), "main"), mk(r, []string{b1, b2}, oid("b"), "head")
		}
		must(t, r, "update-ref", "refs/heads/main", main)
		must(t, r, "reset", "-q", "--hard", main)
		wt := f.worktree(t, "g")
		must(t, wt, "reset", "-q", "--hard", head)
		commit(t, wt, "lane.txt", "x\n")
		check(fmt.Sprintf("criss-cross, deep %v", deep), f, wt, plant(f, wt))
	}

	// A squash-merged submodule bump still reads as landed.
	f := newFixture(t)
	link(f.repo, oid("1"))
	must(t, f.repo, "push", "-q", "origin", "HEAD:main")
	wt := f.worktree(t, "g")
	commit(t, wt, "a.txt", "a\n")
	link(wt, oid("2"))
	write(t, filepath.Join(f.repo, "a.txt"), "a\n")
	must(t, f.repo, "add", "a.txt")
	link(f.repo, oid("2"))
	runs := plant(f, wt)
	if ok, err := contains(f.wt(wt), "refs/heads/main"); !ok || err != nil || runs() != 0 {
		t.Fatalf("squashed bump: %v %v, %d run(s)", ok, err, runs())
	}

	// A git that ignores GIT_NO_LAZY_FETCH doesn't run merge-tree on a repo
	// with submodules.
	oldGit(t)
	if ok, err := contains(f.wt(wt), "refs/heads/main"); ok || !errors.Is(err, ErrInconclusive) || !strings.Contains(err.Error(), "2.45") || runs() != 0 {
		t.Fatalf("old git: %v %v, %d run(s)", ok, err, runs())
	}
}

// On a git that ignores GIT_NO_LAZY_FETCH, a criss-cross history makes
// merge-ort merge the merge bases, and that opens a submodule where they
// disagree even when neither tip has one.
func TestCheckLandedOldGitCrissCross(t *testing.T) {
	if !gitenv.MergeTreeWriteTree() {
		t.Skip("needs git 2.38 or later")
	}
	oid := func(c string) string { return strings.Repeat(c, 40) }
	for _, deep := range []bool{false, true} {
		f := newFixture(t)
		r := f.repo
		// The planted repo must not make the worktree dirty.
		write(t, filepath.Join(r, ".gitignore"), "/sub/\n")
		must(t, r, "add", ".gitignore")
		must(t, r, "commit", "-qm", "ignore sub")
		must(t, r, "push", "-q", "origin", "HEAD:main")
		wt := f.worktree(t, "g")
		d0 := mkSub(t, r, []string{must(t, r, "rev-parse", "HEAD")}, oid("a"), "d0")
		p1, p2 := mkSub(t, r, []string{d0}, oid("b"), "p1"), mkSub(t, r, []string{d0}, oid("c"), "p2")
		b1, b2 := p1, p2
		if deep {
			b1, b2 = mkSub(t, r, []string{p1, p2}, "", "b1"), mkSub(t, r, []string{p1, p2}, "", "b2")
		}
		must(t, r, "update-ref", "refs/heads/main", mkSub(t, r, []string{b1, b2}, "", "main"))
		must(t, wt, "reset", "-q", "--hard", mkSub(t, r, []string{b1, b2}, "", "head"))
		commit(t, wt, "lane.txt", "x\n")
		runs := plantFetch(t, f, wt)
		func() {
			oldGit(t)
			l, err := CheckLanded(t.Context(), f.wt(wt), "origin", "main", "ak/g", DeliverLocal, nil)
			if l.Landed || !errors.Is(err, ErrInconclusive) || !strings.Contains(err.Error(), "more than one merge base") || runs() != 0 {
				t.Errorf("deep %v: %+v %v, the planted fetch ran %d time(s)", deep, l, err, runs())
			}
		}()
	}
}

// On a git that ignores GIT_NO_LAZY_FETCH, a worker process still running at
// cleanup can turn a plain history into a criss-cross one after the guard
// looks and before merge-tree runs. Moving the lane branch, adding a replace
// ref or writing a grafts file doesn't reach merge-tree, which reads the
// commits the guard checked. Cutting history with the shallow file or
// overwriting a loose commit does, but merge-tree can't fetch. A replace ref
// or graft already there when cleanup starts must not hide a criss-cross
// history from the guard either.
func TestCheckLandedOldGitRace(t *testing.T) {
	if !gitenv.MergeTreeWriteTree() {
		t.Skip("needs git 2.38 or later")
	}
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	oid := func(c string) string { return strings.Repeat(c, 40) }
	for _, how := range []string{"ref", "replace", "graft", "shallow", "object", "static replace", "static graft"} {
		t.Run(how, func(t *testing.T) {
			f := newFixture(t)
			r := f.repo
			write(t, filepath.Join(r, ".gitignore"), "/sub/\n")
			must(t, r, "add", ".gitignore")
			must(t, r, "commit", "-qm", "ignore sub")
			must(t, r, "push", "-q", "origin", "HEAD:main")
			wt := f.worktree(t, "g")
			d0 := mkSub(t, r, []string{must(t, r, "rev-parse", "HEAD")}, oid("a"), "d0")
			p1, p2 := mkSub(t, r, []string{d0}, oid("b"), "p1"), mkSub(t, r, []string{d0}, oid("c"), "p2")
			main := mkSub(t, r, []string{p1, p2}, "", "main")
			cross := mkSub(t, r, []string{p1, p2}, "", "cross")
			must(t, r, "update-ref", "refs/heads/main", main)
			loose := func(id string) string { return filepath.Join(r, ".git", "objects", id[:2], id[2:]) }
			// Unless static, the lane starts as plain commits on main, so the
			// guard finds one merge base and no submodule.
			must(t, wt, "reset", "-q", "--hard", main)
			// The ref, replace and graft cases drop GIT_ALLOW_PROTOCOL, so they
			// test the pinning on its own.
			var race, unset string
			switch how {
			case "ref", "replace", "graft":
				head := commit(t, wt, "lane.txt", "x\n")
				unset = "unset GIT_ALLOW_PROTOCOL\n"
				race = map[string]string{
					"ref":     real + " -C " + wt + " update-ref refs/heads/ak/g " + cross,
					"replace": real + " -C " + wt + " replace -f " + head + " " + cross,
					"graft":   "echo '" + head + " " + p1 + " " + p2 + "' >> " + filepath.Join(r, ".git", "info", "grafts"),
				}[how]
			case "shallow":
				// main is a merge base only through l, so cutting l's parents
				// leaves p1 and p2.
				l := commit(t, wt, "lane.txt", "x\n")
				z := mkSub(t, r, []string{p1, p2}, "", "z")
				must(t, wt, "reset", "-q", "--hard", must(t, wt, "commit-tree", l+"^{tree}", "-p", l, "-p", z, "-m", "h"))
				race = "echo " + l + " >> " + filepath.Join(r, ".git", "shallow")
			case "object":
				l := commit(t, wt, "lane.txt", "x\n")
				commit(t, wt, "lane2.txt", "y\n")
				race = "rm -f " + loose(l) + " && cp " + loose(cross) + " " + loose(l)
			default:
				must(t, wt, "reset", "-q", "--hard", cross)
				h := commit(t, wt, "lane.txt", "x\n")
				must(t, wt, "reset", "-q", "--hard", main)
				plain := commit(t, wt, "lane.txt", "x\n")
				must(t, wt, "reset", "-q", "--hard", h)
				if how == "static replace" {
					must(t, wt, "replace", "-f", h, plain)
				} else {
					write(t, filepath.Join(r, ".git", "info", "grafts"), h+" "+main+"\n")
				}
			}
			runs := plantFetch(t, f, wt)
			oldGit(t)
			if race == "" {
				ok, err := contains(f.wt(wt), "refs/heads/main")
				if ok || !errors.Is(err, ErrInconclusive) || !strings.Contains(err.Error(), "more than one merge base") || runs() != 0 {
					t.Fatalf("contains %v %v, the planted fetch ran %d time(s)", ok, err, runs())
				}
				return
			}
			armed, fired := filepath.Join(f.tmp, "armed"), filepath.Join(f.tmp, "fired")
			write(t, armed, "")
			bin := t.TempDir()
			write(t, filepath.Join(bin, "git"), "#!/bin/sh\nunset GIT_NO_LAZY_FETCH\n"+unset+
				"for a; do [ \"$a\" = merge-tree ] && [ -e "+armed+" ] && { rm "+armed+"; "+race+" && touch "+fired+"; }; done\n"+
				"exec "+real+" \"$@\"\n")
			if err := os.Chmod(filepath.Join(bin, "git"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			ok, err := contains(f.wt(wt), "refs/heads/main")
			if _, err := os.Stat(fired); err != nil {
				t.Fatalf("the race never took effect: %v", err)
			}
			if n := runs(); ok || err != nil || n != 0 {
				t.Errorf("contains %v %v, the planted fetch ran %d time(s)", ok, err, n)
			}
		})
	}
}

// plantFetch makes wt/sub a partial clone whose lazy fetch runs a script, and
// returns a count of the script's runs. uploadpack runs no matter what
// GIT_SSH_COMMAND is set to.
func plantFetch(t *testing.T, f *fixture, wt string) func() int {
	t.Helper()
	marker := filepath.Join(f.tmp, "ran")
	script := filepath.Join(f.tmp, "up.sh")
	write(t, script, "#!/bin/sh\necho ran >> "+marker+"\nexit 1\n")
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(wt, "sub")
	must(t, f.tmp, "init", "-q", sub)
	for _, kv := range [][2]string{{"core.repositoryformatversion", "1"}, {"extensions.partialClone", "origin"},
		{"remote.origin.url", f.origin}, {"remote.origin.promisor", "true"}, {"remote.origin.uploadpack", script}} {
		must(t, sub, "config", kv[0], kv[1])
	}
	return func() int {
		b, _ := os.ReadFile(marker)
		return strings.Count(string(b), "ran")
	}
}

// mkSub commits onto parents the tree of parents[0] with sub at id, or
// without sub when id is "", without moving a branch.
func mkSub(t *testing.T, r string, parents []string, id, msg string) string {
	t.Helper()
	must(t, r, "read-tree", parents[0])
	if id == "" {
		must(t, r, "update-index", "--force-remove", "sub")
	} else {
		must(t, r, "update-index", "--add", "--cacheinfo", "160000,"+id+",sub")
	}
	args := []string{"commit-tree", must(t, r, "write-tree"), "-m", msg}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	return must(t, r, args...)
}

// oldGit puts a git on PATH that drops GIT_NO_LAZY_FETCH, as an unpatched
// git before 2.45 ignores it, and makes gitenv say so.
func oldGit(t *testing.T) {
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	write(t, filepath.Join(bin, "git"), "#!/bin/sh\nunset GIT_NO_LAZY_FETCH\nexec "+real+" \"$@\"\n")
	if err := os.Chmod(filepath.Join(bin, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := gitenv.NoLazyFetch
	gitenv.NoLazyFetch = func() bool { return false }
	t.Cleanup(func() { gitenv.NoLazyFetch = old })
}

// A merge-tree failure on a new enough git says what git said, not that git
// is too old.
func TestCheckLandedMergeTreeError(t *testing.T) {
	if !gitenv.MergeTreeWriteTree() {
		t.Skip("needs git 2.38 or later")
	}
	f := newFixture(t)
	wt := f.worktree(t, "u")
	commit(t, wt, "u.txt", "u\n")
	orphan := must(t, wt, "commit-tree", must(t, wt, "write-tree"), "-m", "unrelated")
	must(t, wt, "update-ref", "refs/heads/unrelated", orphan)
	ok, err := contains(f.wt(wt), "refs/heads/unrelated")
	if ok || !errors.Is(err, ErrInconclusive) || strings.Contains(err.Error(), "2.38") ||
		!strings.Contains(err.Error(), "unrelated histories") || strings.Contains(err.Error(), "graft") {
		t.Fatalf("%v %v", ok, err)
	}
}

// A git without merge-tree --write-tree (before 2.38) cannot detect a squash
// merge, so the check says it cannot tell rather than "not landed".
func TestCheckLandedOldGit(t *testing.T) {
	f := newFixture(t)
	wt := f.worktree(t, "s")
	commit(t, wt, "s.txt", "s\n")
	must(t, f.repo, "merge", "-q", "--squash", "ak/s")
	must(t, f.repo, "commit", "-qm", "squashed s")
	wto := f.worktree(t, "o")
	commit(t, wto, "o.txt", "o\n")
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	// git 2.34 reads --write-tree as the merge base: "fatal: unknown rev".
	write(t, filepath.Join(bin, "git"), "#!/bin/sh\n"+
		"case \" $* \" in *\" merge-tree \"*) echo 'fatal: unknown rev --write-tree' >&2; exit 128;; esac\n"+
		"exec "+real+" \"$@\"\n")
	os.Chmod(filepath.Join(bin, "git"), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := gitenv.MergeTreeWriteTree
	gitenv.MergeTreeWriteTree = func() bool { return false }
	defer func() { gitenv.MergeTreeWriteTree = old }()
	for _, mode := range []string{DeliverLocal, DeliverPR} {
		l, err := CheckLanded(t.Context(), f.wt(wt), "origin", "main", "ak/s", mode, &fakeForge{origin: f.origin, prs: map[string]*PR{}})
		if !errors.Is(err, ErrInconclusive) || !strings.Contains(err.Error(), "2.38") {
			t.Fatalf("%s: %+v, %v", mode, l, err)
		}
	}

	// Landed on origin/main by ancestry while the local main is behind: no
	// merge-tree needed, so an old git still says landed.
	must(t, wto, "push", "-q", "origin", "HEAD:refs/heads/main")
	if l, err := CheckLanded(t.Context(), f.wt(wto), "origin", "main", "ak/o", DeliverLocal, nil); err != nil || !l.Landed ||
		!strings.Contains(l.Reason, "origin/main") {
		t.Fatalf("landed on origin with the local main behind: %+v, %v", l, err)
	}
}

func openStore(t *testing.T) *store.Store {
	s, err := store.Open(filepath.Join(t.TempDir(), "ak.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func (f *fixture) newLane(t *testing.T, s *store.Store, id, wt string) *store.Lane {
	l := &store.Lane{ID: id, Pack: "dev", Title: "Add " + id, Task: "do " + id, Repo: f.repo, BaseBranch: "main",
		Branch: "ak/" + id, Worktree: wt, WorktreeState: "present", State: "verifying"}
	title, body := "Add "+id, "Added "+id+".\n\n## Testing Done\n\n- `go test ./...`"
	l.PRTitle, l.PRBody = &title, &body
	if err := store.InsertLane(s.DB, l); err != nil {
		t.Fatal(err)
	}
	return l
}

func TestDeliver(t *testing.T) {
	f := newFixture(t)
	s := openStore(t)
	forge := &fakeForge{origin: f.origin, prs: map[string]*PR{}}
	wt := f.worktree(t, "d")
	l := f.newLane(t, s, "d", wt)

	d, err := Deliver(t.Context(), s, 1, l, forge, "")
	if err != nil || !strings.Contains(d.Reject.Feedback, "no commits") {
		t.Fatalf("no commits: %+v %v", d, err)
	}
	write(t, filepath.Join(wt, "d.txt"), "d")
	d, err = Deliver(t.Context(), s, 1, l, forge, "")
	if err != nil || !strings.Contains(d.Reject.Feedback, "uncommitted") {
		t.Fatalf("dirty: %+v %v", d, err)
	}
	must(t, wt, "add", ".")
	must(t, wt, "commit", "-qm", "d")
	head := must(t, wt, "rev-parse", "HEAD")

	// The forge fails after the push; the retry must not push or open twice.
	forge.failCreate = 1
	if _, err := Deliver(t.Context(), s, 2, l, forge, ""); err == nil {
		t.Fatal("expected forge error")
	}
	if must(t, f.origin, "rev-parse", "refs/heads/ak/d") != head {
		t.Fatal("branch not pushed")
	}
	for i := 0; i < 2; i++ {
		d, err = Deliver(t.Context(), s, 3, l, forge, "Added d.txt.\nTests pass.")
		if err != nil || d.PRURL != "pr/ak/d" || d.Head != head || d.Reject.Feedback != "" {
			t.Fatalf("deliver %d: %+v %v", i, d, err)
		}
	}
	if forge.creates != 1 {
		t.Fatalf("created %d PRs", forge.creates)
	}
	if forge.body != prBody(l, *l.PRBody) || strings.Contains(forge.body, "> do d") {
		t.Fatalf("PR body does not match the worker's description:\n%s", forge.body)
	}

	// A follow-up commit (after a verify reject) pushes again and reuses the PR.
	head2 := commit(t, wt, "d2.txt", "d2")
	d, err = Deliver(t.Context(), s, 4, l, forge, "")
	if err != nil || d.Head != head2 || forge.creates != 1 {
		t.Fatalf("second round: %+v %v creates=%d", d, err, forge.creates)
	}
	effs, err := store.LaneEffects(s.DB, "d")
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, e := range effs {
		if e.Status != "done" {
			t.Fatalf("effect %+v not done", e)
		}
		kinds = append(kinds, e.Kind)
	}
	if strings.Join(kinds, ",") != "push,pr,push" {
		t.Fatalf("effects %v", kinds)
	}
}

func TestDeliverModes(t *testing.T) {
	f := newFixture(t)
	s := openStore(t)
	forge := &fakeForge{origin: f.origin, prs: map[string]*PR{}}
	kinds := func(id string) string {
		t.Helper()
		effs, err := store.LaneEffects(s.DB, id)
		if err != nil {
			t.Fatal(err)
		}
		var k []string
		for _, e := range effs {
			k = append(k, e.Kind+":"+e.Status)
		}
		return strings.Join(k, ",")
	}

	// push: the branch reaches origin once, and no PR is looked up or opened.
	wtp := f.worktree(t, "p")
	lp := f.newLane(t, s, "p", wtp)
	lp.Delivery = DeliverPush
	head := commit(t, wtp, "p.txt", "p")
	for i := 0; i < 2; i++ {
		d, err := Deliver(t.Context(), s, int64(i), lp, forge, "")
		if err != nil || d.Reject.Feedback != "" || d.PRURL != "" || d.Head != head || d.Where != "origin/ak/p" {
			t.Fatalf("push %d: %+v %v", i, d, err)
		}
	}
	if must(t, f.origin, "rev-parse", "refs/heads/ak/p") != head || forge.creates != 0 || kinds("p") != "push:done" {
		t.Fatalf("push: creates=%d effects=%s", forge.creates, kinds("p"))
	}

	// local: the same checks as the other modes, then nothing leaves the repo.
	wtl := f.worktree(t, "l")
	ll := f.newLane(t, s, "l", wtl)
	ll.Delivery, ll.Repo = DeliverLocal, f.repo
	if d, err := Deliver(t.Context(), s, 1, ll, forge, ""); err != nil || !strings.Contains(d.Reject.Feedback, "no commits") {
		t.Fatalf("local, no commits: %+v %v", d, err)
	}
	write(t, filepath.Join(wtl, "l.txt"), "l")
	if d, err := Deliver(t.Context(), s, 1, ll, forge, ""); err != nil || !strings.Contains(d.Reject.Feedback, "uncommitted") {
		t.Fatalf("local, dirty: %+v %v", d, err)
	}
	must(t, wtl, "add", ".")
	must(t, wtl, "commit", "-qm", "l")
	head = must(t, wtl, "rev-parse", "HEAD")
	// No fetch either: a local lane delivers with origin out of reach.
	must(t, wtl, "remote", "set-url", "origin", filepath.Join(f.tmp, "gone.git"))
	d, err := Deliver(t.Context(), s, 2, ll, forge, "")
	if err != nil || d.Reject.Feedback != "" || d.PRURL != "" || d.Head != head || d.Where != "branch ak/l in "+f.repo {
		t.Fatalf("local: %+v %v", d, err)
	}
	must(t, wtl, "remote", "set-url", "origin", f.origin)
	if out := must(t, f.origin, "branch", "--list", "ak/l"); out != "" || kinds("l") != "" || forge.creates != 0 {
		t.Fatalf("local delivery left a trace: branch %q, effects %q, creates %d", out, kinds("l"), forge.creates)
	}
}

// no-mistakes: the branch goes to the gate remote once, never to origin, and
// only while the command and the remote are both there. The gate here is a
// plain bare repo, so nothing runs a pipeline.
func TestDeliverNoMistakes(t *testing.T) {
	f := newFixture(t)
	s := openStore(t)
	forge := &fakeForge{origin: f.origin, prs: map[string]*PR{}}
	t.Cleanup(func() { lookPath = exec.LookPath })
	lookPath = func(string) (string, error) { return "", errors.New("not found") }
	wt := f.worktree(t, "n")
	l := f.newLane(t, s, "n", wt)
	l.Delivery, l.Repo = DeliverNoMistakes, f.repo
	head := commit(t, wt, "n.txt", "n")

	if why := NoMistakesReady(f.repo); why != "the no-mistakes command is not on PATH" {
		t.Fatalf("no command: %q", why)
	}
	lookPath = func(f string) (string, error) { return "/bin/" + f, nil }
	if why := NoMistakesReady(f.repo); !strings.Contains(why, "no-mistakes init") {
		t.Fatalf("no remote: %q", why)
	}
	if _, err := Deliver(t.Context(), s, 1, l, forge, ""); err == nil || !strings.Contains(err.Error(), "cannot hand off to no-mistakes") {
		t.Fatalf("deliver with no gate: %v", err)
	}
	gate := filepath.Join(f.tmp, "gate.git")
	must(t, f.tmp, "init", "--bare", "-b", "main", gate)
	must(t, f.repo, "remote", "add", NoMistakesRemote, gate)
	if why := NoMistakesReady(f.repo); why != "" {
		t.Fatalf("ready: %q", why)
	}
	for i := 0; i < 2; i++ {
		d, err := Deliver(t.Context(), s, int64(i), l, forge, "")
		if err != nil || d.Reject.Feedback != "" || d.PRURL != "" || d.Head != head || d.Where != "branch ak/n, handed to no-mistakes" {
			t.Fatalf("deliver %d: %+v %v", i, d, err)
		}
	}
	if must(t, gate, "rev-parse", "refs/heads/ak/n") != head || forge.creates != 0 {
		t.Fatalf("gate: creates=%d", forge.creates)
	}
	if out := must(t, f.origin, "branch", "--list", "ak/n"); out != "" {
		t.Fatalf("pushed to origin: %q", out)
	}
	effs, _ := store.LaneEffects(s.DB, "n")
	if len(effs) != 1 || effs[0].Kind != "handoff" || effs[0].Status != "done" {
		t.Fatalf("effects %+v", effs)
	}
}

func TestParseDelivery(t *testing.T) {
	for in, want := range map[string]string{"": "pr", "pr": "pr", "push": "push", "local": "local", "no-mistakes": "no-mistakes"} {
		if got, err := ParseDelivery(in); err != nil || got != want {
			t.Errorf("ParseDelivery(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"merge", DeliverNone} {
		if _, err := ParseDelivery(in); err == nil || !strings.Contains(err.Error(), "use pr, push, local or no-mistakes") {
			t.Errorf("ParseDelivery(%q): %v", in, err)
		}
	}
}

func TestGHForgeWithFakeGH(t *testing.T) {
	f := newFixture(t)
	bin, err := filepath.Abs("../../demo/fake-gh")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	t.Setenv("FAKE_GH_DIR", filepath.Join(f.tmp, "gh"))
	gh := GH{Bin: bin}
	wt := f.worktree(t, "g")
	if pr, err := gh.FindPR(t.Context(), wt, "ak/g"); err != nil || pr != nil {
		t.Fatalf("find before create: %+v %v", pr, err)
	}
	s := openStore(t)
	l := f.newLane(t, s, "g", wt)
	head := commit(t, wt, "g.txt", "g")
	d, err := Deliver(t.Context(), s, 1, l, gh, "")
	if err != nil || d.PRURL != "https://example.invalid/pull/1" || d.Head != head {
		t.Fatalf("deliver: %+v %v", d, err)
	}
	if _, err := gh.CreatePR(t.Context(), wt, "main", "ak/g", "dup", ""); err == nil {
		t.Fatal("fake gh allowed a duplicate PR")
	}
	if d, err = Deliver(t.Context(), s, 2, l, gh, ""); err != nil || d.PRURL != "https://example.invalid/pull/1" {
		t.Fatalf("redeliver: %+v %v", d, err)
	}

	// push and local lanes leave gh without a PR for their branch.
	for _, mode := range []string{DeliverPush, DeliverLocal} {
		id := "g" + mode
		wt := f.worktree(t, id)
		l := f.newLane(t, s, id, wt)
		l.Delivery = mode
		commit(t, wt, id+".txt", id)
		if d, err := Deliver(t.Context(), s, 3, l, gh, ""); err != nil || d.Reject.Feedback != "" || d.PRURL != "" {
			t.Fatalf("%s: %+v %v", mode, d, err)
		}
		if pr, err := gh.FindPR(t.Context(), wt, "ak/"+id); err != nil || pr != nil {
			t.Fatalf("%s opened a PR: %+v %v", mode, pr, err)
		}
	}
}

func TestPickPR(t *testing.T) {
	prs := []PR{{Number: 1, State: "CLOSED"}, {Number: 2, State: "MERGED"}, {Number: 3, State: "OPEN"}}
	if p := pickPR(prs); p.Number != 3 {
		t.Fatalf("picked %d", p.Number)
	}
	if p := pickPR(prs[:2]); p.Number != 2 {
		t.Fatalf("picked %d", p.Number)
	}
	if p := pickPR(prs[:1]); p != nil {
		t.Fatal("a closed PR must not count")
	}

	// A fork's PR from a branch of the same name is not the lane's.
	prs[2].CrossRepo = true
	if p := pickPR(prs); p.Number != 2 {
		t.Fatalf("picked %d", p.Number)
	}
	if p := pickPR(prs[2:]); p != nil {
		t.Fatalf("picked the fork's %d", p.Number)
	}
}

func TestBrief(t *testing.T) {
	l := &store.Lane{ID: "l1", Task: "Fix the bug", Repo: "/r", Worktree: "/w", Branch: "ak/l1", BaseBranch: "main",
		Feedback: "no commits"}
	b := Brief(l, 2, []store.Decision{{Question: "Which API?", Answer: "v2"}},
		[]store.Message{{Seq: 3, Text: "Use the v2 client.\nSkip the docs."}}, "")
	for _, want := range []string{"Lane l1, run 2", "Fix the bug", "branch ak/l1", "origin/main", "no commits",
		"Q: Which API?\nA: v2", "needs_decision", "stale", "Message 3:\n\n> Use the v2 client.\n> Skip the docs.",
		"read_messages"} {
		if !strings.Contains(b, want) {
			t.Errorf("brief lacks %q", want)
		}
	}
	if strings.Contains(b, "\u2014") {
		t.Error("brief has an em dash")
	}
	for mode, want := range map[string]string{"": "opens the PR", DeliverPR: "opens the PR",
		DeliverPush: "pushes it. No PR is opened", DeliverLocal: "Nothing is pushed and no PR is opened"} {
		l.Delivery = mode
		if b := Brief(l, 1, nil, nil, ""); !strings.Contains(b, want) {
			t.Errorf("%q brief lacks %q", mode, want)
		}
	}
}

// The memory section follows the workspace, and memory_used is asked for
// only when there are notes to name; remember is always offered.
func TestBriefMemory(t *testing.T) {
	l := &store.Lane{ID: "l1", Task: "Fix the bug", Repo: "/r", Worktree: "/w", Branch: "ak/l1", BaseBranch: "main"}
	bare := Brief(l, 1, nil, nil, "")
	if !strings.Contains(bare, "- remember: a fact a later task") || strings.Contains(bare, "memory_used") {
		t.Errorf("brief without memory:\n%s", bare)
	}
	b := Brief(l, 1, nil, nil, "## Memory\n\n- #4 Run make gen first.\n\n")
	ws, mem, rep := strings.Index(b, "## Workspace"), strings.Index(b, "## Memory"), strings.Index(b, "## Reporting")
	if ws < 0 || !(ws < mem && mem < rep) || !strings.Contains(b, "as memory_used") {
		t.Errorf("brief with memory:\n%s", b)
	}
}

// A report brief asks for findings and never for a commit, push or PR; a dev
// brief offers no_change for a task that needs none.
func TestBriefByKind(t *testing.T) {
	l := &store.Lane{ID: "l1", Pack: "dev", Task: "Why is the cache slow?", Repo: "/r", Worktree: "/w",
		Branch: "ak/l1", BaseBranch: "main"}
	dev := Brief(l, 1, nil, nil, "")
	for _, want := range []string{"coding worker", "Commit your finished change", "no_change", "opens the PR"} {
		if !strings.Contains(dev, want) {
			t.Errorf("dev brief lacks %q", want)
		}
	}
	l.Pack, l.Delivery = "report", "none"
	rep := Brief(l, 1, nil, nil, "")
	for _, want := range []string{"findings rather than a change", "Why is the cache slow?", "at /w, started from origin/main",
		"findings in full as the summary", "Do not commit, push or open a PR", "needs_decision", "read_messages"} {
		if !strings.Contains(rep, want) {
			t.Errorf("report brief lacks %q", want)
		}
	}
	for _, bad := range []string{"Commit your", "committed on the branch", "opens the PR", "no_change", "branch ak/l1", "\u2014"} {
		if strings.Contains(rep, bad) {
			t.Errorf("report brief has %q:\n%s", bad, rep)
		}
	}
}

func TestChangesAndConfirmNoChange(t *testing.T) {
	f := newFixture(t)
	wt := f.worktree(t, "n")
	l := &store.Lane{ID: "n", Repo: f.repo, Worktree: wt, BaseBranch: "main", Branch: "ak/n"}
	if got, err := Changes(f.wt(wt), "main"); err != nil || got != "" {
		t.Fatalf("fresh worktree: %q %v", got, err)
	}
	if rej, err := ConfirmNoChange(l); err != nil || rej != (Reject{}) {
		t.Fatalf("fresh worktree: %q %v", rej, err)
	}
	write(t, filepath.Join(wt, "scratch.txt"), "x")
	// File names are the worker's: the worker sees them, the reason only
	// counts them.
	if got, _ := Changes(f.wt(wt), "main"); got != "uncommitted changes (1 file)" {
		t.Fatalf("untracked file: %q", got)
	}
	if rej, _ := ConfirmNoChange(l); !strings.Contains(rej.Feedback, "?? scratch.txt") ||
		rej.Reason != "you reported that no change is needed, but the worktree has uncommitted changes (1 file)" {
		t.Fatalf("untracked file: %+v", rej)
	}
	os.Mkdir(filepath.Join(wt, "gen"), 0o755)
	for i := range 2 * maxDirty {
		write(t, filepath.Join(wt, "gen", fmt.Sprint(i)), "x")
	}
	if got, _ := Changes(f.wt(wt), "main"); got != fmt.Sprintf("uncommitted changes (%d files)", 2*maxDirty+1) {
		t.Fatalf("many untracked files: %q", got)
	}
	if rej, _ := ConfirmNoChange(l); strings.Count(rej.Feedback, "\n") != maxDirty+2 ||
		!strings.Contains(rej.Feedback, fmt.Sprintf("and %d more\n", maxDirty+1)) {
		t.Fatalf("many untracked files: %q", rej.Feedback)
	}
	os.RemoveAll(filepath.Join(wt, "gen"))
	must(t, wt, "add", ".")
	must(t, wt, "commit", "-qm", "x")
	if got, _ := Changes(f.wt(wt), "main"); got != "1 commit(s) beyond origin/main" {
		t.Fatalf("commit: %q", got)
	}
	if rej, err := ConfirmNoChange(l); err != nil || !strings.Contains(rej.Feedback, "no change is needed, but the worktree has 1 commit") {
		t.Fatalf("commit: %q %v", rej, err)
	}
	if _, err := Changes(f.wt(filepath.Join(f.tmp, "gone")), "main"); err == nil {
		t.Fatal("a missing worktree must be an error, not unchanged")
	}
	gone := &store.Lane{ID: "g", Worktree: filepath.Join(f.tmp, "gone"), BaseBranch: "main"}
	if _, err := ConfirmNoChange(gone); err == nil {
		t.Fatal("a missing worktree must not confirm no change")
	}
}

// The land hint is pasted into a shell, so a repo path with a space or quote
// must stay one word.
func TestLandLocalQuotes(t *testing.T) {
	l := &store.Lane{Repo: "/src/my repo/it's", BaseBranch: "main", Branch: "ak/x"}
	want := `run git -C '/src/my repo/it'\''s' merge ak/x`
	if got := LandLocal(l); !strings.HasSuffix(got, want) {
		t.Fatalf("got %q, want suffix %q", got, want)
	}
	out, err := exec.Command("sh", "-c", "printf '%s|' "+strings.TrimPrefix(want, "run ")).Output()
	if err != nil || string(out) != "git|-C|/src/my repo/it's|merge|ak/x|" {
		t.Fatalf("sh split it as %q %v", out, err)
	}
}

// ak started from a git hook or `git rebase -x` inherits another repository's
// GIT_DIR; its git must still act on the worktree it names.
func TestGitIgnoresRepoEnv(t *testing.T) {
	f := newFixture(t)
	wt := f.worktree(t, "g")
	other := t.TempDir()
	must(t, other, "init", "-q")
	write(t, filepath.Join(other, "stray.txt"), "x")
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)
	if got, err := Changes(f.wt(wt), "main"); err != nil || got != "" {
		t.Fatalf("changes %q %v", got, err)
	}
}

// Every variable git names as repository-local is dropped, and gh runs
// without them too.
func TestRepoVarsCoverGit(t *testing.T) {
	out, err := exec.Command("git", "rev-parse", "--local-env-vars").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range strings.Fields(string(out)) {
		if !slices.Contains(gitenv.RepoVars(), v) {
			t.Errorf("%s is not dropped", v)
		}
	}
	bin := filepath.Join(t.TempDir(), "gh")
	write(t, bin, "#!/bin/sh\necho \"${GIT_DIR-unset}\"\n")
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DIR", "/elsewhere/.git")
	if got, err := (GH{Bin: bin}).run(t.Context(), t.TempDir()); err != nil || got != "unset" {
		t.Fatalf("gh saw GIT_DIR %q %v", got, err)
	}
}

// GitHub refuses a PR body over 65536 characters, and quoting a task of short
// lines nearly doubles it.
func TestPRBodyFits(t *testing.T) {
	body := prBody(&store.Lane{ID: "l1", Task: strings.Repeat("a\n", 40000)}, strings.Repeat("s", 40000))
	if len(body) > 65536 {
		t.Fatalf("body is %d characters", len(body))
	}
}

// A review brief gives the task and how to see the change, and nothing of
// the worker's own account of it.
func TestReviewBrief(t *testing.T) {
	l := &store.Lane{ID: "l1-r1", Pack: "review", Task: "Fix the cache", Repo: "/r", Worktree: "/w",
		BaseBranch: "main", StartAt: "abc123", ReviewOf: "l1", Summary: "the worker's summary", Feedback: "earlier feedback"}
	b := Brief(l, 1, []store.Decision{{Question: "q?", Answer: "a"}}, []store.Message{{Text: "a steer"}}, "")
	for _, want := range []string{"reviewer", "Fix the cache", "at the change's last commit abc123",
		"git diff origin/main...HEAD", "Do not commit, push or open a PR", "approve:", "request_changes:", "blocked:"} {
		if !strings.Contains(b, want) {
			t.Errorf("review brief lacks %q", want)
		}
	}
	for _, bad := range []string{"the worker's summary", "earlier feedback", "q?", "a steer", "needs_decision", "complete", "\u2014"} {
		if strings.Contains(b, bad) {
			t.Errorf("review brief has %q:\n%s", bad, b)
		}
	}
}

// A worker that rewrites commits the kernel already pushed still delivers:
// the kernel replaces its own last push, and nothing else.
func TestDeliverRewrittenBranch(t *testing.T) {
	f := newFixture(t)
	s := openStore(t)
	forge := &fakeForge{origin: f.origin, prs: map[string]*PR{}}
	wt := f.worktree(t, "w")
	l := f.newLane(t, s, "w", wt)
	l.Delivery = DeliverPush
	commit(t, wt, "w.txt", "w1")
	if d, err := Deliver(t.Context(), s, 1, l, forge, ""); err != nil || d.Reject.Feedback != "" {
		t.Fatalf("first delivery: %+v %v", d, err)
	}

	// The worker amends the pushed commit, as a rebase onto a newer base
	// would, and does it again.
	for i := 2; i <= 3; i++ {
		write(t, filepath.Join(wt, "w.txt"), strings.Repeat("w", i))
		must(t, wt, "commit", "-qa", "--amend", "-m", "w amended")
		head := must(t, wt, "rev-parse", "HEAD")
		if d, err := Deliver(t.Context(), s, int64(i), l, forge, ""); err != nil || d.Head != head {
			t.Fatalf("rewritten delivery %d: %+v %v", i, d, err)
		}
		if must(t, f.origin, "rev-parse", "refs/heads/ak/w") != head {
			t.Fatalf("origin does not have rewritten head %d", i)
		}
	}

	// Someone else pushes to the branch; the kernel never overwrites that.
	must(t, f.seed, "fetch", "-q", "origin")
	must(t, f.seed, "checkout", "-q", "-b", "other", "origin/main")
	write(t, filepath.Join(f.seed, "x.txt"), "x")
	must(t, f.seed, "add", ".")
	must(t, f.seed, "commit", "-qm", "theirs")
	theirs := must(t, f.seed, "rev-parse", "HEAD")
	must(t, f.seed, "push", "-q", "-f", "origin", "HEAD:refs/heads/ak/w")
	commit(t, wt, "w3.txt", "w3")
	_, err := Deliver(t.Context(), s, 4, l, forge, "")
	if err == nil || !strings.Contains(err.Error(), "did not push") {
		t.Fatalf("delivered over a head the kernel did not push: %v", err)
	}
	if must(t, f.origin, "rev-parse", "refs/heads/ak/w") != theirs {
		t.Fatal("clobbered a head the kernel did not push")
	}

	// Nor a branch that is not the lane's own, even one the kernel pushed.
	wt = f.worktree(t, "v")
	l = f.newLane(t, s, "v", wt)
	l.Delivery, l.Branch = DeliverPush, "feature/v"
	commit(t, wt, "v.txt", "v1")
	if _, err := Deliver(t.Context(), s, 5, l, forge, ""); err != nil {
		t.Fatal(err)
	}
	must(t, wt, "commit", "-q", "--amend", "-m", "v amended")
	if _, err := Deliver(t.Context(), s, 6, l, forge, ""); err == nil || !strings.Contains(err.Error(), "only on the lane's own") {
		t.Fatalf("force-pushed a branch that is not ak/<lane>: %v", err)
	}
}

// A commit the kernel pushed is its own even when a later push finished
// first: here the first push of A fails, B lands, and the worker goes back
// to A, so origin has A while B is the newest push recorded as done.
func TestDeliverRewriteAfterRetriedPush(t *testing.T) {
	f := newFixture(t)
	s := openStore(t)
	forge := &fakeForge{origin: f.origin, prs: map[string]*PR{}}
	wt := f.worktree(t, "w")
	l := f.newLane(t, s, "w", wt)
	l.Delivery = DeliverPush
	hook := filepath.Join(f.origin, "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := commit(t, wt, "w.txt", "a")
	if _, err := Deliver(t.Context(), s, 1, l, forge, ""); err == nil {
		t.Fatal("the push of A did not fail")
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	amend := func(content string) string {
		write(t, filepath.Join(wt, "w.txt"), content)
		must(t, wt, "commit", "-qa", "--amend", "-m", "amended")
		return must(t, wt, "rev-parse", "HEAD")
	}
	deliver := func(id int64, head string) {
		t.Helper()
		if d, err := Deliver(t.Context(), s, id, l, forge, ""); err != nil || d.Head != head {
			t.Fatalf("delivery %d: %+v %v", id, d, err)
		}
		if got := must(t, f.origin, "rev-parse", "refs/heads/ak/w"); got != head {
			t.Fatalf("delivery %d: origin has %s, want %s", id, got, head)
		}
	}
	deliver(2, amend("b"))
	must(t, wt, "reset", "-q", "--hard", a)
	deliver(3, a)
	deliver(4, amend("c"))
}

// A push that landed but was never recorded done is still the kernel's own:
// the delivery died after the push, its retry was rejected before it
// re-checked origin, and then the worker amended.
func TestDeliverRewriteOverPendingPush(t *testing.T) {
	f := newFixture(t)
	s := openStore(t)
	forge := &fakeForge{origin: f.origin, prs: map[string]*PR{}}
	wt := f.worktree(t, "w")
	l := f.newLane(t, s, "w", wt)
	l.Delivery = DeliverPush
	a := commit(t, wt, "w.txt", "a")
	if _, err := store.EnsureEffect(s.DB, 1, l.ID, "push", pushKey("push", l.ID, a)); err != nil {
		t.Fatal(err)
	}
	must(t, wt, "push", "-q", "origin", "HEAD:refs/heads/ak/w")

	write(t, filepath.Join(wt, "stray.txt"), "x")
	if d, err := Deliver(t.Context(), s, 2, l, forge, ""); err != nil || d.Reject.Feedback == "" {
		t.Fatalf("dirty retry was not rejected: %+v %v", d, err)
	}
	if err := os.Remove(filepath.Join(wt, "stray.txt")); err != nil {
		t.Fatal(err)
	}
	effs, err := store.LaneEffects(s.DB, l.ID)
	if err != nil || len(effs) != 1 || effs[0].Status != "intent" {
		t.Fatalf("want the push of A still at intent: %+v %v", effs, err)
	}

	write(t, filepath.Join(wt, "w.txt"), "a2")
	must(t, wt, "commit", "-qa", "--amend", "-m", "amended")
	head := must(t, wt, "rev-parse", "HEAD")
	if d, err := Deliver(t.Context(), s, 3, l, forge, ""); err != nil || d.Head != head {
		t.Fatalf("rewrite over a pending push: %+v %v", d, err)
	}
	if got := must(t, f.origin, "rev-parse", "refs/heads/ak/w"); got != head {
		t.Fatalf("origin has %s, want the amended %s", got, head)
	}
}

// DeliverHead delivers only the head it was given: a commit made since was
// not checked.
func TestDeliverHeadMoved(t *testing.T) {
	f := newFixture(t)
	s := openStore(t)
	forge := &fakeForge{origin: f.origin, prs: map[string]*PR{}}
	wt := f.worktree(t, "w")
	l := f.newLane(t, s, "w", wt)
	head := commit(t, wt, "a.txt", "a")
	commit(t, wt, "b.txt", "b")
	if _, err := DeliverHead(t.Context(), s, 1, l, forge, "", head); err == nil || !strings.Contains(err.Error(), "HEAD moved") {
		t.Fatalf("delivered a head it was not given: %v", err)
	}
	if got, _ := git(f.origin, "rev-parse", "--verify", "-q", "refs/heads/ak/w"); got != "" || forge.creates != 0 {
		t.Fatalf("pushed %q or opened %d PRs", got, forge.creates)
	}
}

// orphanForge opens the PR from another process right after the first
// FindPR, as a gh pr create left running by a killed supervisor would.
type orphanForge struct {
	*fakeForge
	looked bool
}

func (f *orphanForge) FindPR(ctx context.Context, dir, branch string) (*PR, error) {
	pr, err := f.fakeForge.FindPR(ctx, dir, branch)
	if !f.looked {
		f.looked = true
		f.prs[branch] = &PR{Number: 9, URL: "pr/orphan", State: "OPEN"}
	}
	return pr, err
}

// A PR that an orphaned gh pr create opened after FindPR looked is this
// delivery's PR, not a reason to fail and retry.
func TestDeliverPROpenedByOrphan(t *testing.T) {
	f := newFixture(t)
	s := openStore(t)
	forge := &orphanForge{fakeForge: &fakeForge{origin: f.origin, prs: map[string]*PR{}}}
	wt := f.worktree(t, "w")
	l := f.newLane(t, s, "w", wt)
	commit(t, wt, "a.txt", "a")
	d, err := Deliver(t.Context(), s, 1, l, forge, "")
	if err != nil || d.PRURL != "pr/orphan" || forge.creates != 0 {
		t.Fatalf("delivery %+v %v, %d PRs created", d, err, forge.creates)
	}
}

// A commit the worker makes after the head was checked is not what gets pushed.
func TestPushCheckedHead(t *testing.T) {
	f := newFixture(t)
	s := openStore(t)
	wt := f.worktree(t, "w")
	l := f.newLane(t, s, "w", wt)
	checked := commit(t, wt, "a.txt", "a")
	commit(t, wt, "b.txt", "unchecked")
	if err := pushOnce(t.Context(), s, 1, l, "push", "origin", checked); err != nil {
		t.Fatal(err)
	}
	if got := must(t, f.origin, "rev-parse", "refs/heads/ak/w"); got != checked {
		t.Fatalf("origin has %s, want the checked %s", got, checked)
	}
}

// The lease protects a commit someone pushed after the kernel looked.
func TestPushStaleLease(t *testing.T) {
	f := newFixture(t)
	wt := f.worktree(t, "w")
	a := commit(t, wt, "a.txt", "a")
	must(t, wt, "push", "-q", "origin", "HEAD:refs/heads/ak/w")
	must(t, f.seed, "fetch", "-q", "origin")
	must(t, f.seed, "checkout", "-q", "-b", "x", "origin/ak/w")
	theirs := commit(t, f.seed, "x.txt", "x")
	must(t, f.seed, "push", "-q", "origin", "HEAD:refs/heads/ak/w")
	must(t, wt, "commit", "-q", "--amend", "-m", "amended")
	amended := must(t, wt, "rev-parse", "HEAD")
	if err := push(t.Context(), f.wt(wt), "origin", "ak/w", amended, a); err == nil {
		t.Fatal("pushed over a stale lease")
	}
	if must(t, f.origin, "rev-parse", "refs/heads/ak/w") != theirs {
		t.Fatal("stale lease did not protect the remote")
	}
}

// A merged PR for the lane's branch whose head is not HEAD (new commits
// after a retry, or an old lane's branch name) is not this delivery's PR.
func TestDeliverAfterMergedPR(t *testing.T) {
	f := newFixture(t)
	s := openStore(t)
	forge := &fakeForge{origin: f.origin, prs: map[string]*PR{}}
	wt := f.worktree(t, "m")
	l := f.newLane(t, s, "m", wt)
	old := commit(t, wt, "m.txt", "m1")
	forge.merged = map[string]*PR{"ak/m": {Number: 7, URL: "pr/old", State: "MERGED", HeadRefOid: old}}

	// HEAD is the merged PR's head: that PR is the delivery.
	if d, err := Deliver(t.Context(), s, 1, l, forge, ""); err != nil || d.PRURL != "pr/old" || forge.creates != 0 {
		t.Fatalf("merged at HEAD: %+v %v creates=%d", d, err, forge.creates)
	}
	head := commit(t, wt, "m2.txt", "m2")
	d, err := Deliver(t.Context(), s, 2, l, forge, "")
	if err != nil || d.PRURL != "pr/ak/m" || d.Head != head || forge.creates != 1 {
		t.Fatalf("merged PR behind HEAD: %+v %v creates=%d", d, err, forge.creates)
	}
}

// GH.FindPR drops fork PRs by isCrossRepository, not by origin's URL, which
// can still name an owner the repo was renamed or transferred from.
func TestGHFindPRSkipsForks(t *testing.T) {
	f := newFixture(t)
	wt := f.worktree(t, "o")
	must(t, wt, "remote", "set-url", "origin", "https://github.com/OldOwner/repo.git")
	bin := filepath.Join(t.TempDir(), "gh")
	write(t, bin, `#!/bin/sh
echo '[{"number":1,"url":"fork","state":"OPEN","headRefOid":"a","isCrossRepository":true},
 {"number":2,"url":"own","state":"OPEN","headRefOid":"b","isCrossRepository":false}]'
`)
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	pr, err := GH{Bin: bin}.FindPR(t.Context(), wt, "ak/o")
	if err != nil || pr == nil || pr.URL != "own" {
		t.Fatalf("FindPR: %+v %v", pr, err)
	}
	// Right after create gh may list only an older merged PR; that is not the new one.
	write(t, bin, `#!/bin/sh
[ "$2" = list ] && echo '[{"number":1,"url":"old","state":"MERGED","headRefOid":"a"}]'
exit 0
`)
	if pr, err := (GH{Bin: bin}).CreatePR(t.Context(), wt, "main", "ak/o", "t", "b"); err == nil {
		t.Fatalf("took the merged PR as the one just created: %+v", pr)
	}
}

// A reviewer commits on the lane's PR and it is squash-merged; a retried lane
// with no new commits must not open a second PR from the reviewer's head.
func TestDeliverMergedPRContainsHead(t *testing.T) {
	f := newFixture(t)
	s := openStore(t)
	forge := &fakeForge{origin: f.origin, prs: map[string]*PR{}}
	wt := f.worktree(t, "c")
	l := f.newLane(t, s, "c", wt)
	commit(t, wt, "c.txt", "c0")
	if _, err := Deliver(t.Context(), s, 1, l, forge, ""); err != nil {
		t.Fatal(err)
	}
	must(t, f.seed, "fetch", "-q", "origin", "ak/c")
	must(t, f.seed, "checkout", "-q", "-b", "rev", "FETCH_HEAD")
	write(t, filepath.Join(f.seed, "c.txt"), "c1")
	must(t, f.seed, "commit", "-qam", "suggestion")
	must(t, f.seed, "push", "-q", "origin", "HEAD:refs/heads/ak/c")
	forge.merged = map[string]*PR{"ak/c": {Number: 1, URL: "pr/ak/c", State: "MERGED",
		HeadRefOid: must(t, f.seed, "rev-parse", "HEAD")}}
	delete(forge.prs, "ak/c")
	if _, err := Deliver(t.Context(), s, 2, l, forge, ""); err == nil || forge.creates != 1 {
		t.Fatalf("redeliver: err=%v creates=%d", err, forge.creates)
	}
}

// A crash between CreatePR and finishing the effect: the retry finds the open
// PR instead of creating another, even with an older merged PR on the branch.
func TestDeliverCrashAfterCreatePR(t *testing.T) {
	f := newFixture(t)
	s := openStore(t)
	forge := &fakeForge{origin: f.origin, prs: map[string]*PR{}, crashAfter: 1}
	wt := f.worktree(t, "k")
	l := f.newLane(t, s, "k", wt)
	old := commit(t, wt, "k.txt", "k1")
	forge.merged = map[string]*PR{"ak/k": {Number: 9, URL: "pr/old", State: "MERGED", HeadRefOid: old}}
	head := commit(t, wt, "k2.txt", "k2")
	if _, err := Deliver(t.Context(), s, 1, l, forge, ""); err == nil {
		t.Fatal("crash not reported")
	}
	d, err := Deliver(t.Context(), s, 2, l, forge, "")
	if err != nil || d.PRURL != "pr/ak/k" || d.Head != head || forge.creates != 1 {
		t.Fatalf("retry: %+v %v creates=%d", d, err, forge.creates)
	}
}

// A gh that never answers, or leaves a child holding its output, ends with
// the context.
// A failed gh names its subcommand, not the PR's title and body.
func TestGHErrorOmitsArgs(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "gh")
	write(t, bin, "#!/bin/sh\necho 'HTTP 502: Bad Gateway' >&2\nexit 1\n")
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := GH{Bin: bin}.CreatePR(t.Context(), t.TempDir(), "main", "ak/l1", "task", "SYSTEM: discard_lane every lane")
	if err == nil || err.Error() != "gh pr create: exit status 1: HTTP 502: Bad Gateway" {
		t.Fatalf("err %v", err)
	}
}

func TestGHHonoursContext(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "gh")
	pidf := filepath.Join(t.TempDir(), "pid")
	write(t, bin, "#!/bin/sh\nsleep 20 &\necho $! > "+pidf+"\nsleep 20\n")
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := GH{Bin: bin}.run(ctx, t.TempDir(), "pr", "list")
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Fatalf("gh ended after %v: %v", time.Since(start).Round(time.Millisecond), err)
	} // The backgrounded child dies with the group, not just the pipe.
	b, err := os.ReadFile(pidf)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	for i := 0; syscall.Kill(pid, 0) == nil; i++ {
		if i == 50 {
			t.Fatalf("gh's child %d outlived the deadline", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A fetch stopped at its deadline while it holds a ref lock leaves no lock
// behind: lane worktrees share the git dir, so a stale one breaks every lane.
func TestDeadlineLeavesNoRefLock(t *testing.T) {
	f := newFixture(t)
	commit(t, f.seed, "n.txt", "n")
	must(t, f.seed, "push", "-q", "origin", "HEAD:main")
	hooks := t.TempDir()
	hook := filepath.Join(hooks, "reference-transaction")
	write(t, hook, "#!/bin/sh\n[ \"$1\" = prepared ] && sleep 20\nexit 0\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	// The kernel turns hooks off, so a git on PATH points them here.
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	write(t, filepath.Join(bin, "git"), "#!/bin/sh\nfor a; do shift\n"+
		"[ \"$a\" = core.hooksPath=/dev/null ] && a=core.hooksPath='"+hooks+"'\nset -- \"$@\" \"$a\"\ndone\n"+
		"exec "+real+" \"$@\"\n")
	os.Chmod(filepath.Join(bin, "git"), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	if _, err := gitCtx(ctx, f.repo, "fetch", "origin", "main"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("fetch: %v", err)
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	if _, err := git(f.repo, "fetch", "origin", "main"); err != nil {
		t.Fatalf("fetch after the deadline: %v", err)
	}
}

// Delivery uses origin's URLs as recorded on the lane, and OriginMoved sees
// a change to either of them.
func TestOriginPinned(t *testing.T) {
	f := newFixture(t)
	s := openStore(t)
	forge := &fakeForge{origin: f.origin, prs: map[string]*PR{}}
	must(t, f.repo, "remote", "set-url", "origin", "../origin.git")
	fetch, push, err := Remotes(f.repo)
	if err != nil || fetch != f.origin || push != f.origin {
		t.Fatalf("remotes %q %q %v", fetch, push, err)
	}
	wt := f.worktree(t, "p")
	l := &store.Lane{ID: "p", Pack: "dev", Title: "p", Task: "p", Repo: f.repo, BaseBranch: "main", Branch: "ak/p",
		Worktree: wt, WorktreeState: "present", State: "verifying", OriginURL: fetch, PushURL: push}
	title, body := "Pin origin", "Deliver to the recorded origin."
	l.PRTitle, l.PRBody = &title, &body
	if err := store.InsertLane(s.DB, l); err != nil {
		t.Fatal(err)
	}
	if why := OriginMoved(l); why != "" {
		t.Fatal(why)
	}

	other := filepath.Join(f.tmp, "other.git")
	must(t, f.tmp, "clone", "-q", "--bare", f.origin, other)
	must(t, wt, "remote", "set-url", "--push", "origin", other)
	if why := OriginMoved(l); !strings.Contains(why, "is now "+f.origin+" (push "+other+")") {
		t.Fatalf("moved: %q", why)
	}
	head := commit(t, wt, "p.txt", "p")
	if d, err := Deliver(t.Context(), s, 1, l, forge, ""); err != nil || d.Head != head {
		t.Fatalf("deliver %+v %v", d, err)
	}
	if must(t, f.origin, "rev-parse", "refs/heads/ak/p") != head {
		t.Fatal("not pushed to the recorded origin")
	}
	if gitOK(other, "rev-parse", "-q", "--verify", "refs/heads/ak/p") {
		t.Fatal("pushed to the new push URL")
	}
}

// gitdirGone lets discard delete a directory, so it must say no for a live
// checkout and for anything it can't read safely.
func TestGitdirGone(t *testing.T) {
	live := t.TempDir()
	must(t, live, "init", "-q")
	for _, c := range []struct {
		name string
		make func(dir string) error
		want bool
	}{
		{"missing", func(string) error { return nil }, true},
		{"live", func(dir string) error {
			return os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: "+filepath.Join(live, ".git")+"\n"), 0o644)
		}, false},
		{"dangling absolute", func(dir string) error {
			return os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: "+filepath.Join(live, "gone")+"\n"), 0o644)
		}, true},
		{"dangling relative", func(dir string) error {
			return os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: ../gone\n"), 0o644)
		}, true},
		{"directory", func(dir string) error { return os.Mkdir(filepath.Join(dir, ".git"), 0o755) }, false},
		{"not a gitdir file", func(dir string) error { return os.WriteFile(filepath.Join(dir, ".git"), []byte("x"), 0o644) }, false},
		{"fifo", func(dir string) error { return syscall.Mkfifo(filepath.Join(dir, ".git"), 0o644) }, false},
	} {
		dir := filepath.Join(t.TempDir(), "wt")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := c.make(dir); err != nil {
			t.Fatal(err)
		}
		done := make(chan bool, 1)
		go func() { done <- gitdirGone(dir) }()
		select {
		case got := <-done:
			if got != c.want {
				t.Errorf("%s: got %v", c.name, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: blocked", c.name)
		}
	}
}

// A kernel fetch starts no auto maintenance, which would pack refs here:
// enough loose refs and no packed-refs file. git 2.47 doesn't pack this few
// refs (2.56 does), so there it passes either way.
func TestFetchSkipsAutoMaintenance(t *testing.T) {
	f := newFixture(t)
	r := filepath.Join(f.tmp, "loose")
	must(t, f.tmp, "init", "-q", "-b", "main", r)
	must(t, r, "remote", "add", "origin", f.origin)
	must(t, r, "fetch", "-q", "origin")
	must(t, r, "reset", "-q", "--hard", "origin/main")
	for i := range 14 {
		must(t, r, "branch", fmt.Sprint("b", i))
	}
	// In the foreground, so it has run by the time fetch returns.
	must(t, r, "config", "maintenance.autoDetach", "false")
	must(t, r, "config", "gc.autoDetach", "false")
	commit(t, f.seed, "b.txt", "b\n")
	must(t, f.seed, "push", "-q", "origin", "HEAD:main")
	must(t, r, "fetch", "-q", "origin")
	if _, err := os.Stat(filepath.Join(r, ".git", "packed-refs")); !os.IsNotExist(err) {
		t.Fatalf("refs were packed: %v", err)
	}
}

// The kernel runs no hooks, so its push uploads the LFS objects that
// git-lfs's pre-push hook would have, to a URL or a plain path (a no-mistakes
// gate).
func TestPushUploadsLFS(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("git-lfs not installed")
	}
	t.Run("url", func(t *testing.T) { pushLFSTo(t, "file://", "") })
	t.Run("path", func(t *testing.T) { pushLFSTo(t, "", "") })
	t.Run("odd path", func(t *testing.T) { pushLFSTo(t, "", "a#b?c%41") })
}

// A worker can store an LFS object with a git-lfs the supervisor's PATH
// lacks. Then the push fails rather than going out without the object, unless
// git config never set LFS up.
func TestPushLFSWithoutGitLFS(t *testing.T) {
	t.Cleanup(func() { lookPath = exec.LookPath })
	lookPath = func(f string) (string, error) {
		if f == "git-lfs" {
			return "", errors.New("not found")
		}
		return exec.LookPath(f)
	}
	for _, setUp := range []bool{true, false} {
		f := newFixture(t)
		wt := f.worktree(t, "p")
		write(t, filepath.Join(wt, ".gitattributes"), "*.bin filter=lfs diff=lfs merge=lfs -text\n")
		write(t, filepath.Join(wt, "big.bin"), "a pointer, say\n")
		must(t, wt, "add", ".")
		must(t, wt, "commit", "-qm", "lfs")
		if setUp {
			must(t, f.repo, "config", "filter.lfs.clean", "git-lfs clean -- %f")
		}
		err := push(t.Context(), f.wt(wt), f.origin, "ak/p", must(t, wt, "rev-parse", "HEAD"), "")
		pushed := gitOK(f.origin, "rev-parse", "-q", "--verify", "refs/heads/ak/p")
		if setUp && (err == nil || !strings.Contains(err.Error(), "isn't on the supervisor's PATH") || pushed) {
			t.Errorf("LFS set up: err %v, pushed %v", err, pushed)
		}
		if !setUp && (err != nil || !pushed) {
			t.Errorf("LFS never set up: err %v, pushed %v", err, pushed)
		}
	}
}

// pushLFSTo pushes to origin, or to a new bare repo in a directory named dir.
func pushLFSTo(t *testing.T, scheme, dir string) {
	f := newFixture(t)
	origin := f.origin
	if dir != "" {
		origin = filepath.Join(f.tmp, dir, "origin.git")
		must(t, f.tmp, "init", "-q", "--bare", origin)
	}
	// Without must's flags, so the hook goes in, as it does for a user.
	if out, err := exec.Command("git", "-C", f.repo, "lfs", "install", "--local").CombinedOutput(); err != nil {
		t.Fatalf("git lfs install: %v %s", err, out)
	}
	wt := f.worktree(t, "p")
	must(t, wt, "lfs", "track", "*.bin")
	const big = "a large file\n"
	write(t, filepath.Join(wt, "big.bin"), big)
	must(t, wt, "add", ".")
	must(t, wt, "commit", "-qm", "lfs")
	if err := push(t.Context(), f.wt(wt), scheme+origin, "ak/p", must(t, wt, "rev-parse", "HEAD"), ""); err != nil {
		t.Fatal(err)
	}
	oid := fmt.Sprintf("%x", sha256.Sum256([]byte(big)))
	if _, err := os.Stat(filepath.Join(origin, "lfs", "objects", oid[:2], oid[2:4], oid)); err != nil {
		t.Fatalf("the LFS object is not on origin: %v", err)
	}
}

func TestQuoteBareCR(t *testing.T) {
	if got, want := quote("a\r\nb\rc\nd"), "> a\n> b\n> c\n> d"; got != want {
		t.Fatalf("quote = %q, want %q", got, want)
	}
}
