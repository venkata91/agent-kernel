// Package skillstest makes skills pack repos for tests. Only tests import it.
package skillstest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Repo makes a skills pack repo in a temp dir. Its annotated tag good holds a
// factory-worker plugin with the skill implement, and its tag bare holds no
// plugin. It returns the repo's file URL and good's commit.
func Repo(t testing.TB) (url, sha string) {
	t.Helper()
	repo := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	write(t, filepath.Join(repo, "README.md"), "skills\n")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "no pack")
	git(t, repo, "tag", "bare")
	write(t, filepath.Join(repo, "plugins", "factory-worker", "skills", "implement", "SKILL.md"),
		"---\nname: implement\ndescription: write the code\n---\nDo it.\n")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "pack")
	git(t, repo, "tag", "-a", "-m", "good", "good")
	return "file://" + repo, git(t, repo, "rev-parse", "HEAD")
}

// ReviewerRepo adds a reviewer plugin to Repo, tagged reviewer.
func ReviewerRepo(t testing.TB) (url, sha string) {
	t.Helper()
	url, _ = Repo(t)
	repo := strings.TrimPrefix(url, "file://")
	write(t, filepath.Join(repo, "plugins", "factory-reviewer", "skills", "review", "SKILL.md"),
		"---\nname: review\ndescription: review the code\n---\nReview it.\n")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "reviewer pack")
	git(t, repo, "tag", "reviewer")
	return url, git(t, repo, "rev-parse", "HEAD")
}

// UnfinishedReviewerRepo adds a malformed reviewer skill, tagged wip.
func UnfinishedReviewerRepo(t testing.TB) (url, sha string) {
	t.Helper()
	url, _ = ReviewerRepo(t)
	repo := strings.TrimPrefix(url, "file://")
	write(t, filepath.Join(repo, "plugins", "factory-reviewer", "skills", "review", "SKILL.md"),
		"---\nname: review\n---\n")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "unfinished reviewer")
	git(t, repo, "tag", "wip")
	return url, git(t, repo, "rev-parse", "HEAD")
}

func git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t",
		"GIT_COMMITTER_EMAIL=t@t", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t testing.TB, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}
