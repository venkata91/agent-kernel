package devlane

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// lfsFixture is a fixture whose origin's main has a.bin in LFS, and whose
// repo has git lfs installed, as a user would, but not a.bin's object.
func lfsFixture(t *testing.T) *fixture {
	t.Helper()
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("git-lfs not installed")
	}
	f := newFixture(t)
	// Plain git, so the hooks go in and run, as they do for a user.
	plain := func(dir string, args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v %s", strings.Join(args, " "), err, out)
		}
	}
	plain(f.seed, "lfs", "install", "--local")
	plain(f.repo, "lfs", "install", "--local")
	plain(f.seed, "lfs", "track", "*.bin")
	write(t, filepath.Join(f.seed, "a.bin"), "large\n")
	plain(f.seed, "add", ".")
	plain(f.seed, "commit", "-qm", "lfs")
	plain(f.seed, "push", "-q", "origin", "HEAD:main")
	return f
}

// plant has the worker point every LFS URL in wt's .lfsconfig at a server,
// and counts the requests it gets.
func plant(t *testing.T, wt string) *atomic.Int32 {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "planted", http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	write(t, filepath.Join(wt, ".lfsconfig"), "[lfs]\n\turl = "+srv.URL+"/lfs\n\tpushurl = "+srv.URL+
		"/lfs\n[remote \"origin\"]\n\tlfsurl = "+srv.URL+"/lfs\n")
	return &hits
}

// hasObject reports whether gitDir's LFS store has content's object.
func hasObject(gitDir, content string) bool {
	oid := fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
	_, err := os.Stat(filepath.Join(gitDir, "lfs", "objects", oid[:2], oid[2:4], oid))
	return err == nil
}

func dropObjects(t *testing.T, f *fixture) {
	if err := os.RemoveAll(filepath.Join(f.repo, ".git", "lfs", "objects")); err != nil {
		t.Fatal(err)
	}
}

func wantFile(t *testing.T, path, want string) {
	t.Helper()
	if b, _ := os.ReadFile(path); string(b) != want {
		t.Fatalf("%s is %q, want %q", path, b, want)
	}
}

// The kernel downloads a lane's LFS objects and uploads its new ones from your
// checkout, under your config, so URLs in a worker's .lfsconfig get nothing.
func TestLFSFromCheckout(t *testing.T) {
	f := lfsFixture(t)
	wt := f.worktree(t, "l")
	wantFile(t, filepath.Join(wt, "a.bin"), "large\n")
	hits := plant(t, wt)
	write(t, filepath.Join(wt, "b.bin"), "the worker's\n")
	must(t, wt, "add", ".")
	must(t, wt, "commit", "-qm", "plant")
	head := must(t, wt, "rev-parse", "HEAD")

	if err := push(t.Context(), f.wt(wt), f.origin, "ak/l", head, ""); err != nil {
		t.Fatal(err)
	}
	if !hasObject(f.origin, "the worker's\n") {
		t.Fatal("b.bin's object is not on origin")
	}

	dropObjects(t, f)
	review := filepath.Join(f.tmp, "review")
	if err := EnsureWorktree(context.Background(), f.repo, review, "ak/l-review", "main", head); err != nil {
		t.Fatal(err)
	}
	wantFile(t, filepath.Join(review, "a.bin"), "large\n")
	wantFile(t, filepath.Join(review, "b.bin"), "the worker's\n")

	dropObjects(t, f)
	write(t, filepath.Join(wt, "a.bin"), "changed\n")
	if err := os.Remove(filepath.Join(wt, "b.bin")); err != nil {
		t.Fatal(err)
	}
	if _, err := ResetTo(f.wt(wt), head); err != nil {
		t.Fatal(err)
	}
	wantFile(t, filepath.Join(wt, "a.bin"), "large\n")
	wantFile(t, filepath.Join(wt, "b.bin"), "the worker's\n")

	if n := hits.Load(); n != 0 {
		t.Fatalf("%d requests to the worker's .lfsconfig URLs", n)
	}
}

// In a lane worktree, git-lfs only reads local objects: a missing one fails
// the kernel's call, without a request to origin or to the worker's URLs.
func TestLFSMissingObject(t *testing.T) {
	f := lfsFixture(t)
	wt := f.worktree(t, "m")
	hits := plant(t, wt)
	write(t, filepath.Join(wt, "b.bin"), "never pushed\n")
	must(t, wt, "add", ".")
	must(t, wt, "commit", "-qm", "plant")
	head := must(t, wt, "rev-parse", "HEAD")
	// Else git status's clean filter stores b.bin's object again.
	if err := os.Remove(filepath.Join(wt, "b.bin")); err != nil {
		t.Fatal(err)
	}
	dropObjects(t, f)
	write(t, filepath.Join(wt, "a.bin"), "changed\n")

	// The call ResetTo makes after its fetch from your checkout.
	if _, err := f.wt(wt).git("reset", "--hard", head); err == nil {
		t.Fatal("reset checked out objects the store doesn't have")
	}
	if hasObject(filepath.Join(f.repo, ".git"), "large\n") {
		t.Fatal("the lane's git-lfs downloaded a.bin from origin")
	}
	write(t, filepath.Join(wt, "a.bin"), "changed\n")
	if _, err := ResetTo(f.wt(wt), head); err == nil || !strings.Contains(err.Error(), "lfs fetch") {
		t.Fatalf("ResetTo with b.bin on no server: %v", err)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("%d requests to the worker's .lfsconfig URLs", n)
	}
}

// With an ssh origin, the kernel's LFS downloads log in over ssh as yours do,
// and your config stays as it was.
func TestLFSSSHOrigin(t *testing.T) {
	f := lfsFixture(t)
	wt := f.worktree(t, "s")
	head := must(t, wt, "rev-parse", "HEAD")
	must(t, f.repo, "remote", "set-url", "origin", "git@example.invalid:u/r.git")
	config := filepath.Join(f.repo, ".git", "config")
	before, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(f.tmp, "ssh.log")
	ssh := filepath.Join(f.tmp, "ssh")
	write(t, ssh, "#!/bin/sh\necho \"$@\" >> '"+log+"'\nexit 1\n")
	if err := os.Chmod(ssh, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSH_COMMAND", ssh)

	review := filepath.Join(f.tmp, "review")
	if err := EnsureWorktree(context.Background(), f.repo, review, "ak/s-review", "main", head); err != nil {
		t.Fatal(err)
	}
	wantFile(t, filepath.Join(review, "a.bin"), "large\n")

	dropObjects(t, f)
	if err := EnsureWorktree(context.Background(), f.repo, filepath.Join(f.tmp, "review2"), "ak/s-review2", "main", head); err == nil {
		t.Fatal("checked out a.bin with its object on no reachable server")
	}
	if b, _ := os.ReadFile(log); !strings.Contains(string(b), "git@example.invalid git-lfs-") {
		t.Fatalf("no LFS login over ssh:\n%s", b)
	}
	if after, _ := os.ReadFile(config); string(after) != string(before) {
		t.Fatalf("your config changed:\n%s\nto:\n%s", before, after)
	}
	if env := must(t, f.repo, "lfs", "env"); !strings.Contains(env, "SSH=git@example.invalid:u/r.git") {
		t.Fatalf("git lfs env:\n%s", env)
	}
}
