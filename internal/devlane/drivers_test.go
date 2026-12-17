package devlane

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/gitenv"
)

// The user's filter and merge drivers run in the lane worktree, so they can
// load code the worker committed there, as nbstripout's `python -m` and
// npm-merge-driver's npx do (#166). Kernel calls run none of them.
func TestDriversRunNothing(t *testing.T) {
	if !gitenv.MergeTreeWriteTree() {
		t.Skip("the landed check's merge-tree needs git 2.38 or later")
	}
	f := newFixture(t)
	log := filepath.Join(f.tmp, "ran")
	// Each driver runs a script by a path relative to the worktree.
	for k, v := range map[string]string{
		"filter.nb.clean":     "sh nbstripout.sh",
		"filter.nb.smudge":    "sh nbstripout.sh",
		"filter.nb.required":  "true",
		"filter.proc.process": "sh proc.sh",
		"merge.npm.driver":    "sh npm-merge-driver.sh %A %O %B",
	} {
		must(t, f.repo, "config", k, v)
	}
	wt := f.worktree(t, "d")
	for name, body := range map[string]string{
		"nbstripout.sh":       "echo nbstripout >> '" + log + "'; cat\n",
		"proc.sh":             "echo proc >> '" + log + "'; exit 1\n",
		"npm-merge-driver.sh": "echo npm-merge-driver >> '" + log + "'\n",
		".gitattributes":      "*.ipynb filter=nb\n*.p filter=proc\npackage-lock.json merge=npm\n",
		"x.ipynb":             "notebook\n",
		"y.p":                 "processed\n",
		"package-lock.json":   "1\n2\n3\n",
	} {
		write(t, filepath.Join(wt, name), body)
	}
	must(t, wt, "add", ".")
	must(t, wt, "commit", "-qm", "plant")
	must(t, wt, "push", "-q", "origin", "HEAD:main")
	head := commit(t, wt, "package-lock.json", "1\n2\n3y\n")
	must(t, f.seed, "pull", "-q", "origin", "main")
	commit(t, f.seed, "package-lock.json", "1x\n2\n3\n")
	must(t, f.seed, "push", "-q", "origin", "HEAD:main")
	// A new mtime makes status read the files through their filters.
	later := time.Now().Add(time.Hour)
	for _, name := range []string{"x.ipynb", "y.p"} {
		if err := os.Chtimes(filepath.Join(wt, name), later, later); err != nil {
			t.Fatal(err)
		}
	}

	ran := func(step string) {
		t.Helper()
		if b, err := os.ReadFile(log); !os.IsNotExist(err) {
			t.Fatalf("%s ran drivers:\n%s", step, b)
		}
	}
	if out, err := Dirty(f.wt(wt)); err != nil || out != "" {
		t.Fatalf("Dirty: %q %v", out, err)
	}
	ran("Dirty")
	// merge-file merges both lines, which origin/main lacks. A driver that
	// kept origin's side would make it look landed.
	if l, err := CheckLanded(t.Context(), f.wt(wt), "origin", "main", "ak/d", DeliverPR, nil); err != nil || l.Landed {
		t.Fatalf("CheckLanded: %+v %v", l, err)
	}
	ran("CheckLanded")
	review := filepath.Join(f.tmp, "review")
	if err := EnsureWorktree(context.Background(), f.repo, review, "ak/d-review", "main", head); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(review, "y.p")); string(b) != "processed\n" {
		t.Fatalf("review lane y.p %q", b)
	}
	ran("EnsureWorktree")
	write(t, filepath.Join(wt, "x.ipynb"), "edited\n")
	if _, err := ResetTo(f.wt(wt), head); err != nil {
		t.Fatal(err)
	}
	ran("ResetTo")
}

// git-lfs filters still apply, so a lane gets its LFS files, not pointers.
func TestLFSFilterStays(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("no git-lfs")
	}
	f := newFixture(t)
	must(t, f.repo, "lfs", "install", "--local", "--skip-repo") // hooks would go to safeFlags' /dev/null
	wt := f.worktree(t, "l")
	write(t, filepath.Join(wt, ".gitattributes"), "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	write(t, filepath.Join(wt, "a.bin"), "large\n")
	must(t, wt, "add", ".")
	must(t, wt, "commit", "-qm", "lfs")
	if blob := must(t, wt, "cat-file", "-p", "HEAD:a.bin"); !strings.HasPrefix(blob, "version https://git-lfs") {
		t.Fatalf("committed %q, not a pointer", blob)
	}
	review := filepath.Join(f.tmp, "review")
	if err := EnsureWorktree(context.Background(), f.repo, review, "ak/l-review", "main", must(t, wt, "rev-parse", "HEAD")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(review, "a.bin")); string(b) != "large\n" {
		t.Fatalf("review lane a.bin %q", b)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(review, "a.bin"), later, later); err != nil {
		t.Fatal(err)
	}
	if out, err := Dirty(f.wt(review)); err != nil || out != "" {
		t.Fatalf("Dirty: %q %v", out, err)
	}
}

// Git finds git-lfs through PATH from the lane worktree, so "." or an empty
// entry would run a git-lfs the worker committed there (R21).
func TestPlantedGitLFSDoesNotRun(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("no git-lfs")
	}
	f := newFixture(t)
	must(t, f.repo, "lfs", "install", "--local", "--skip-repo")
	wt := f.worktree(t, "p")
	log := filepath.Join(f.tmp, "ran")
	write(t, filepath.Join(wt, ".gitattributes"), "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	write(t, filepath.Join(wt, "a.bin"), "large\n")
	write(t, filepath.Join(wt, "git-lfs"), "#!/bin/sh\necho git-lfs \"$@\" >> '"+log+"'\nexit 1\n")
	if err := os.Chmod(filepath.Join(wt, "git-lfs"), 0o755); err != nil {
		t.Fatal(err)
	}
	must(t, wt, "add", ".")
	must(t, wt, "commit", "-qm", "plant")
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(wt, "a.bin"), later, later); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{".", ""} {
		t.Setenv("PATH", path+string(os.PathListSeparator)+os.Getenv("PATH"))
		if out, err := Dirty(f.wt(wt)); err != nil || out != "" {
			t.Fatalf("Dirty with %q in PATH: %q %v", path, out, err)
		}
		if b, err := os.ReadFile(log); !os.IsNotExist(err) {
			t.Fatalf("with %q in PATH the worker's git-lfs ran:\n%s", path, b)
		}
	}
}

// A filter value that starts with git-lfs but runs something else after it
// is turned off like any other filter, so the worker's script doesn't run.
func TestLFSFilterWholeValue(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("no git-lfs")
	}
	f := newFixture(t)
	must(t, f.repo, "lfs", "install", "--local", "--skip-repo")
	wt := f.worktree(t, "w")
	log := filepath.Join(f.tmp, "ran")
	write(t, filepath.Join(wt, ".gitattributes"), "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	write(t, filepath.Join(wt, "a.bin"), "large\n")
	write(t, filepath.Join(wt, "planted.sh"), "echo ran >> '"+log+"'\n")
	must(t, wt, "add", ".")
	must(t, wt, "commit", "-qm", "plant")
	must(t, f.repo, "config", "--unset", "filter.lfs.process")
	must(t, f.repo, "config", "filter.lfs.clean", "git-lfs clean -- %f; sh planted.sh")
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(wt, "a.bin"), later, later); err != nil {
		t.Fatal(err)
	}
	if _, err := Dirty(f.wt(wt)); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(log); !os.IsNotExist(err) {
		t.Fatalf("the worker's script ran:\n%s", b)
	}
	// Plain git runs it, so the test plants what it means to.
	exec.Command("git", "-C", wt, "status", "--porcelain").Run()
	if _, err := os.Stat(log); err != nil {
		t.Fatalf("plain git didn't run the clean filter: %v", err)
	}
}

// The values git lfs install writes, --skip-smudge's included, keep the
// filter on.
func TestLFSInstallValuesStay(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("no git-lfs")
	}
	f := newFixture(t)
	for _, skip := range []string{"", "--skip-smudge"} {
		args := []string{"lfs", "install", "--local", "--skip-repo", "--force"}
		if skip != "" {
			args = append(args, skip)
		}
		must(t, f.repo, args...)
		if pairs, lfs := configOff(context.Background(), f.repo); pairs != nil || !lfs {
			t.Errorf("install %s: configOff %q, %v", skip, pairs, lfs)
		}
	}
}
