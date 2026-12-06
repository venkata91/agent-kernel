package devlane

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Clone clones url into dir, which must not exist yet, for the repo
// registry. It clones into a temporary directory beside dir first, so a
// failed clone leaves nothing at dir.
func Clone(ctx context.Context, url, dir string) error {
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	if _, err := os.Lstat(dir); err == nil {
		return fmt.Errorf("%s already exists", dir)
	}
	tmp, err := os.MkdirTemp(parent, "."+filepath.Base(dir)+".clone-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	// Lane worktrees fetch their own LFS objects; the clone needs none.
	if _, err := gitEnvCtx(ctx, parent, []string{"GIT_LFS_SKIP_SMUDGE=1"}, "clone", "--", url, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, dir)
}

// ClonedWork says what in a clone the kernel made would be lost by deleting
// it: changes not committed, worktrees besides its own, and commits on local
// branches that no remote branch has. "" means nothing.
func ClonedWork(dir string) (string, error) {
	var why []string
	st, err := git(dir, "status", "--porcelain")
	if err != nil {
		return "", err
	}
	if st != "" {
		why = append(why, "uncommitted changes")
	}
	wt, err := git(dir, "worktree", "list", "--porcelain")
	if err != nil {
		return "", err
	}
	if n := strings.Count(wt, "worktree "); n > 1 {
		why = append(why, fmt.Sprintf("%d worktrees besides its own", n-1))
	}
	log, err := git(dir, "log", "--branches", "--not", "--remotes", "--format=%h %s", "-n", "5")
	if err != nil {
		return "", err
	}
	if log != "" {
		why = append(why, "commits no remote has: "+strings.ReplaceAll(log, "\n", "; "))
	}
	return strings.Join(why, ", "), nil
}
