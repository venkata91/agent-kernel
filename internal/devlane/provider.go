package devlane

import (
	"context"

	"github.com/venkata91/agent-kernel/internal/store"
)

// WorktreeProvider hands a lane the directory it works in and takes it back.
// The kernel keeps all branch work in its own git: a provider only makes,
// adopts and gives back directories. See docs/design/toolchain-composition.md,
// section 4.
type WorktreeProvider interface {
	// Name is what a lane row records as the provider that holds its lease.
	Name() string
	// Acquire makes the lane's worktree on its branch. It must adopt what an
	// earlier call for the same lane left behind, since the supervisor can
	// die after the directory is made and before the launch is saved. It
	// stops when ctx ends and leaves no half-made directory.
	Acquire(ctx context.Context, req Acquire) (Lease, error)
	// Release gives the lane's directory back and deletes its branch. The
	// caller runs every cleanup guard first. Only a discard, or dropping a
	// review lane, sets force, which skips the guards and drops uncommitted
	// and unlanded work. A provider must touch nothing it no longer holds,
	// so a release replayed after a crash can't wipe a directory that went
	// to someone else. Callers pass a ctx with no deadline today, so a
	// provider that can hang must bring its own.
	Release(ctx context.Context, l Lease, force bool) error
}

// Acquire is what a lane asks a WorktreeProvider for.
type Acquire struct {
	Lane   string // the lane's ID, which a pooled provider names as the lease holder
	Repo   string // the user's checkout
	Dir    string // where the git provider makes the worktree
	Branch string // the lane's branch, made if it doesn't exist
	Base   string // the branch's start is origin/<Base> after a fetch
	Start  string // a commit to start the branch at instead, as a review lane's
	// Step, if set, is called as each slow step starts, and the func it
	// returns as that step ends. The supervisor logs both.
	Step Step
}

// Step reports a slow step of Acquire: name starts now, and done(err) is
// called when it ends.
type Step func(name string) (done func(err error))

// Run runs f as step name, reporting it to s if s is set.
func (s Step) Run(name string, f func() error) error {
	if s == nil {
		return f()
	}
	done := s(name)
	err := f()
	done(err)
	return err
}

// Lease is the directory a provider gave a lane. The git provider fills
// Provider, Repo, Dir and Branch. A pooled provider also fills ID and
// Holder, which the lane row keeps so Release returns only that slot.
type Lease struct {
	Provider          string
	Repo, Dir, Branch string
	ID, Holder        string
}

// ProviderGit is the git provider's name: git worktree add in the user's
// checkout. Every lane uses it today.
const ProviderGit = "git"

// ProviderFor is the provider that holds l's worktree.
func ProviderFor(*store.Lane) WorktreeProvider { return gitProvider{} }

// LeaseOf is the lease l holds, as its row records it.
func LeaseOf(l *store.Lane) Lease {
	return Lease{Provider: ProviderGit, Repo: l.Repo, Dir: l.Worktree, Branch: l.Branch}
}

// gitProvider makes each lane a worktree of the user's checkout with git
// worktree add, and removes it with git worktree remove.
type gitProvider struct{}

func (gitProvider) Name() string { return ProviderGit }

func (gitProvider) Acquire(ctx context.Context, r Acquire) (Lease, error) {
	if err := ensureWorktree(ctx, r.Repo, r.Dir, r.Branch, r.Base, r.Start, r.Step); err != nil {
		return Lease{}, err
	}
	return Lease{Provider: ProviderGit, Repo: r.Repo, Dir: r.Dir, Branch: r.Branch}, nil
}

// Release removes the worktree and its branch. The worktree is the lane's
// own path, so a replayed release finds it gone, or finds the lane's own.
func (gitProvider) Release(_ context.Context, l Lease, force bool) error {
	return RemoveWorktree(l.Repo, l.Dir, l.Branch, force)
}
