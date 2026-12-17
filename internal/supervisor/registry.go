package supervisor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/memory"
	"github.com/venkata91/agent-kernel/internal/proc"
	"github.com/venkata91/agent-kernel/internal/store"
)

// ApplyRegistry resolves c.Repo when it names a registered repo or a path in
// one, makes any other path absolute, and applies the registry's base and enforced delivery to c.
// A registered name wins over a directory of the same name.
func ApplyRegistry(q store.Q, c *Command) error {
	repo := strings.TrimSpace(c.Repo)
	var at string
	if store.ValidRepoName(repo) {
		r, err := store.GetRepo(q, repo)
		if errors.Is(err, store.ErrNotFound) {
			if fi, serr := os.Stat(repo); serr != nil || !fi.IsDir() {
				return fmt.Errorf("no repo named %s, and no directory %s here; list_repos shows the registered names",
					repo, repo)
			}
		} else if err != nil {
			return err
		} else {
			at, c.Repo = r.Path, r.Path
		}
	}
	if at == "" {
		abs, err := filepath.Abs(repo)
		if err != nil {
			return err
		}
		c.Repo = abs
		if at, err = devlane.RepoRoot(abs); err != nil {
			return nil // left for the submit's own checks to report
		}
	}
	of, err := store.ResolveRepo(q, at)
	if err != nil {
		return err
	}
	if err := laneWorktreeAccount(of, at); err != nil {
		return err
	}
	r := of.Repo
	if r == nil {
		return nil
	}
	// As for a name: a subdirectory or a symlinked path queues the
	// registered path, which leader_account matches.
	c.Repo = r.Path
	if c.Base == "" {
		c.Base = r.Base
	}
	rc, err := devlane.ParseRepoConfig(r)
	if err != nil {
		return err
	}
	c.Harness = firstOf(c.Harness, rc.Harness)
	c.Model = firstOf(c.Model, rc.Model)
	if r.Delivery == "" {
		return nil
	}
	if kind, err := lane.ParseKind(c.Kind); err != nil || kind != lane.KindDev {
		return nil
	}
	if c.Delivery == "" {
		c.Delivery = r.Delivery
	} else if c.Delivery != r.Delivery {
		return fmt.Errorf("repo %s takes delivery %s only, not %s; drop delivery, or change the repo's with add_repo",
			r.Name, r.Delivery, c.Delivery)
	}
	return nil
}

// laneWorktreeAccount refuses a submit in dir, a lane's worktree, when its
// lane's repo, or a registration of the worktree itself, has an account: the
// new lane would run its git and gh calls split between the account and gh's
// own.
func laneWorktreeAccount(of store.RepoOf, dir string) error {
	if of.LaneRepo == "" {
		return nil
	}
	for _, r := range []*store.Repo{of.Lane, of.Repo} {
		if r == nil {
			continue
		}
		if r.Account != "" {
			return fmt.Errorf("%s is a lane's worktree of %s, and repo %s has github account %s; submit to the "+
				"lane's repo instead", dir, of.LaneRepo, r.Name, r.Account)
		}
	}
	return nil
}

// RepoDir returns the checkout a submit's repo names: a registered repo's
// path, or repo as given. ParsePR needs it before Submit resolves the name.
func RepoDir(q store.Q, repo string) string {
	if name := strings.TrimSpace(repo); store.ValidRepoName(name) {
		if r, err := store.GetRepo(q, name); err == nil {
			return r.Path
		}
	}
	return repo
}

// CheckAccount refuses a submit that pushes to its repo's origin, a dev lane
// delivered by pr or push, or a report on a PR, when the repo's account has
// no gh login or can't push to it: the kernel pushes, and opens and follows
// the PR, as that account. gh is the gh binary, "gh" if "". A repo with no
// account is not checked.
func CheckAccount(q store.Q, gh string, c Command) error {
	if err := ApplyRegistry(q, &c); err != nil {
		return err
	}
	k, d, err := KindDelivery(c.Kind, c.Delivery)
	if err != nil {
		return err
	}
	if !(k == lane.KindDev && (d == devlane.DeliverPR || d == devlane.DeliverPush) || k == lane.KindReport && c.PR > 0) {
		return nil
	}
	// c.Repo is absolute now, as the submit queues it.
	root, rootErr := devlane.RepoRoot(c.Repo)
	if rootErr != nil {
		root = c.Repo
	}
	of, err := store.ResolveRepo(q, root)
	if err != nil {
		return err
	}
	r := of.Owner()
	if r == nil {
		return nil
	}
	if r.Account == "" {
		return nil
	}
	if rootErr != nil {
		return fmt.Errorf("not submitted, nothing was queued: repo %s has github account %s, and its checkout "+
			"can't be read to check it: %w", r.Name, r.Account, rootErr)
	}
	if l, err := store.CurrentLeader(q); err == nil && proc.Alive(l.PID, l.PIDStart) && !l.Accounts {
		return fmt.Errorf("not submitted, nothing was queued: the running supervisor (pid %d) was started by an "+
			"older ak, which ignores repo %s's github account %s and would push and open the PR as gh's active "+
			"account; ask the user before restarting it with this ak, then try again", l.PID, r.Name, r.Account)
	}
	gh = devlane.GHBinary(gh)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	origin := r.Origin
	if _, push, err := devlane.Remotes(root); err == nil {
		origin = push
	}

	if err := devlane.CheckAccount(ctx, gh, r.Account, origin); err != nil {
		return fmt.Errorf("not submitted, nothing was queued: %w", err)
	}
	return nil
}

func refreshRepoAliases(s *store.Store, gh, repo string) error {
	origin, _, err := devlane.Remotes(repo)
	if err != nil {
		return nil // the submit handler reports an unreadable checkout
	}
	of, err := store.ResolveRepo(s.DB, repo)
	if err != nil {
		return err
	}
	account := ""
	if r := of.Owner(); r != nil {
		account = r.Account
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	id, err := (devlane.GH{Bin: gh}).AliasRepositoryID(ctx, s.DB, repo, account, origin)
	if errors.Is(err, devlane.ErrRepositoryGone) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("not submitted: cannot verify repo aliases: %w", err)
	}
	if id == "" {
		return nil
	}
	return s.Tx(func(tx *sql.Tx) error { return store.ExpireRepoAliases(tx, memory.OriginKey(origin, repo), id) })
}
