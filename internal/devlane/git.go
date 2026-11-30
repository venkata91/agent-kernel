// Package devlane is the dev pack: git worktrees for coding lanes, the landed
// check that gates cleanup, PR delivery through a forge, and the task brief.
package devlane

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/venkata91/agent-kernel/internal/gitenv"
	"github.com/venkata91/agent-kernel/internal/store"
)

// env is this process's environment without the variables that override -C,
// plus extra.
func env(extra ...string) []string {
	return append(gitenv.Without(os.Environ(), gitenv.RepoVars()), extra...)
}

// git runs git in dir and returns trimmed stdout.
func git(dir string, args ...string) (string, error) {
	return gitCtx(context.Background(), dir, args...)
}

// gitCtx is git, stopped when ctx ends, so a stalled fetch, push or
// ls-remote cannot hold up a delivery, or a landed check in the supervisor's
// tick, past its deadline.
func gitCtx(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := command(ctx, "git", append([]string{"-C", dir}, args...)...)
	// Never let git block on a credential prompt or an editor.
	cmd.Env = env("GIT_TERMINAL_PROMPT=0", "GIT_EDITOR=true")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := runCmd(ctx, cmd); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return strings.TrimSpace(out.String()), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err,
			strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// command is exec.Command, except that when ctx ends it signals the
// command's whole process group: an ssh or credential helper left holding the
// output pipe would otherwise keep Wait blocked. It sends SIGTERM, not
// SIGKILL, so git removes its ref locks in the shared git dir; runCmd kills
// whatever is left.
func command(ctx context.Context, name string, args ...string) *exec.Cmd {
	if ctx.Done() == nil {
		return exec.Command(name, args...)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = time.Second
	return cmd
}

// runCmd runs a command from command, then kills its group if ctx ended, in
// case something in it ignored SIGTERM.
func runCmd(ctx context.Context, cmd *exec.Cmd) error {
	err := cmd.Run()
	if ctx.Err() != nil && cmd.Process != nil && cmd.SysProcAttr != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	return err
}

// gitOK runs git and reports only whether it exited 0.
func gitOK(dir string, args ...string) bool {
	_, err := git(dir, args...)
	return err == nil
}

// DefaultBranch returns origin's default branch, falling back to "main".
func DefaultBranch(repo string) string {
	if ref, err := git(repo, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err == nil {
		return strings.TrimPrefix(ref, "origin/")
	}
	return "main"
}

// ValidBranch reports whether name is a plain branch name. Base branches reach
// `git fetch origin <base>`, where a leading dash would be read as an option
// and a refspec could overwrite a local branch.
func ValidBranch(name string) bool {
	if name == "" || strings.HasPrefix(name, "-") || strings.ContainsAny(name, ":+") {
		return false
	}
	return exec.Command("git", "check-ref-format", "refs/heads/"+name).Run() == nil
}

// CreateWorktree creates path on branch, starting a new branch from
// origin/<base>, or reusing the branch if it already exists.
func CreateWorktree(repo, path, branch, base string) error {
	if _, err := git(repo, "fetch", "origin", base); err != nil {
		return err
	}
	if gitOK(repo, "show-ref", "--verify", "--quiet", "refs/heads/"+branch) {
		_, err := git(repo, "worktree", "add", path, branch)
		return err
	}
	_, err := git(repo, "worktree", "add", "-b", branch, path, "origin/"+base)
	return err
}

// RepoRoot returns the top level of the checkout at path. Delivery pushes to
// origin, so a repo without one is refused up front.
func RepoRoot(path string) (string, error) {
	top, err := git(path, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("%s is not a git checkout", path)
	}
	if !gitOK(top, "remote", "get-url", "origin") {
		return "", fmt.Errorf("%s has no origin remote", top)
	}
	return top, nil
}

// Origin returns the top level of the checkout at dir and its origin URL.
func Origin(dir string) (top, url string, err error) {
	if top, err = RepoRoot(dir); err != nil {
		return "", "", err
	}
	url, err = git(top, "remote", "get-url", "origin")
	return top, url, err
}

// Remotes returns origin's fetch and push URLs in repo. A relative path is
// made absolute, since git also runs from the lane's worktree.
func Remotes(repo string) (fetch, push string, err error) {
	top, fetch, err := Origin(repo)
	if err != nil {
		return "", "", err
	}
	if push, err = git(top, "remote", "get-url", "--push", "origin"); err != nil {
		return "", "", err
	}
	return absURL(fetch, top), absURL(push, top), nil
}

func absURL(u, top string) string {
	if filepath.IsAbs(u) || strings.Contains(u, ":") {
		return u
	}
	return filepath.Join(top, u)
}

// HandoffURL returns the no-mistakes remote's push URL in repo, made
// absolute as Remotes does.
func HandoffURL(repo string) (string, error) {
	top, err := git(repo, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	u, err := git(top, "remote", "get-url", "--push", NoMistakesRemote)
	if err != nil {
		return "", err
	}
	return absURL(u, top), nil
}

// OriginMoved says how origin (or the no-mistakes remote) in l's repo differs
// from what it was at submit, or "" if it has not changed. The worktree shares
// the repo's config, so a worker can repoint them; the lane must not then
// deliver or remember there. The caller adds what to do next.
func OriginMoved(l *store.Lane) string {
	const tail = ". A worker may have changed it. Check it and restore it with git remote set-url"
	if l.OriginURL != "" {
		fetch, push, err := Remotes(l.Repo)
		if err != nil {
			return fmt.Sprintf("cannot read origin in %s: %v", l.Repo, err)
		}
		if fetch != l.OriginURL || push != l.PushURL {
			return fmt.Sprintf("origin in %s changed after the lane was submitted: it was %s, and is now %s",
				l.Repo, urls(l.OriginURL, l.PushURL), urls(fetch, push)) + tail
		}
	}
	if l.HandoffURL != "" {
		u, err := HandoffURL(l.Repo)
		if err != nil {
			return fmt.Sprintf("cannot read the %s remote in %s: %v", NoMistakesRemote, l.Repo, err)
		}
		if u != l.HandoffURL {
			return fmt.Sprintf("the %s remote in %s changed after the lane was submitted: it was %s, and is now %s",
				NoMistakesRemote, l.Repo, l.HandoffURL, u) + tail
		}
	}
	return ""
}

func urls(fetch, push string) string {
	if fetch == push {
		return fetch
	}
	return fetch + " (push " + push + ")"
}

// FetchURL is where l fetches origin from; see remotes.
func FetchURL(l *store.Lane) string {
	fetch, _ := remotes(l)
	return fetch
}

// remotes are where l fetches and pushes: origin's URLs at submit, or origin
// itself on a lane from before they were recorded.
func remotes(l *store.Lane) (fetch, push string) {
	if l.OriginURL == "" {
		return "origin", "origin"
	}
	return l.OriginURL, l.PushURL
}

// EnsureWorktree creates the worktree, or accepts one already at path on
// branch (a launch that crashed after creating it). The branch starts at
// commit start if given (a review lane's), else at origin/base.
func EnsureWorktree(repo, path, branch, base, start string) error {
	if _, err := os.Stat(path); err != nil && start != "" {
		if gitOK(repo, "show-ref", "--verify", "--quiet", "refs/heads/"+branch) {
			_, err := git(repo, "worktree", "add", path, branch)
			return err
		}
		_, err := git(repo, "worktree", "add", "-b", branch, path, start)
		return err
	} else if err != nil {
		return CreateWorktree(repo, path, branch, base)
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	top, err := git(path, "rev-parse", "--show-toplevel")
	if err != nil || top != real {
		return fmt.Errorf("%s exists and is not a worktree", path)
	}
	if cur, err := git(path, "symbolic-ref", "--short", "HEAD"); err != nil || cur != branch {
		return fmt.Errorf("worktree %s is on %q, want %s", path, cur, branch)
	}
	return nil
}

// RemoveWorktree removes the worktree and deletes its local branch. force
// discards uncommitted and unlanded work, so only an explicit discard sets it.
func RemoveWorktree(repo, path, branch string, force bool) error {
	if _, err := os.Stat(path); err == nil {
		args := []string{"worktree", "remove", path}
		if force {
			args = []string{"worktree", "remove", "--force", path}
		}
		if _, err := git(repo, args...); err != nil {
			// A removal cut short (a crash, say) can take the .git file first,
			// and git then refuses to remove the rest.
			if _, serr := os.Lstat(filepath.Join(path, ".git")); !force || !os.IsNotExist(serr) {
				return err
			}
			if err := os.RemoveAll(path); err != nil {
				return err
			}
		}
	}
	git(repo, "worktree", "prune")
	if gitOK(repo, "show-ref", "--verify", "--quiet", "refs/heads/"+branch) {
		if _, err := git(repo, "branch", "-D", branch); err != nil {
			return err
		}
	}
	return nil
}

// Submodules names the submodules that stop git removing wt without --force:
// ones checked out now, and the repos git keeps for wt's submodules after a
// deinit. --force would delete their repos, and the kernel runs nothing inside
// them to see what work they hold.
func Submodules(wt string) (string, error) {
	out, err := git(wt, "ls-files", "-s", "-z")
	if err != nil {
		return "", err
	}
	var names []string
	for _, e := range strings.Split(out, "\x00") {
		meta, path, ok := strings.Cut(e, "\t")
		if !ok || !strings.HasPrefix(meta, "160000 ") {
			continue
		}
		if _, err := os.Lstat(filepath.Join(wt, path, ".git")); err == nil {
			names = append(names, strconv.Quote(path))
		}
	}
	gitDir, err := git(wt, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	if _, err := os.Lstat(filepath.Join(gitDir, "modules")); err == nil {
		names = append(names, "the submodule repos in "+filepath.Join(gitDir, "modules"))
	}
	return strings.Join(names, ", "), nil
}

// Locked reports whether git worktree lock was run on wt, which makes git
// refuse to remove it, even with one --force.
func Locked(wt string) bool {
	gitDir, err := git(wt, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return false
	}
	_, err = os.Lstat(filepath.Join(gitDir, "locked"))
	return err == nil
}

// ForgetWorktree drops git's record of a worktree whose directory is gone
// and reports whether its branch still exists.
func ForgetWorktree(repo, branch string) (branchLeft bool, err error) {
	if _, err := git(repo, "worktree", "prune"); err != nil {
		return false, err
	}
	return gitOK(repo, "show-ref", "--verify", "--quiet", "refs/heads/"+branch), nil
}

// Dirty returns `git status --porcelain` output including untracked files.
func Dirty(wt string) (string, error) {
	out, err := git(wt, "status", "--porcelain", "--untracked-files=all")
	// The listing reaches the worker's next brief, an argv string the kernel
	// caps at 128 KiB; a worktree with thousands of untracked files would
	// make that launch fail.
	if lines := strings.Split(out, "\n"); err == nil && len(lines) > maxDirty {
		out = strings.Join(lines[:maxDirty], "\n") + fmt.Sprintf("\n... and %d more", len(lines)-maxDirty)
	}
	return out, err
}

const maxDirty = 20

// dirtyCount says how many files a Dirty listing names.
func dirtyCount(dirty string) string {
	lines := strings.Split(dirty, "\n")
	n := len(lines)
	var more int
	if _, err := fmt.Sscanf(lines[n-1], "... and %d more", &more); err == nil {
		n += more - 1
	}
	if n == 1 {
		return "1 file"
	}
	return fmt.Sprintf("%d files", n)
}

func Head(wt string) (string, error) { return git(wt, "rev-parse", "HEAD") }

// Ahead counts commits on HEAD that origin/<base> does not have.
func Ahead(wt, base string) (int, error) {
	out, err := git(wt, "rev-list", "--count", "origin/"+base+"..HEAD")
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(out)
}

// remoteSHA returns the commit remote has for branch, or "" if none.
func remoteSHA(ctx context.Context, wt, remote, branch string) (string, error) {
	out, err := gitCtx(ctx, wt, "ls-remote", remote, "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	if f := strings.Fields(out); len(f) > 0 {
		return f[0], nil
	}
	return "", nil
}

// push pushes sha to branch on remote. With lease set it force-pushes, but
// only while remote still has branch at lease. It takes sha, not HEAD, since
// the worker may have committed past the head that was checked.
func push(ctx context.Context, wt, remote, branch, sha, lease string) error {
	args := []string{"push"}
	if lease != "" {
		args = append(args, "--force-with-lease=refs/heads/"+branch+":"+lease)
	}
	_, err := gitCtx(ctx, wt, append(args, remote, sha+":refs/heads/"+branch)...)
	return err
}

// Landed is the result of the landed check.
type Landed struct {
	Landed bool
	Reason string
}

// ErrInconclusive wraps failures that leave the landed question open. Callers
// must treat it as not landed.
var ErrInconclusive = errors.New("landed check inconclusive")

// CheckLanded decides whether the work in worktree wt is safe to delete. For
// the pr and push modes the order follows firstmate's teardown check:
//  1. uncommitted or untracked changes are never landed;
//  2. HEAD reachable from an origin remote-tracking branch (pushed) is landed;
//  3. a merged PR for the branch whose head contains HEAD is landed;
//  4. HEAD's content already in origin/<base> (squash merge) is landed;
//  5. anything else is not landed, and an error (ErrInconclusive) is too.
//
// A local lane was never pushed, so after step 1 it is landed only when the
// local <base> or origin/<base> holds HEAD's work, by ancestry or content.
//
// remote is where to fetch origin from: the lane's recorded URL, or "origin".
// Git resolves a relative origin URL against the worktree, not the repo.
func CheckLanded(ctx context.Context, wt, remote, base, branch, mode string, forge Forge) (Landed, error) {
	dirty, err := Dirty(wt)
	if err != nil {
		return Landed{}, fmt.Errorf("%w: %v", ErrInconclusive, err)
	}
	if dirty != "" {
		return Landed{false, "uncommitted changes in the worktree"}, nil
	}
	if mode == DeliverLocal {
		// origin/<base> may hold HEAD by plain ancestry even when the
		// local <base> needs a merge-tree this git can't run.
		ok, localErr := contains(wt, "refs/heads/"+base)
		if ok {
			return Landed{true, "HEAD's work is on " + base}, nil
		}
		if _, err := gitCtx(ctx, wt, "fetch", remote, "+refs/heads/"+base+":refs/remotes/origin/"+base); err != nil {
			return Landed{}, fmt.Errorf("%w: %v", ErrInconclusive, err)
		}
		if ok, err := contains(wt, "origin/"+base); err != nil {
			return Landed{}, err
		} else if ok {
			return Landed{true, "HEAD's work is on origin/" + base}, nil
		}
		if localErr != nil {
			return Landed{}, localErr
		}
		return Landed{false, fmt.Sprintf("branch %s is not in %s yet; merge it into %s", branch, base, base)}, nil
	}
	if _, err := gitCtx(ctx, wt, "fetch", "--prune", remote, "+refs/heads/*:refs/remotes/origin/*"); err != nil {
		return Landed{}, fmt.Errorf("%w: %v", ErrInconclusive, err)
	}
	head, err := Head(wt)
	if err != nil {
		return Landed{}, fmt.Errorf("%w: %v", ErrInconclusive, err)
	}
	unpushed, err := git(wt, "rev-list", "HEAD", "--not", "--remotes=origin")
	if err != nil {
		return Landed{}, fmt.Errorf("%w: %v", ErrInconclusive, err)
	}
	if unpushed == "" {
		return Landed{true, "HEAD is reachable from origin"}, nil
	}
	if forge != nil {
		if pr, err := forge.FindPR(ctx, wt, branch); err == nil && pr != nil && pr.State == "MERGED" && pr.HeadRefOid != "" {
			if pr.HeadRefOid == head || gitOK(wt, "merge-base", "--is-ancestor", head, pr.HeadRefOid) {
				return Landed{true, "merged PR " + pr.URL + " contains HEAD"}, nil
			}
		}
	}
	if ok, err := contains(wt, "origin/"+base); err != nil {
		return Landed{}, err
	} else if ok {
		return Landed{true, "HEAD's changes are already on origin/" + base}, nil
	}
	return Landed{false, fmt.Sprintf("%d commit(s) not on origin and not merged", len(strings.Fields(unpushed)))}, nil
}

// sharedGitlink returns a submodule path that both ref and HEAD change from a
// merge base, or "". Without a merge base any gitlink on both sides counts.
func sharedGitlink(wt, ref string) (string, error) {
	bases, err := git(wt, "merge-base", "--all", ref, "HEAD")
	var ee *exec.ExitError
	if err != nil && !(errors.As(err, &ee) && ee.ExitCode() == 1) {
		return "", err
	}
	links := func(base, side string) (map[string]bool, error) {
		args := []string{"ls-tree", "-r", "-z", side}
		if base != "" {
			args = []string{"diff-tree", "-r", "-z", base, side}
		}
		out, err := git(wt, args...)
		if err != nil {
			return nil, err
		}
		got := map[string]bool{}
		f := strings.Split(out, "\x00")
		for i := 0; i < len(f); i++ {
			meta := f[i]
			if base != "" {
				// diff-tree -z: ":<mode> <mode> <oid> <oid> <status>" NUL path NUL
				if i+1 >= len(f) {
					break
				}
				i++
				if strings.Contains(meta, "160000 ") {
					got[f[i]] = true
				}
				continue
			}
			// ls-tree -z: "<mode> <type> <oid>\t<path>" NUL
			if m, path, ok := strings.Cut(meta, "\t"); ok && strings.HasPrefix(m, "160000 ") {
				got[path] = true
			}
		}
		return got, nil
	}
	bs := strings.Fields(bases)
	if len(bs) == 0 {
		bs = []string{""}
	}
	for _, base := range bs {
		ours, err := links(base, "HEAD")
		if err != nil {
			return "", err
		}
		theirs, err := links(base, ref)
		if err != nil {
			return "", err
		}
		for path := range ours {
			if theirs[path] {
				return path, nil
			}
		}
	}
	return "", nil
}

// contains reports whether ref already has HEAD's work: HEAD is its ancestor,
// or merging HEAD into it changes nothing (a squash or rebase merge). It
// returns ErrInconclusive when merge-tree cannot answer.
func contains(wt, ref string) (bool, error) {
	if gitOK(wt, "merge-base", "--is-ancestor", "HEAD", ref) {
		return true, nil
	}
	tree, err := git(wt, "rev-parse", "--verify", "-q", ref+"^{tree}")
	if err != nil {
		return false, nil // no such ref holds anything
	}
	// merge-ort opens the repo checked out at a gitlink both sides changed,
	// and a worker can make that a partial clone whose lazy fetch runs a
	// command it chose.
	if path, err := sharedGitlink(wt, ref); err != nil {
		return false, fmt.Errorf("%w: %v", ErrInconclusive, err)
	} else if path != "" {
		return false, fmt.Errorf("%w: HEAD and %s both change submodule %s, so squash-merge detection is skipped; "+
			"check by hand that the work landed", ErrInconclusive, ref, path)
	}
	out, err := git(wt, "merge-tree", "--write-tree", ref, "HEAD")
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, nil // conflicts: not landed
	}
	if err != nil {
		return false, fmt.Errorf("%w: squash-merge detection needs git 2.38 or later: %v", ErrInconclusive, err)
	}
	return strings.SplitN(out, "\n", 2)[0] == tree, nil
}
