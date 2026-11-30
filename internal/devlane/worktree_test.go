package devlane

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A worker can rewrite its worktree's .git file, the gitdir and commondir
// files in its admin dir, and config.worktree, to give the kernel's git calls
// a config that runs its code. The kernel then runs no git there.
func TestPointersChecked(t *testing.T) {
	f := newFixture(t)
	log := filepath.Join(f.tmp, "ran")
	ssh := "sh -c 'echo ran >> " + log + "; exit 1'"
	// A repo whose config runs the worker's command on fetch.
	evil := filepath.Join(f.tmp, "evil")
	must(t, f.tmp, "init", "-q", evil)
	must(t, evil, "config", "core.sshCommand", ssh)
	must(t, evil, "config", "remote.origin.url", "ssh://example.invalid/r.git")
	included := filepath.Join(f.tmp, "included")
	// Quoted, since ; starts a comment in a config file.
	write(t, included, "[core]\n\tsshCommand = \""+ssh+"\"\n[url \"ssh://example.invalid/\"]\n\tinsteadOf = "+f.origin+"\n")
	must(t, f.repo, "config", "extensions.worktreeConfig", "true")
	other := f.worktree(t, "q")
	symlink := func(target, link string) {
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}

	for _, c := range []struct {
		name   string
		tamper func(wt, admin string)
		runs   bool // whether plain git fetch runs the worker's command
	}{
		{".git names another repo", func(wt, _ string) {
			write(t, filepath.Join(wt, ".git"), "gitdir: "+filepath.Join(evil, ".git")+"\n")
		}, true},
		{".git names another lane's admin dir", func(wt, _ string) {
			b, err := os.ReadFile(filepath.Join(other, ".git"))
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(wt, ".git"), string(b))
		}, false},
		{".git is a repo", func(wt, _ string) {
			if err := os.Remove(filepath.Join(wt, ".git")); err != nil {
				t.Fatal(err)
			}
			must(t, wt, "init", "-q")
			must(t, wt, "config", "core.sshCommand", ssh)
			must(t, wt, "config", "remote.origin.url", "ssh://example.invalid/r.git")
		}, true},
		{".git is missing", func(wt, _ string) {
			if err := os.Remove(filepath.Join(wt, ".git")); err != nil {
				t.Fatal(err)
			}
		}, false},
		{".git is a fifo", func(wt, _ string) {
			if err := os.Remove(filepath.Join(wt, ".git")); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(filepath.Join(wt, ".git"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"gitdir names another worktree", func(_, admin string) {
			write(t, filepath.Join(admin, "gitdir"), filepath.Join(other, ".git")+"\n")
		}, false},
		{"commondir names another repo", func(_, admin string) {
			write(t, filepath.Join(admin, "commondir"), filepath.Join(evil, ".git")+"\n")
		}, true},
		// git drops the \r and opens fake, which names evil. The same line
		// read with the \r names the real dir.
		{".git names a path ending in CR", func(wt, admin string) {
			symlink(admin, filepath.Join(wt, "fake\r"))
			symlink(filepath.Join(evil, ".git"), filepath.Join(wt, "fake"))
			write(t, filepath.Join(wt, ".git"), "gitdir: "+filepath.Join(wt, "fake")+"\r\n")
		}, true},
		{"commondir names a path ending in CR", func(wt, admin string) {
			symlink(filepath.Join(f.repo, ".git"), filepath.Join(wt, "fake\r"))
			symlink(filepath.Join(evil, ".git"), filepath.Join(wt, "fake"))
			write(t, filepath.Join(admin, "commondir"), filepath.Join(wt, "fake")+"\r\n")
		}, true},
		// git resolves L before the .. after it, so it lands under L's target,
		// and a lexical clean of L/.. lands on the real dir.
		{".git climbs out of a symlink", func(wt, admin string) {
			dir, err := filepath.EvalSymlinks(wt)
			if err != nil {
				t.Fatal(err)
			}
			rel, err := filepath.Rel(dir, admin)
			if err != nil {
				t.Fatal(err)
			}
			symlink(filepath.Join(wt, "x", "x"), filepath.Join(wt, "L"))
			if err := os.MkdirAll(filepath.Join(wt, "x", "x"), 0o755); err != nil {
				t.Fatal(err)
			}
			symlink(filepath.Join(evil, ".git"), filepath.Join(wt, "x", rel))
			write(t, filepath.Join(wt, ".git"), "gitdir: L/../"+rel+"\n")
		}, true},
		{"commondir climbs out of a symlink", func(_, admin string) {
			// admin is <common>/worktrees/<name>, so ../.. is the common dir.
			d := filepath.Join(evil, ".git", "d", "d", "d")
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
			symlink(d, filepath.Join(admin, "L"))
			write(t, filepath.Join(admin, "commondir"), "L/../../..\n")
		}, true},
		{"config.worktree sets core.sshCommand", func(_, admin string) {
			write(t, filepath.Join(admin, "config.worktree"), "[core]\n\tsparseCheckout = true\n\tsshCommand = \""+ssh+
				"\"\n[url \"ssh://example.invalid/\"]\n\tinsteadOf = "+f.origin+"\n")
		}, true},
		{"config.worktree includes a file", func(_, admin string) {
			write(t, filepath.Join(admin, "config.worktree"), "[include]\n\tpath = "+included+"\n")
		}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			name := "t" + strings.ReplaceAll(c.name, " ", "-")
			wt := f.worktree(t, name)
			b, err := os.ReadFile(filepath.Join(wt, ".git"))
			if err != nil {
				t.Fatal(err)
			}
			c.tamper(wt, strings.TrimSpace(strings.TrimPrefix(string(b), "gitdir: ")))
			os.Remove(log)
			if c.runs {
				// The tamper works: plain git fetch runs the command.
				gitOK(wt, "fetch", "-q", "origin")
				if _, err := os.Stat(log); err != nil {
					t.Fatalf("plain git didn't run the worker's command: %v", err)
				}
				os.Remove(log)
			}
			done := make(chan error, 1)
			go func() {
				_, err := f.wt(wt).git("fetch", "-q", "origin")
				done <- err
			}()
			select {
			case err := <-done:
				if !errors.Is(err, ErrPointers) {
					t.Fatalf("fetch: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("blocked")
			}
			if _, err := os.Stat(log); err == nil {
				t.Fatal("the kernel's fetch ran the worker's command")
			}
			if _, err := Dirty(f.wt(wt)); !errors.Is(err, ErrPointers) {
				t.Fatalf("Dirty: %v", err)
			}
		})
	}
	if err := EnsureWorktree(f.repo, filepath.Join(f.tmp, "wt-t.git-names-another-repo"), "ak/t.git-names-another-repo", "main", ""); !errors.Is(err, ErrPointers) {
		t.Fatalf("EnsureWorktree: %v", err)
	}
}

// What git itself writes to the pointers passes: sparse checkout settings,
// relative paths, and paths through a symlink.
func TestPointersAllowed(t *testing.T) {
	f := newFixture(t)
	wt := f.worktree(t, "s")
	must(t, wt, "sparse-checkout", "set", "--sparse-index")
	if _, err := Dirty(f.wt(wt)); err != nil {
		t.Fatalf("sparse checkout: %v", err)
	}

	rel := filepath.Join(f.tmp, "wt-r")
	must(t, f.repo, "-c", "worktree.useRelativePaths=true", "worktree", "add", "-q", "-b", "ak/r", rel, "origin/main")
	if b, _ := os.ReadFile(filepath.Join(rel, ".git")); !strings.HasPrefix(string(b), "gitdir: ../") {
		t.Logf("this git wrote %q", b)
	} else if _, err := Head(f.wt(rel)); err != nil {
		t.Fatalf("relative paths: %v", err)
	}

	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(f.tmp, link); err != nil {
		t.Fatal(err)
	}
	w := Worktree{filepath.Join(link, "repo"), filepath.Join(link, "wt-s")}
	if _, err := Head(w); err != nil {
		t.Fatalf("through a symlink: %v", err)
	}
}
