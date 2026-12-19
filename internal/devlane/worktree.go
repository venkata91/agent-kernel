package devlane

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/venkata91/agent-kernel/internal/store"
)

// Worktree is a lane's worktree and the checkout it was made from. Every
// kernel git call in Dir goes through it: it checks Dir's git pointers
// against Repo first, and leaves LFS downloads to Repo.
type Worktree struct {
	Repo, Dir string
}

// LaneWorktree is l's worktree.
func LaneWorktree(l *store.Lane) Worktree { return Worktree{l.Repo, l.Worktree} }

// noLFSDownloads points git-lfs at a file:// endpoint that doesn't exist, so
// git-lfs in a lane worktree uses only local objects and never follows an
// lfs.url in the worker's .lfsconfig, since git config beats .lfsconfig.
// fetchLFS downloads from your checkout first.
var noLFSDownloads = [2]string{"lfs.url", "file:///dev/null/ak-no-lfs-downloads"}

func (w Worktree) gitEnvCtx(ctx context.Context, extra []string, args ...string) (string, error) {
	if err := w.check(ctx); err != nil {
		return "", err
	}
	return runGit(ctx, w.Repo, w.Dir, [][2]string{noLFSDownloads}, extra, args...)
}

func (w Worktree) gitCtx(ctx context.Context, args ...string) (string, error) {
	return w.gitEnvCtx(ctx, nil, args...)
}

func (w Worktree) git(args ...string) (string, error) {
	return w.gitCtx(context.Background(), args...)
}

func (w Worktree) gitOK(args ...string) bool {
	_, err := w.git(args...)
	return err == nil
}

// ErrPointers is a lane worktree whose git pointers aren't what git worktree
// add wrote.
var ErrPointers = errors.New("the worktree's git pointers changed")

// check refuses w unless its .git file, its gitdir and commondir in Repo's
// worktrees/, and its config.worktree say what git worktree add wrote. git
// reads them before anything else in Dir, and a worker can write all of
// them: a moved pointer or config.worktree can give the kernel's calls a
// config that runs commands, such as core.sshCommand, which safeFlags don't
// cover. A worker that changes them between this check and the call still
// gets them read.
func (w Worktree) check(ctx context.Context) error {
	refuse := func(format string, a ...any) error {
		return fmt.Errorf("%w in %s: %s; a worker may have changed it, so the kernel runs no git there",
			ErrPointers, w.Dir, fmt.Sprintf(format, a...))
	}
	common, err := commonDir(ctx, w.Repo)
	if err != nil {
		return err
	}
	dir, err := filepath.EvalSymlinks(w.Dir)
	if err != nil {
		return err
	}
	admin, err := pointer(filepath.Join(dir, ".git"), "gitdir: ")
	if err != nil {
		return refuse("%v", err)
	}
	if filepath.Dir(admin) != filepath.Join(common, "worktrees") {
		return refuse(".git names %q, which is not in %s", admin, filepath.Join(common, "worktrees"))
	}
	if back, err := pointer(filepath.Join(admin, "gitdir"), ""); err != nil {
		return refuse("%v", err)
	} else if back != filepath.Join(dir, ".git") {
		return refuse("%s names %q", filepath.Join(admin, "gitdir"), back)
	}
	if cd, err := pointer(filepath.Join(admin, "commondir"), ""); err != nil {
		return refuse("%v", err)
	} else if cd != common {
		return refuse("%s names %q, not %s", filepath.Join(admin, "commondir"), cd, common)
	}
	if keys, err := worktreeConfig(ctx, filepath.Join(admin, "config.worktree")); err != nil {
		return refuse("%v", err)
	} else if len(keys) > 0 {
		return refuse("%s sets %s, and only sparse-checkout settings may be set there",
			filepath.Join(admin, "config.worktree"), strings.Join(keys, ", "))
	}
	return nil
}

var commonDirs sync.Map

// commonDir is repo's git common dir, symlinks resolved.
func commonDir(ctx context.Context, repo string) (string, error) {
	if !filepath.IsAbs(repo) {
		return "", fmt.Errorf("repo %q is not an absolute path", repo)
	}
	if d, ok := commonDirs.Load(repo); ok {
		return d.(string), nil
	}
	d, err := gitCtx(ctx, repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	if d, err = filepath.EvalSymlinks(d); err != nil {
		return "", err
	}
	commonDirs.Store(repo, d)
	return d, nil
}

// pointer reads the path a git pointer file names after prefix, resolved
// against the file's directory. It refuses a path that isn't clean or goes
// through a symlink, which git doesn't write, since the kernel and git can
// resolve one differently: /proc/self/cwd is each reader's own cwd.
func pointer(file, prefix string) (string, error) {
	// A worker could leave a FIFO here, whose open never returns.
	if fi, err := os.Lstat(file); err != nil {
		return "", err
	} else if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", file)
	}
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil {
		return "", err
	}
	// git reads the whole file, so a cut-off one names another path to git.
	if len(b) > 4096 {
		return "", fmt.Errorf("%s is too long", file)
	}
	p, ok := strings.CutPrefix(strings.TrimSuffix(string(b), "\n"), prefix)
	// git drops a trailing \r, so a path with one names another file to git.
	if !ok || p == "" || strings.ContainsAny(p, "\r\n\x00") {
		return "", fmt.Errorf("%s doesn't name a path", file)
	}
	// In an unclean path a .. that stops at / can cancel a symlink before the
	// check below sees it: /proc/self/cwd/../../../x.
	if filepath.Clean(p) != p {
		return "", fmt.Errorf("%s doesn't name a clean path", file)
	}
	if !filepath.IsAbs(p) {
		// Not filepath.Join, whose clean would let a leading .. cancel a
		// symlink at the end of file's dir before the check below.
		p = filepath.Dir(file) + string(filepath.Separator) + p
	}
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	if resolved != filepath.Clean(p) {
		return "", fmt.Errorf("%s names a path through a symlink", file)
	}
	return resolved, nil
}

// sparseKeys are what git sparse-checkout writes to config.worktree.
var sparseKeys = map[string]bool{"core.sparsecheckout": true, "core.sparsecheckoutcone": true, "index.sparse": true}

// worktreeConfig lists the keys file sets other than sparseKeys. Includes
// aren't followed, so an include shows up as a key.
func worktreeConfig(ctx context.Context, file string) ([]string, error) {
	if fi, err := os.Lstat(file); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	} else if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", file)
	}
	out, err := gitCtx(ctx, "/", "config", "--no-includes", "--file", file, "--null", "--list")
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, kv := range strings.Split(out, "\x00") {
		if key, _, _ := strings.Cut(kv, "\n"); key != "" && !sparseKeys[key] {
			keys = append(keys, fmt.Sprintf("%q", key))
		}
	}
	return keys, nil
}

// fetchLFS downloads into the shared LFS store, from your checkout repo and
// under its config, the objects a checkout of commit needs. A lane worktree's
// own git-lfs then finds them locally (see noLFSDownloads). It does nothing
// when repo's config keeps no git-lfs filter or commit doesn't use LFS.
func fetchLFS(ctx context.Context, repo, commit string) error {
	return fetchLFSStep(ctx, repo, commit, nil)
}

// fetchLFSStep is fetchLFS that reports a download as step "lfs fetch".
func fetchLFSStep(ctx context.Context, repo, commit string, step Step) error {
	if _, lfs := configOff(ctx, repo); !lfs {
		return nil
	}
	if uses, err := usesLFS(ctx, repo, commit); err != nil || !uses {
		return err
	}
	return step.Run("lfs fetch", func() error {
		_, err := gitCtx(ctx, repo, "lfs", "fetch", "origin", commit)
		return err
	})
}
