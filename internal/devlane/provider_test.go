package devlane

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The git provider makes the worktree, reports its slow steps, adopts the
// worktree a crashed launch left, and releases it with its branch.
func TestGitProvider(t *testing.T) {
	f := newFixture(t)
	p := ProviderFor(nil)
	if p.Name() != ProviderGit {
		t.Fatalf("provider %q", p.Name())
	}
	var steps []string
	req := Acquire{Lane: "g", Repo: f.repo, Dir: filepath.Join(f.tmp, "wt-g"), Branch: "ak/g", Base: "main",
		Step: func(name string) func(error) {
			steps = append(steps, name)
			return func(err error) {
				if err != nil {
					t.Errorf("step %s: %v", name, err)
				}
			}
		}}
	lease, err := p.Acquire(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Lease{Provider: ProviderGit, Repo: f.repo, Dir: req.Dir, Branch: "ak/g"}); lease != want {
		t.Fatalf("lease %+v, want %+v", lease, want)
	}
	if want := []string{"fetch origin main", "worktree add"}; !slices.Equal(steps, want) {
		t.Fatalf("steps %q, want %q", steps, want)
	}
	// A second Acquire, as after a crash, adopts the worktree without git
	// work to time.
	steps = nil
	if again, err := p.Acquire(context.Background(), req); err != nil || again != lease {
		t.Fatalf("adopt: %+v, %v", again, err)
	}
	if len(steps) != 0 {
		t.Fatalf("adopt ran steps %q", steps)
	}
	if err := p.Release(context.Background(), lease, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(req.Dir); !os.IsNotExist(err) {
		t.Fatalf("worktree left: %v", err)
	}
	if gitOK(f.repo, "show-ref", "--verify", "--quiet", "refs/heads/ak/g") {
		t.Fatal("branch left")
	}
	// A replayed release finds nothing to do.
	if err := p.Release(context.Background(), lease, false); err != nil {
		t.Fatal(err)
	}
}

// An LFS download is its own step, so it isn't counted as checkout time.
func TestGitProviderLFSStep(t *testing.T) {
	f := lfsFixture(t)
	var steps []string
	req := Acquire{Lane: "s", Repo: f.repo, Dir: filepath.Join(f.tmp, "wt-s"), Branch: "ak/s", Base: "main",
		Step: func(name string) func(error) {
			steps = append(steps, name)
			return func(error) {}
		}}
	if _, err := ProviderFor(nil).Acquire(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if want := []string{"fetch origin main", "lfs fetch", "worktree add"}; !slices.Equal(steps, want) {
		t.Fatalf("steps %q, want %q", steps, want)
	}
}
