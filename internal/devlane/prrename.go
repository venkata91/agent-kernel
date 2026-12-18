package devlane

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/venkata91/agent-kernel/internal/store"
)

// PRIdentity is a forge that can prove two URLs name the same PR.
type PRIdentity interface {
	SamePR(context.Context, string, string, string) (string, error)
}

var ErrPRRenameSave = errors.New("cannot save verified PR rename")

// SamePR verifies a renamed GitHub PR by number and repository id, using
// the registered repo's account. Other forges keep exact URL identity.
func (g GH) SamePR(ctx context.Context, dir, old, current string) (string, error) {
	oldHost, oldRepo, oldN, oldErr := ParsePRURL(old)
	host, repo, n, err := ParsePRURL(current)
	if oldErr != nil || err != nil || oldHost != "github.com" || host != "github.com" || oldN != n ||
		!strings.HasPrefix(old, "https://github.com/") || !strings.HasPrefix(current, "https://github.com/") {
		return "", nil
	}
	account, _, err := repoAccount(dir)
	if err != nil {
		return "", err
	}
	return g.RepositoryRename(ctx, dir, account, "https://"+oldHost+"/"+oldRepo, "https://"+host+"/"+repo)
}

// ReconcilePR records a changed URL only after the forge proves it is the
// same PR. The alias, lane, poll record and history change atomically.
func ReconcilePR(ctx context.Context, s *store.Store, now int64, l *store.Lane, forge Forge, current string) (bool, error) {
	if l.PRURL == current {
		return true, nil
	}
	identity, ok := forge.(PRIdentity)
	if !ok {
		return false, nil
	}
	githubID, err := identity.SamePR(ctx, l.Repo, l.PRURL, current)
	if err != nil || githubID == "" {
		return false, err
	}
	err = s.Tx(func(tx *sql.Tx) error { return store.RenamePRURL(tx, now, l.PRURL, current, githubID) })
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrPRRenameSave, err)
	}
	l.PRURL = current
	return true, nil
}
