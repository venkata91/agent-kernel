package supervisor

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/venkata91/agent-kernel/internal/testenv"
)

func TestMain(m *testing.M) {
	testenv.ScrubGit()
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "ak test", "GIT_COMMITTER_NAME": "ak test",
		"GIT_AUTHOR_EMAIL": "ak@example.invalid", "GIT_COMMITTER_EMAIL": "ak@example.invalid",
	} {
		if err := os.Setenv(k, v); err != nil {
			panic(err)
		}
	}
	os.Exit(runForgeTests(m))
}

// Immutable after seeding. Tests copy their own refs, objects and index.
var forgeRepoFixture string

func runForgeTests(m *testing.M) (code int) {
	var err error
	forgeRepoFixture, err = os.MkdirTemp("", "ak-forge-fixture-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() {
		if err := os.RemoveAll(forgeRepoFixture); err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 1
		}
	}()
	if err := seedForgeRepo(forgeRepoFixture); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return testenv.WithTmux(m)
}

func seedForgeRepo(dir string) error {
	git := func(dir string, args ...string) error {
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("seed git %v: %w\n%s", args, err, out)
		}
		return nil
	}
	origin, repo := filepath.Join(dir, "origin.git"), filepath.Join(dir, "repo")
	for _, args := range [][]string{
		{"init", "-q", "--bare", "-b", "main", origin},
		{"clone", "-q", origin, repo},
	} {
		if err := git(dir, args...); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "README"), []byte("hi\n"), 0o644); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"add", "."},
		{"commit", "-qm", "init"},
		{"push", "-q", "origin", "HEAD:main"},
		{"remote", "set-head", "origin", "main"},
	} {
		if err := git(repo, args...); err != nil {
			return err
		}
	}
	return nil
}

var forgeTestSlots = make(chan struct{}, 4)

// Environment changes, supervisor restarts and wall-clock assertions stay serial.
func parallelForgeTest(t *testing.T) {
	t.Helper()
	t.Parallel()
	forgeTestSlots <- struct{}{}
	t.Cleanup(func() { <-forgeTestSlots })
}
