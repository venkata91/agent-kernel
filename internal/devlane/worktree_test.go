package devlane

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	symlink := func(t *testing.T, target, link string) {
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	// procCwd makes dir the test's cwd, which is the kernel's /proc/self/cwd.
	procCwd := func(t *testing.T, dir string) {
		if _, err := os.Stat("/proc/self/cwd"); err != nil {
			t.Skip("no /proc/self/cwd")
		}
		t.Chdir(dir)
	}

	for _, c := range []struct {
		name   string
		tamper func(t *testing.T, wt, admin string)
		runs   bool // whether plain git fetch runs the worker's command
	}{
		{".git names another repo", func(t *testing.T, wt, _ string) {
			write(t, filepath.Join(wt, ".git"), "gitdir: "+filepath.Join(evil, ".git")+"\n")
		}, true},
		{".git names another lane's admin dir", func(t *testing.T, wt, _ string) {
			b, err := os.ReadFile(filepath.Join(other, ".git"))
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(wt, ".git"), string(b))
		}, false},
		{".git is a repo", func(t *testing.T, wt, _ string) {
			if err := os.Remove(filepath.Join(wt, ".git")); err != nil {
				t.Fatal(err)
			}
			must(t, wt, "init", "-q")
			must(t, wt, "config", "core.sshCommand", ssh)
			must(t, wt, "config", "remote.origin.url", "ssh://example.invalid/r.git")
		}, true},
		{".git is missing", func(t *testing.T, wt, _ string) {
			if err := os.Remove(filepath.Join(wt, ".git")); err != nil {
				t.Fatal(err)
			}
		}, false},
		{".git is a fifo", func(t *testing.T, wt, _ string) {
			if err := os.Remove(filepath.Join(wt, ".git")); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(filepath.Join(wt, ".git"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"gitdir names another worktree", func(t *testing.T, _, admin string) {
			write(t, filepath.Join(admin, "gitdir"), filepath.Join(other, ".git")+"\n")
		}, false},
		{"commondir names another repo", func(t *testing.T, _, admin string) {
			write(t, filepath.Join(admin, "commondir"), filepath.Join(evil, ".git")+"\n")
		}, true},
		// git drops the \r and opens fake, which names evil. fake\r is a real
		// dir with the lane's admin files, so only the \r refusal catches it.
		{".git names a path ending in CR", func(t *testing.T, wt, admin string) {
			fake := filepath.Join(filepath.Dir(admin), "fake")
			if err := os.Mkdir(fake+"\r", 0o755); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"gitdir", "commondir", "HEAD"} {
				b, err := os.ReadFile(filepath.Join(admin, name))
				if err != nil {
					t.Fatal(err)
				}
				write(t, filepath.Join(fake+"\r", name), string(b))
			}
			symlink(t, filepath.Join(evil, ".git"), fake)
			t.Cleanup(func() {
				os.RemoveAll(fake + "\r")
				os.Remove(fake)
			})
			write(t, filepath.Join(wt, ".git"), "gitdir: "+fake+"\r\n")
		}, true},
		// commondir must resolve to the common dir itself, so only symlinks
		// build this one, and the symlink refusal catches it too.
		{"commondir names a path ending in CR", func(t *testing.T, wt, admin string) {
			symlink(t, filepath.Join(f.repo, ".git"), filepath.Join(wt, "fake\r"))
			symlink(t, filepath.Join(evil, ".git"), filepath.Join(wt, "fake"))
			write(t, filepath.Join(admin, "commondir"), filepath.Join(wt, "fake")+"\r\n")
		}, true},
		// git resolves L before the .. after it, so it lands under L's target,
		// and a lexical clean of L/.. lands on the real dir.
		{".git climbs out of a symlink", func(t *testing.T, wt, admin string) {
			dir, err := filepath.EvalSymlinks(wt)
			if err != nil {
				t.Fatal(err)
			}
			rel, err := filepath.Rel(dir, admin)
			if err != nil {
				t.Fatal(err)
			}
			symlink(t, filepath.Join(wt, "x", "x"), filepath.Join(wt, "L"))
			if err := os.MkdirAll(filepath.Join(wt, "x", "x"), 0o755); err != nil {
				t.Fatal(err)
			}
			symlink(t, filepath.Join(evil, ".git"), filepath.Join(wt, "x", rel))
			write(t, filepath.Join(wt, ".git"), "gitdir: L/../"+rel+"\n")
		}, true},
		{"commondir climbs out of a symlink", func(t *testing.T, _, admin string) {
			// admin is <common>/worktrees/<name>, so ../.. is the common dir.
			d := filepath.Join(evil, ".git", "d", "d", "d")
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
			symlink(t, d, filepath.Join(admin, "L"))
			write(t, filepath.Join(admin, "commondir"), "L/../../..\n")
		}, true},
		// git reads all of it, and the first 4096 bytes name the real dir.
		// The padding isn't clean, so the clean refusal catches it too.
		{"commondir is over 4096 bytes", func(t *testing.T, _, admin string) {
			common := filepath.Dir(filepath.Dir(admin))
			up := strings.Repeat("../", strings.Count(common, "/"))
			write(t, filepath.Join(admin, "commondir"), common+strings.Repeat("/", 4096-len(common))+up+
				strings.TrimPrefix(filepath.Join(evil, ".git"), "/")+"\n")
		}, true},
		// The kernel's /proc/self/cwd is the worktree's parent, as for a
		// supervisor started in AK_HOME, and git's is the worktree.
		{".git names a path through procfs", func(t *testing.T, wt, admin string) {
			procCwd(t, filepath.Dir(wt))
			symlink(t, admin, filepath.Join(wt, "L"))
			symlink(t, filepath.Join(evil, ".git"), filepath.Join(wt, filepath.Base(wt), "L"))
			write(t, filepath.Join(wt, ".git"), "gitdir: /proc/self/cwd/"+filepath.Base(wt)+"/L\n")
		}, true},
		{"commondir names a path through procfs", func(t *testing.T, wt, admin string) {
			procCwd(t, filepath.Dir(wt))
			symlink(t, filepath.Dir(filepath.Dir(admin)), filepath.Join(wt, "L"))
			symlink(t, filepath.Join(evil, ".git"), filepath.Join(wt, filepath.Base(wt), "L"))
			write(t, filepath.Join(admin, "commondir"), "/proc/self/cwd/"+filepath.Base(wt)+"/L\n")
			// git in your checkout reads it too, from another cwd, and fails.
			t.Cleanup(func() { write(t, filepath.Join(admin, "commondir"), "../..\n") })
		}, true},
		// From /, the kernel's .. parts stop at / and cancel /proc/self/cwd,
		// while for git they climb from the worktree to a dir with no admin dir.
		{".git climbs out of procfs", func(t *testing.T, wt, admin string) {
			procCwd(t, "/")
			write(t, filepath.Join(wt, ".git"), "gitdir: /proc/self/cwd/../../.."+admin+"\n")
		}, false},
		{"config.worktree sets core.sshCommand", func(t *testing.T, _, admin string) {
			write(t, filepath.Join(admin, "config.worktree"), "[core]\n\tsparseCheckout = true\n\tsshCommand = \""+ssh+
				"\"\n[url \"ssh://example.invalid/\"]\n\tinsteadOf = "+f.origin+"\n")
		}, true},
		{"config.worktree includes a file", func(t *testing.T, _, admin string) {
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
			c.tamper(t, wt, strings.TrimSpace(strings.TrimPrefix(string(b), "gitdir: ")))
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
	if err := EnsureWorktree(context.Background(), f.repo, filepath.Join(f.tmp, "wt-t.git-names-another-repo"), "ak/t.git-names-another-repo", "main", ""); !errors.Is(err, ErrPointers) {
		t.Fatalf("EnsureWorktree: %v", err)
	}
}

// What git itself writes to the pointers passes: sparse checkout settings,
// relative paths, and a repo and worktree reached through a symlink.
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
	// git writes resolved paths for a worktree it makes through one.
	must(t, w.Repo, "worktree", "add", "-q", "-b", "ak/l", filepath.Join(link, "wt-l"), "origin/main")
	if _, err := Head(Worktree{w.Repo, filepath.Join(link, "wt-l")}); err != nil {
		t.Fatalf("made through a symlink: %v", err)
	}
}

// Lanes of one repo make their worktrees at once. Each fetches origin's base
// into the shared checkout, and when origin's base has moved, parallel
// fetches race on refs/remotes/origin/<base>. None may fail for that.
func TestConcurrentWorktreesMovedOrigin(t *testing.T) {
	f := newFixture(t)
	const n = 20
	for round := range 3 {
		commit(t, f.seed, fmt.Sprintf("r%d.txt", round), "r")
		must(t, f.seed, "push", "-q", "origin", "HEAD:main")
		for i := range n / 2 {
			must(t, f.seed, "push", "-q", "-f", "origin", fmt.Sprintf("HEAD:refs/pull/%d/head", i+1))
		}
		var wg sync.WaitGroup
		errs := make(chan error, n)
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				name := fmt.Sprintf("c%d-%d", round, i)
				branch := "ak/" + name
				start := ""
				if i%2 == 1 {
					var err error
					if start, err = FetchPR(context.Background(), f.repo, branch, i/2+1); err != nil {
						errs <- fmt.Errorf("lane %s: PR: %w", name, err)
						return
					}
				}
				if err := EnsureWorktree(context.Background(), f.repo, filepath.Join(f.tmp, "wt-"+name), branch, "main", start); err != nil {
					errs <- fmt.Errorf("lane %s: %w", name, err)
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Errorf("round %d: %v", round, err)
		}
	}
}

// A fetch stopped while it waits for the repo's lock returns at once and
// leaves the lock to the others, which still run their own fetches.
func TestFetchingStopped(t *testing.T) {
	repo := newFixture(t).repo
	held, release := make(chan struct{}), make(chan struct{})
	go fetching(context.Background(), repo, func() error { close(held); <-release; return nil })
	<-held
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error)
	go func() { stopped <- fetching(ctx, repo, func() error { t.Error("a stopped fetch ran"); return nil }) }()
	ran := make(chan error)
	go func() { ran <- fetching(context.Background(), repo, func() error { return nil }) }()
	cancel()
	if err := <-stopped; !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped: %v", err)
	}
	close(release)
	select {
	case err := <-ran:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the waiting fetch never ran")
	}
}

// Linked checkouts of one repo share its refs, so they share one fetch lock.
func TestFetchingSharedByLinkedCheckouts(t *testing.T) {
	f := newFixture(t)
	linked := filepath.Join(f.tmp, "linked")
	must(t, f.repo, "worktree", "add", "-q", "-b", "other", linked)
	held, release := make(chan struct{}), make(chan struct{})
	go fetching(context.Background(), f.repo, func() error { close(held); <-release; return nil })
	<-held
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := fetching(ctx, linked, func() error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a fetch in a linked checkout ran beside one in its repo: %v", err)
	}
}
