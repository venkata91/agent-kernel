package supervisor

import (
	"context"
	"errors"
	"fmt"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
)

func (sv *Supervisor) readPR(ctx context.Context, l *store.Lane, w devlane.PRWatcher) (*devlane.PRStatus, error) {
	st, err := w.PRStatus(ctx, l.Repo, l.PRURL)
	if err != nil {
		return nil, err
	}
	if st.URL != "" && st.URL != l.PRURL {
		same, err := devlane.ReconcilePR(ctx, sv.S, sv.now(), l, sv.cfg.Forge, st.URL)
		if errors.Is(err, devlane.ErrPRRenameSave) {
			return nil, err
		}
		if err != nil || !same {
			if _, logged := sv.prRenameLogs.LoadOrStore([3]string{l.ID, l.PRURL, st.URL}, struct{}{}); logged {
				return st, nil
			}
			if err != nil {
				sv.logf("lane %s: keeping PR URL %s because its rename to %s could not be verified: %v", l.ID, l.PRURL, st.URL, err)
			} else {
				sv.logf("lane %s: keeping PR URL %s because the forge did not verify %s as the same PR", l.ID, l.PRURL, st.URL)
			}
		}
	}
	return st, nil
}

func (sv *Supervisor) reconcilePRAtBranch(ctx context.Context, l *store.Lane) error {
	if _, ok := sv.cfg.Forge.(devlane.PRIdentity); !ok || l.PRURL == "" {
		return nil
	}
	found, err := sv.cfg.Forge.FindPR(ctx, l.Worktree, l.Branch)
	if err != nil {
		return fmt.Errorf("cannot check the lane's PR before cleanup: %w", err)
	}
	if found == nil || found.URL == l.PRURL {
		return nil
	}
	same, err := devlane.ReconcilePR(ctx, sv.S, sv.now(), l, sv.cfg.Forge, found.URL)
	if err != nil {
		return fmt.Errorf("cannot verify renamed PR before cleanup: %w", err)
	}
	if !same {
		return fmt.Errorf("%s is not the lane's recorded PR %s", found.URL, l.PRURL)
	}
	return nil
}
