package supervisor

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// handleRuling saves a worker's ruling on its lane, with what looks like a
// secret taken out, since the user reads it.
func (sv *Supervisor) handleRuling(ev *store.Event, l *store.Lane, r *store.Run) (outcome, error) {
	var p worker.Ruling
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return outcome{}, reject("bad payload: %v", err)
	}
	if err := p.Check(); err != nil {
		return outcome{}, reject("%v", err)
	}
	env := os.Environ()
	ru := &store.Ruling{LaneID: l.ID, RunID: r.ID, What: devlane.Redact(p.What, env), Why: devlane.Redact(p.Why, env),
		Cost: devlane.Redact(p.Cost, env), CreatedAt: sv.now()}
	return outcome{"ruling saved", func(tx *sql.Tx) error {
		if err := store.InsertRuling(tx, ru); err != nil {
			return err
		}
		// Only the id: show_lane prints recent audit rows unquoted, and the
		// text is the worker's.
		return sv.audit(tx, l, r.ID, ev.ID, "ruling", fmt.Sprintf("#%d", ru.ID))
	}}, nil
}
