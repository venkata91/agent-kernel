package supervisor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
)

const CmdAdopt = "adopt"

func Adopt(s *store.Store, now int64, c Command) (string, int64, error) {
	if c.PR <= 0 || c.Repo == "" {
		return "", 0, errors.New("adopt needs a repo and a positive PR number")
	}
	c.Delivery, c.Follow = devlane.DeliverPR, devlane.FollowOn
	if err := ApplyRegistry(s.DB, &c); err != nil {
		return "", 0, err
	}
	if err := oldLeader(s, c); err != nil {
		return "", 0, err
	}
	id := newLaneID()
	ev, _, err := store.InsertEvent(s.DB, now, store.NewEvent{Source: "captain", Type: "captain." + CmdAdopt,
		LaneID: id, DedupKey: "adopt:" + id, Payload: c})
	return id, ev, err
}

func (sv *Supervisor) adopt(ev *store.Event, c Command) (outcome, error) {
	return sv.commandIO(ev, func(ctx context.Context) (outcome, error) {
		return sv.prepareAdoption(ctx, ev, c)
	})
}

func (sv *Supervisor) prepareAdoption(ctx context.Context, ev *store.Event, c Command) (outcome, error) {
	f, ok := sv.cfg.Forge.(devlane.PRAdopter)
	if !ok {
		return outcome{}, reject("this forge cannot adopt a PR")
	}
	if _, ok := sv.cfg.Forge.(devlane.PRFollower); !ok {
		return outcome{}, reject("this forge cannot follow a PR")
	}
	if !laneIDRe.MatchString(ev.LaneID) || c.PR <= 0 {
		return outcome{}, reject("adopt needs a valid lane id and PR number")
	}
	if err := ApplyRegistry(sv.S.DB, &c); err != nil {
		return outcome{}, reject("%v", err)
	}
	if err := sv.cfg.CheckAccount(sv.S.DB, c); err != nil {
		return outcome{}, err
	}
	root, err := devlane.RepoRoot(c.Repo)
	if err != nil {
		return outcome{}, reject("%v", err)
	}
	pr, err := f.ReadPR(ctx, root, c.PR)
	if err != nil {
		return outcome{}, err
	}
	if pr == nil || pr.State != "OPEN" {
		return outcome{}, reject("adopt only enrolls an open PR")
	}
	if pr.CrossRepo {
		return outcome{}, reject("cannot adopt a fork PR yet. Adopt supports a head branch in the same repository only")
	}
	if !devlane.ValidBranch(pr.Branch) || !devlane.ValidBranch(pr.Base) || pr.HeadRefOid == "" {
		return outcome{}, reject("PR has no valid head or base branch")
	}
	owner, err := activePROwner(sv.S.DB, pr.URL)
	if err != nil {
		return outcome{}, err
	}
	if owner != nil {
		return outcome{}, reject("%s already belongs to lane %s. Use follow_lane or steer_lane on it", pr.URL, owner.ID)
	}
	lanes, err := store.ListLanes(sv.S.DB, "")
	if err != nil {
		return outcome{}, err
	}
	for _, owner := range lanes {
		if owner.Repo != root || owner.Branch != pr.Branch || owner.Worktree == "" {
			continue
		}
		if _, err := os.Stat(owner.Worktree); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return outcome{}, err
		}
		return outcome{}, reject("branch %s is retained in lane %s's worktree at %s. Please clean up or discard that lane before adopting",
			pr.Branch, owner.ID, owner.Worktree)
	}
	occupied, prunable, err := devlane.BranchWorktree(ctx, root, pr.Branch)
	if err != nil {
		return outcome{}, err
	}
	if occupied != "" {
		if _, err := os.Stat(occupied); errors.Is(err, os.ErrNotExist) {
			prunable = true
		} else if err != nil {
			return outcome{}, err
		}
		if prunable {
			return outcome{}, reject("branch %s is still registered to stale worktree %q. Run git worktree prune in %q before adopting",
				pr.Branch, occupied, root)
		}
		return outcome{}, reject("branch %s is already checked out at %q. Switch that checkout to another branch or remove the worktree before adopting",
			pr.Branch, occupied)
	}
	fetch, push, err := devlane.Remotes(root)
	if err != nil {
		return outcome{}, err
	}
	l := &store.Lane{ID: ev.LaneID, Pack: lane.KindDev, Title: pr.Title, Task: pr.Body, Repo: root,
		BaseBranch: pr.Base, Branch: pr.Branch, PRURL: pr.URL, Delivery: devlane.DeliverPR,
		Follow: devlane.FollowOn, State: string(lane.Following), WorktreeState: "present",
		Worktree: filepath.Join(sv.cfg.Home, "worktrees", ev.LaneID), StartAt: pr.HeadRefOid,
		OriginURL: fetch, PushURL: push, CreatedAt: sv.now(), Harness: c.Harness,
		FollowSeen: (devlane.FollowSeen{Adopted: true}).Encode()}
	if err := devlane.AdoptWorktree(ctx, root, l.Worktree, l.Branch, pr.HeadRefOid); err != nil {
		return outcome{}, err
	}
	return outcome{fmt.Sprintf("lane %s follows %s on its own branch %s. Its description is the accepted intent",
		l.ID, l.PRURL, l.Branch), func(tx *sql.Tx) error {
		if err := store.InsertLane(tx, l); err != nil {
			return err
		}
		e, err := store.EnsureEffect(tx, sv.now(), l.ID, "adopt", "adopt:"+l.ID)
		if err != nil {
			return err
		}
		if err := store.FinishEffect(tx, sv.now(), e.ID, "done", pr.HeadRefOid, pr.URL); err != nil {
			return err
		}
		return sv.audit(tx, l, 0, ev.ID, "pr_adopted", l.PRURL)
	}}, nil
}
