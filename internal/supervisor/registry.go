package supervisor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
)

// ApplyRegistry resolves c.Repo when it names a registered repo, and applies
// the registry's base and enforced delivery to c. A registered name wins over
// a directory of the same name. A path the registry doesn't know is left as
// it is.
func ApplyRegistry(q store.Q, c *Command) error {
	repo := strings.TrimSpace(c.Repo)
	var r *store.Repo
	var err error
	if store.ValidRepoName(repo) {
		r, err = store.GetRepo(q, repo)
		if errors.Is(err, store.ErrNotFound) {
			if fi, serr := os.Stat(repo); serr != nil || !fi.IsDir() {
				return fmt.Errorf("no repo named %s, and no directory %s here; list_repos shows the registered names",
					repo, repo)
			}
			r = nil
		} else if err != nil {
			return err
		} else {
			c.Repo = r.Path
		}
	}
	if r == nil {
		abs, err := filepath.Abs(repo)
		if err != nil {
			return err
		}
		root, err := devlane.RepoRoot(abs)
		if err != nil {
			return nil // left for the submit's own checks to report
		}
		if r, err = store.RepoAt(q, root); errors.Is(err, store.ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
	}
	if c.Base == "" {
		c.Base = r.Base
	}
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
