package captain

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/memory"
	"github.com/venkata91/agent-kernel/internal/proc"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/supervisor"
)

// cloneTimeout bounds add_repo's clone.
const cloneTimeout = 10 * time.Minute

// RepoAdd registers a repo: the user's checkout at Path, or a clone of
// Origin the kernel makes. Delivery "any" clears an enforced delivery;
// Account "none" clears the repo's GitHub account.
type RepoAdd struct {
	Name, Path, Origin, Delivery, Base, Account string
	Harness, Model, ReasoningEffort             *string // nil keeps the default, empty clears it
}

// ManagedDir is where the kernel clones a repo added by its origin.
func ManagedDir(home, name string) string { return filepath.Join(home, "repos", name) }

// AddRepo registers a repo, or with the path of one already registered,
// changes its name, delivery or base.
func (c *Service) AddRepo(ctx context.Context, in RepoAdd) (string, error) {
	if err := applyRepoDefaults(&devlane.RepoConfig{}, in); err != nil {
		return "", err
	}
	in.Path, in.Origin = strings.TrimSpace(in.Path), strings.TrimSpace(in.Origin)
	switch {
	case in.Path != "" && in.Origin != "":
		return "", errors.New("give path for your own checkout, or origin for a clone the kernel makes, not both")
	case in.Path == "" && in.Origin == "":
		return "", errors.New("give path (your own checkout) or origin (a URL the kernel clones)")
	case in.Name != "" && !store.ValidRepoName(in.Name):
		return "", fmt.Errorf("bad name %q: use letters, digits, '.', '_' and '-', starting with a letter or digit", in.Name)
	case in.Base != "" && !devlane.ValidBranch(in.Base):
		return "", fmt.Errorf("bad base branch %q", in.Base)
	case in.Account != "" && in.Account != "none" && !devlane.ValidAccount(in.Account):
		return "", fmt.Errorf("bad account %q: a GitHub login, or none to use gh's active account", in.Account)
	}
	if in.Delivery != "" && in.Delivery != "any" {
		if _, err := devlane.ParseDelivery(in.Delivery); err != nil {
			return "", err
		}
	}
	if in.Path != "" {
		return c.addCheckout(ctx, in)
	}
	return c.addClone(ctx, in)
}

func (c *Service) addCheckout(ctx context.Context, in RepoAdd) (string, error) {
	path, err := filepath.Abs(in.Path)
	if err != nil {
		return "", err
	}
	root, err := devlane.RepoRoot(path)
	if err != nil {
		return "", err
	}
	origin, _, err := devlane.Remotes(root)
	if err != nil {
		return "", err
	}
	previous, err := store.RepoAt(c.S.DB, root)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	changed := previous != nil && previous.Origin != "" && previous.Origin != origin
	gh := devlane.GH{}
	if c.Setup != nil {
		gh.Bin = c.Setup.GH
	}
	account := in.Account
	if account == "" && previous != nil {
		account = previous.Account
	}
	check, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var renameID string
	if changed {
		var checkErr error
		renameID, checkErr = gh.RepositoryRename(check, root, accountSetting(account), previous.Origin, origin)
		if checkErr != nil {
			return "", fmt.Errorf("cannot verify the changed origin; registration and repo notes were left unchanged: %w; "+
				"fix GitHub access and run ak repo add -path %s -account ACCOUNT again", checkErr, root)
		}
	}
	aliasID, err := gh.AliasRepositoryID(check, c.S.DB, root, accountSetting(account), origin)
	if err != nil && !errors.Is(err, devlane.ErrRepositoryGone) {
		return "", fmt.Errorf("cannot verify repo aliases; registration and repo notes were left unchanged: %w", err)
	}
	var name, verb string
	err = c.S.Tx(func(tx *sql.Tx) error {
		if aliasID != "" {
			if err := store.ExpireRepoAliases(tx, memory.OriginKey(origin, root), aliasID); err != nil {
				return err
			}
		}
		r, err := store.RepoAt(tx, root)
		if err == nil {
			if previous == nil || r.Origin != previous.Origin || r.Account != previous.Account {
				return errors.New("the registered repo changed while checking its origin; run add_repo again")
			}
			// Already registered, perhaps by repo_checks or from repos.json.
			name, verb = firstOf(in.Name, r.Name), "updated"
			delivery, base := r.Delivery, firstOf(in.Base, r.Base)
			if in.Delivery != "" {
				delivery = strings.TrimPrefix(in.Delivery, "any")
			}
			if err := store.UpdateRepo(tx, r.Name, name, delivery, base); err != nil {
				return err
			}
			if err := store.SetRepoOrigin(tx, name, origin); err != nil {
				return err
			}
			if renameID != "" {
				if err := memory.Rekey(tx, memory.OriginKey(r.Origin, root), memory.OriginKey(origin, root), renameID); err != nil {
					return err
				}
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		} else {
			if err := devlane.NotLaneWorktree(tx, root); err != nil {
				return err
			}
			if name, err = c.newName(tx, in.Name, filepath.Base(root)); err != nil {
				return err
			}
			verb = "registered"
			if err := store.InsertRepo(tx, &store.Repo{Name: name, Path: root, Origin: origin,
				Delivery: strings.TrimPrefix(in.Delivery, "any"), Base: in.Base, CreatedAt: c.now()}); err != nil {
				return err
			}
		}
		return setRepoDefaults(tx, root, in)
	})
	if err != nil {
		return "", err
	}
	out, err := c.repoAdded(name, verb)
	if err == nil && changed && renameID == "" {
		out += "\norigin changed; repo notes were not moved because GitHub did not verify both URLs as the same repository."
	}
	return out, err
}

func setRepoDefaults(q store.Q, root string, in RepoAdd) error {
	if err := setAccount(q, root, in.Account); err != nil {
		return err
	}
	if in.Harness == nil && in.Model == nil && in.ReasoningEffort == nil {
		return nil
	}
	r, err := store.RepoAt(q, root)
	if err != nil {
		return err
	}
	rc, err := devlane.ParseRepoConfig(r)
	if err != nil {
		return err
	}
	if err := applyRepoDefaults(&rc, in); err != nil {
		return err
	}
	b, err := json.Marshal(rc)
	if err != nil {
		return err
	}
	return store.SetRepoConfig(q, root, string(b))
}

func applyRepoDefaults(rc *devlane.RepoConfig, in RepoAdd) error {
	if in.Harness != nil {
		rc.Harness = *in.Harness
	}
	if in.Model != nil {
		rc.Model = *in.Model
	}
	if in.ReasoningEffort != nil {
		rc.ReasoningEffort = *in.ReasoningEffort
	}
	if err := supervisor.ValidateHarnessModel(rc.Harness, rc.Model); err != nil {
		return err
	}
	return supervisor.ValidateHarnessEffort(rc.Harness, rc.ReasoningEffort)
}

// setAccount saves an add_repo account in the settings of the repo at path,
// in the registering transaction q; "" keeps the one it has.
func setAccount(q store.Q, path, account string) error {
	if account == "" {
		return nil
	}
	if a := accountSetting(account); a != "" {
		if err := oldLeaderWork(q, path); err != nil {
			return err
		}
	}
	return devlane.SetRepoAccount(q, path, accountSetting(account))
}

// oldLeaderWork refuses an account for the repo at path while a live
// supervisor too old to use one has work queued or running there: it would
// go on delivering that work as the default login.
func oldLeaderWork(q store.Q, path string) error {
	l, err := store.CurrentLeader(q)
	if errors.Is(err, store.ErrNotFound) || err == nil && (l.Accounts || !proc.Alive(l.PID, l.PIDStart)) {
		return nil
	}
	if err != nil {
		return err
	}
	lanes, submits, err := store.RepoWork(q, path)
	if err != nil {
		return err
	}
	if len(lanes) > 0 || len(submits) > 0 {
		return fmt.Errorf("the running supervisor (pid %d) was started by an older ak, which would deliver this repo's "+
			"open work as the default login; ask the user before restarting it with this ak, then set the account again", l.PID)
	}
	return nil
}

// accountSetting is the account an add_repo account sets: none clears it.
func accountSetting(account string) string {
	if account == "none" {
		return ""
	}
	return account
}

// newName is want if it's free, or with no want, a free name made from dir.
func (c *Service) newName(q store.Q, want, dir string) (string, error) {
	if want == "" {
		return store.FreeRepoName(q, dir)
	}
	if r, err := store.GetRepo(q, want); err == nil {
		return "", fmt.Errorf("the name %s is taken by %s", want, r.Path)
	} else if !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	return want, nil
}

func (c *Service) addClone(ctx context.Context, in RepoAdd) (string, error) {
	repos, err := store.ListRepos(c.S.DB)
	if err != nil {
		return "", err
	}
	for _, r := range repos {
		if r.Managed && r.Origin == in.Origin {
			return "", fmt.Errorf("%s is already cloned as repo %s at %s", in.Origin, r.Name, r.Path)
		}
	}
	name, err := c.newName(c.S.DB, in.Name, repoNameFromURL(in.Origin))
	if err != nil {
		return "", err
	}
	dir := ManagedDir(c.Home, name)
	ctx, cancel := context.WithTimeout(ctx, cloneTimeout)
	defer cancel()
	gh := ""
	if c.Setup != nil {
		gh = c.Setup.GH
	}
	if err := devlane.Clone(ctx, in.Origin, dir, gh, accountSetting(in.Account)); err != nil {
		return "", fmt.Errorf("clone %s: %w", in.Origin, err)
	}
	// Registered by the path git reports, as lanes look their repo up by it,
	// so a symlink in the home doesn't hide the repo's settings.
	root, err := devlane.RepoRoot(dir)
	var origin string
	if err == nil {
		origin, _, err = devlane.Remotes(root)
	}
	var aliasID string
	if err == nil {
		check, cancel := context.WithTimeout(ctx, 30*time.Second)
		aliasID, err = (devlane.GH{Bin: gh}).AliasRepositoryID(check, c.S.DB, root, accountSetting(in.Account), origin)
		cancel()
		if errors.Is(err, devlane.ErrRepositoryGone) {
			err = nil
		}
	}
	if err == nil {
		err = c.S.Tx(func(tx *sql.Tx) error {
			if aliasID != "" {
				if err := store.ExpireRepoAliases(tx, memory.OriginKey(origin, root), aliasID); err != nil {
					return err
				}
			}
			if err := store.InsertRepo(tx, &store.Repo{Name: name, Path: root, Origin: origin, Managed: true,
				Delivery: strings.TrimPrefix(in.Delivery, "any"), Base: in.Base, CreatedAt: c.now()}); err != nil {
				return err
			}
			return setRepoDefaults(tx, root, in)
		})
	}
	if err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return c.repoAdded(name, "cloned and registered")
}

// repoNameFromURL is the last part of a git URL, without .git.
func repoNameFromURL(u string) string {
	u = strings.TrimSuffix(strings.TrimRight(u, "/"), ".git")
	if i := strings.LastIndexAny(u, "/:"); i >= 0 {
		u = u[i+1:]
	}
	return u
}

func (c *Service) repoAdded(name, verb string) (string, error) {
	r, err := store.GetRepo(c.S.DB, name)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s repo %s.\n", verb, name)
	c.writeRepo(&b, r)
	fmt.Fprintf(&b, "next: submit_task with repo %q runs a lane on it; repo_checks sets its checks.", name)
	return b.String(), nil
}

// ListRepos lists the registry.
func (c *Service) ListRepos() (string, error) {
	repos, err := store.ListRepos(c.S.DB)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if c.S.RepoFileErr != nil {
		fmt.Fprintf(&b, "warning: %v\n", c.S.RepoFileErr)
	}
	if len(repos) == 0 {
		b.WriteString("no repos registered. add_repo registers your checkout by path, or clones one by its origin URL.")
		return b.String(), nil
	}
	for i := range repos {
		r := &repos[i]
		if r.Origin == "" { // moved in from repos.json, which had none
			if o, _, err := devlane.Remotes(r.Path); err == nil && store.SetRepoOrigin(c.S.DB, r.Name, o) == nil {
				r.Origin = o
			}
		}
		c.writeRepo(&b, r)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func (c *Service) writeRepo(b *strings.Builder, r *store.Repo) {
	where := "your checkout"
	if r.Managed {
		where = "a clone the kernel made"
	}
	if _, err := os.Stat(r.Path); err != nil {
		where += "; missing"
	}
	fmt.Fprintf(b, "%s  %s (%s)\n", r.Name, r.Path, where)
	if r.Origin != "" {
		fmt.Fprintf(b, "  origin: %s\n", r.Origin)
	}
	if r.Delivery != "" {
		fmt.Fprintf(b, "  delivery: %s, enforced for every dev lane\n", r.Delivery)
	} else {
		b.WriteString("  delivery: any (pr unless the submit asks for another)\n")
	}
	fmt.Fprintf(b, "  base: %s\n", firstOf(r.Base, "origin's default branch"))
	if rc, err := devlane.ParseRepoConfig(r); err == nil {
		fmt.Fprintf(b, "  harness: %s, model: %s, reasoning effort: %s\n", firstOf(rc.Harness, "global default"),
			firstOf(rc.Model, "harness default"), firstOf(rc.ReasoningEffort, "harness default"))
	}
	if r.Account != "" {
		fmt.Fprintf(b, "  github account: %s, for the kernel's gh calls and git pushes and fetches\n", r.Account)
	}
	fmt.Fprintf(b, "  checks: %s\n", repoChecksLine(r))
	lanes, submits, err := store.RepoWork(c.S.DB, r.Path)
	switch {
	case err != nil:
		fmt.Fprintf(b, "  lanes: unknown: %v\n", err)
	case len(lanes)+len(submits) > 0:
		fmt.Fprintf(b, "  lanes: %s\n", workText(lanes, submits))
	}
}

func repoChecksLine(r *store.Repo) string {
	rc, err := devlane.ParseRepoConfig(r)
	if err != nil {
		return err.Error()
	}
	s := "detected in each lane's worktree"
	switch {
	case rc.NoChecks:
		s = "off"
	case len(rc.Checks) > 0:
		s = strings.Join(rc.Checks, "; ")
	}
	if rc.Review {
		s += "; review on"
	}
	if rc.Judge != nil {
		s += "; judge on"
	}
	if rc.NoFollow {
		s += "; follow off"
	} else if rc.FollowRounds > 0 {
		s += fmt.Sprintf("; follow %d rounds", rc.FollowRounds)
	}
	return s
}

func workText(lanes []store.Lane, submits []int64) string {
	var parts []string
	for _, l := range lanes {
		parts = append(parts, l.ID+" "+l.State)
	}
	for _, id := range submits {
		parts = append(parts, fmt.Sprintf("submit event %d not handled yet", id))
	}
	return strings.Join(parts, ", ")
}

// RemoveRepo takes a repo out of the registry, with its settings. A clone
// the kernel made is deleted; the user's checkout is left alone. Refused
// while a lane of the repo isn't closed, or a clone holds work.
func (c *Service) RemoveRepo(name string) (string, error) {
	r, err := store.GetRepo(c.S.DB, name)
	if errors.Is(err, store.ErrNotFound) {
		return "", fmt.Errorf("no repo named %s; list_repos shows them", name)
	} else if err != nil {
		return "", err
	}
	refuse := func(lanes []store.Lane, submits []int64) error {
		return fmt.Errorf("not removed: repo %s has work that isn't closed: %s. Wait for submits to be handled, "+
			"then land each lane and cleanup_lane it, or discard_lane what the user wants thrown away", name,
			workText(lanes, submits))
	}
	if lanes, submits, err := store.RepoWork(c.S.DB, r.Path); err != nil {
		return "", err
	} else if len(lanes)+len(submits) > 0 {
		return "", refuse(lanes, submits)
	}
	if _, err := os.Stat(r.Path); r.Managed && err == nil {
		why, err := devlane.ClonedWork(r.Path)
		if err != nil {
			return "", fmt.Errorf("not removed: can't tell whether the clone at %s holds work: %w", r.Path, err)
		}
		if why != "" {
			return "", fmt.Errorf("not removed: the clone at %s has %s. Push or drop that first", r.Path, why)
		}
	}
	// Checked again under the write lock, so a submit can't slip in.
	err = c.S.Tx(func(tx *sql.Tx) error {
		if lanes, submits, err := store.RepoWork(tx, r.Path); err != nil {
			return err
		} else if len(lanes)+len(submits) > 0 {
			return refuse(lanes, submits)
		}
		return store.DeleteRepo(tx, name)
	})
	if err != nil {
		return "", err
	}
	if !r.Managed {
		return fmt.Sprintf("removed repo %s and its settings from the registry. Your checkout at %s is untouched.",
			name, r.Path), nil
	}
	if err := os.RemoveAll(r.Path); err != nil {
		return "", fmt.Errorf("removed repo %s from the registry, but deleting its clone failed: %w; delete %s by hand",
			name, err, r.Path)
	}
	return fmt.Sprintf("removed repo %s and its settings from the registry, and deleted the kernel's clone at %s.",
		name, r.Path), nil
}
