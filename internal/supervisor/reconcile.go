package supervisor

import (
	"database/sql"
	"fmt"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/proc"
	"github.com/venkata91/agent-kernel/internal/store"
)

// reconcile compares unended runs with live sessions after a supervisor
// (re)start: adopt runs that are alive and current, end orphans, turn dead
// runs into run_exited events, and kill sessions no run owns.
func (sv *Supervisor) reconcile() error {
	a := sv.cfg.Adapter
	sessions, err := a.Sessions()
	if err != nil {
		return fmt.Errorf("list sessions: %w", err)
	}
	runs, err := store.UnendedRuns(sv.S.DB)
	if err != nil {
		return err
	}
	owned := map[string]bool{}
	now := sv.now()
	for i := range runs {
		r := &runs[i]
		owned[r.SessionName] = true
		l, err := store.GetLane(sv.S.DB, r.LaneID)
		if err != nil {
			return err
		}
		current := l.State == string(lane.Running) && l.CurrentRunID == r.ID
		switch {
		case r.PIDStart == "":
			// The last supervisor died between recording the run and seeing it start.
			if err := a.Exit(adapter.Handle{Backend: r.Backend, SessionName: r.SessionName}, sv.cfg.ExitTimeout); err != nil {
				return err
			}
			if err := sv.S.Tx(func(tx *sql.Tx) error {
				return sv.runLost(tx, l, r, 0, "launch interrupted by a supervisor restart")
			}); err != nil {
				return err
			}
		case !proc.Alive(r.PID, r.PIDStart):
			if _, _, err := store.InsertEvent(sv.S.DB, now, store.NewEvent{Source: "kernel", Type: "kernel.run_exited",
				LaneID: r.LaneID, RunID: r.ID, DedupKey: fmt.Sprintf("exited:%d", r.ID)}); err != nil {
				return err
			}
		case current:
			r.LeaseOwner, r.LeaseExpiresAt = sv.epoch, now+leaseTTL
			if err := sv.S.Tx(func(tx *sql.Tx) error {
				if err := store.SaveRun(tx, r); err != nil {
					return err
				}
				return sv.audit(tx, l, r.ID, 0, "adopt", fmt.Sprintf("pid %d, session %s", r.PID, r.SessionName))
			}); err != nil {
				return err
			}
			sv.logf("lane %s: adopted run %d (pid %d)", l.ID, r.ID, r.PID)
		default:
			sv.captureExit(r)
			if err := a.Exit(handleOf(r), sv.cfg.ExitTimeout); err != nil {
				return err
			}
			if err := sv.S.Tx(func(tx *sql.Tx) error {
				if err := sv.endRun(tx, r, "orphan: lane "+l.State); err != nil {
					return err
				}
				return sv.audit(tx, l, r.ID, 0, "orphan_exit", "lane is "+l.State)
			}); err != nil {
				return err
			}
		}
	}
	for _, name := range sessions {
		if owned[name] {
			continue
		}
		sv.logf("killing session %s: no unended run owns it", name)
		if err := a.Exit(adapter.Handle{SessionName: name}, sv.cfg.ExitTimeout); err != nil {
			return err
		}
		if err := store.Audit(sv.S.DB, store.AuditRow{At: now, Actor: "kernel", Action: "stray_session",
			Detail: name}); err != nil {
			return err
		}
	}
	return nil
}
