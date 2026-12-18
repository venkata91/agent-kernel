package supervisor

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/memory"
	"github.com/venkata91/agent-kernel/internal/store"
)

func (sv *Supervisor) originMoved(l *store.Lane) string {
	why := devlane.OriginMoved(l)
	if why == "" {
		return ""
	}
	gh, ok := sv.cfg.Forge.(devlane.GH)
	if !ok {
		gh = devlane.GH{Bin: devlane.AccountsGH()}
	}
	ctx, cancel := context.WithTimeout(sv.runCtx(), sv.cfg.DeliverTimeout)
	defer cancel()
	fetch, push, ok := gh.OriginRename(ctx, l)
	if !ok {
		return why
	}
	updated := *l
	updated.OriginURL, updated.PushURL = fetch, push
	err := sv.S.Tx(func(tx *sql.Tx) error {
		if err := memory.Rekey(tx, memory.OriginKey(l.OriginURL, l.Repo), memory.OriginKey(fetch, l.Repo)); err != nil {
			return err
		}
		if err := store.SetLaneOrigin(tx, l.ID, fetch, push, sv.now()); err != nil {
			return err
		}
		from, to := l.OriginURL, fetch
		if from == to {
			from, to = l.PushURL, push
		}
		return sv.audit(tx, l, 0, 0, "repo_renamed", fmt.Sprintf("repo was renamed from %s to %s",
			from, to))
	})
	if err != nil {
		return fmt.Sprintf("cannot save verified repo rename in %s: %v", l.Repo, err)
	}
	*l = updated
	return ""
}
