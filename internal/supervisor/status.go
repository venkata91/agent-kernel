package supervisor

import (
	"fmt"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
)

// DefaultBusyStale is the status overlay threshold when none is configured.
const DefaultBusyStale = 30 * 60

type LaneView struct {
	store.Lane
	Run       *store.Run // the current run, if any
	Activity  string     // derived from hooks and declared waits
	Questions []store.Decision
	Unread    []store.Message // captain messages no worker will read; see Unread
	Dead      []store.Event   // the lane's events the supervisor gave up on, newest first
	// RelaunchWait is what holds a queued lane's relaunch, as of the last
	// try, and WaitSince when that began; see leftovers.
	RelaunchWait string
	WaitSince    int64
}

// DeadText says what went wrong with a dead event.
func DeadText(e *store.Event) string {
	return fmt.Sprintf("event %d %s went dead after %d attempts: %s", e.ID, e.Type, e.Attempts, e.LastError)
}

// Status is a read-only view for the CLI. It needs no leader lock.
func Status(s *store.Store, now, busyStale int64) ([]LaneView, error) {
	lanes, err := store.ListLanes(s.DB, "")
	if err != nil {
		return nil, err
	}
	out := make([]LaneView, 0, len(lanes))
	for _, l := range lanes {
		v := LaneView{Lane: l}
		if l.CurrentRunID != 0 {
			if v.Run, err = store.GetRun(s.DB, l.CurrentRunID); err != nil {
				return nil, err
			}
			v.Activity = Activity(v.Run, now, busyStale)
		}
		if l.State == string(lane.Verifying) {
			v.Activity = VerifyActivity(&l)
		}
		if l.State == string(lane.Queued) && l.CurrentRunID != 0 {
			rows, err := store.SinceMove(s.DB, l.ID, ActionRelaunchWait)
			if err != nil {
				return nil, err
			}
			if len(rows) > 0 {
				v.RelaunchWait, v.WaitSince = rows[len(rows)-1].Detail, rows[0].At
				v.Activity = v.RelaunchWait
			}
		}
		if v.Questions, err = store.Decisions(s.DB, l.ID, true); err != nil {
			return nil, err
		}
		ms, err := store.Messages(s.DB, l.ID, true)
		if err != nil {
			return nil, err
		}
		v.Unread = Unread(&l, ms)
		if v.Dead, err = store.ListEvents(s.DB, "dead", l.ID, 5); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// Unread picks the lane's captain messages that no worker will read: the
// doorbell gave up on them, or the lane finished first. A closed lane has
// none: nothing can be done about them any more.
func Unread(l *store.Lane, ms []store.Message) []store.Message {
	var out []store.Message
	if l.State == string(lane.Closed) {
		return nil
	}
	for _, m := range ms {
		if m.AckedAt == 0 && (m.GaveUpAt > 0 || l.State == string(lane.Done)) {
			out = append(out, m)
		}
	}
	return out
}

// ActivityStuckLaunch is Activity for a failed launch whose session the
// kernel can't kill.
const ActivityStuckLaunch = "session survives a failed launch"

// Activity describes what a run is doing. A worker busy for longer than
// busyStale with no hook and no declared wait shows as busy-stale; v0 only
// reports it.
func Activity(r *store.Run, now, busyStale int64) string {
	switch {
	case r == nil || r.Phase == store.PhaseExited:
		return ""
	case stuckLaunch(r):
		return ActivityStuckLaunch
	case r.Phase == store.PhaseLaunching:
		return "launching"
	case r.Busy == "":
		return "starting"
	case r.WaitUntil > now:
		return fmt.Sprintf("waiting %dm: %s", (r.WaitUntil-now+59)/60, r.WaitReason)
	case r.Busy == adapter.HookBusy && now-r.LastActivityAt > busyStale:
		return fmt.Sprintf("busy-stale: no activity for %dm", (now-r.LastActivityAt)/60)
	case r.Busy == adapter.HookIdle:
		s := fmt.Sprintf("idle %ds", now-r.LastHookAt)
		if r.Nudges > 0 {
			s += fmt.Sprintf(", nudged %d", r.Nudges)
		}
		return s
	}
	return r.Busy
}
