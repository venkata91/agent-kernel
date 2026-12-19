package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/devlane"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// repo is a clone of a one-commit origin, with a branch topic that holds a
// commit of its own and is not checked out.
func repo(t *testing.T) (dir, topic string) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "bench@example.invalid")
	}
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	origin, dir := filepath.Join(tmp, "origin.git"), filepath.Join(tmp, "repo")
	git(t, tmp, "init", "-q", "--bare", "-b", "main", origin)
	git(t, tmp, "clone", "-q", origin, dir)
	git(t, dir, "commit", "-q", "--allow-empty", "-m", "init")
	git(t, dir, "push", "-q", "origin", "HEAD:main")
	git(t, dir, "switch", "-q", "-c", "topic")
	git(t, dir, "commit", "-q", "--allow-empty", "-m", "unmerged work")
	topic = git(t, dir, "rev-parse", "HEAD")
	git(t, dir, "switch", "-q", "main")
	return dir, topic
}

// A run whose branch already exists refuses it and leaves it alone.
func TestOnceKeepsExistingBranch(t *testing.T) {
	dir, topic := repo(t)
	req := devlane.Acquire{Lane: "b", Repo: dir, Dir: filepath.Join(t.TempDir(), "wt"), Branch: "topic", Base: "main",
		Start: git(t, dir, "rev-parse", "origin/main")}
	if _, _, _, err := once(context.Background(), devlane.ProviderFor(nil), req); err == nil ||
		!strings.Contains(err.Error(), "already exists") {
		t.Fatalf("once: %v", err)
	}
	if got := git(t, dir, "rev-parse", "topic"); got != topic {
		t.Fatalf("topic moved to %s", got)
	}
}

// A -base that is a refspec is refused before git fetch sees it.
func TestRunRefusesRefspecBase(t *testing.T) {
	dir, topic := repo(t)
	if err := run(dir, "+refs/heads/main:refs/heads/topic", 1, true); err == nil ||
		!strings.Contains(err.Error(), "not a branch name") {
		t.Fatalf("run: %v", err)
	}
	if got := git(t, dir, "rev-parse", "topic"); got != topic {
		t.Fatalf("topic moved to %s", got)
	}
}

func TestMedian(t *testing.T) {
	if got := median([]time.Duration{10 * time.Second, 2 * time.Second}); got != 6*time.Second {
		t.Fatalf("even median %v", got)
	}
	if got := median([]time.Duration{3, 1, 2}); got != 2 {
		t.Fatalf("odd median %v", got)
	}
}
