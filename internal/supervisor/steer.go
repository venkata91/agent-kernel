package supervisor

import (
	"database/sql"
	"fmt"
	"strings"

	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// dueMessages returns the lane's unread messages whose next doorbell is due:
// never rung, or rung RingEvery ago. A message that has used its rings is due
// once more, to be given up on.
func (sv *Supervisor) dueMessages(laneID string, now int64) ([]store.Message, error) {
	ms, err := store.Messages(sv.S.DB, laneID, true)
	if err != nil {
		return nil, err
	}
	var due []store.Message
	for _, m := range ms {
		if m.GaveUpAt == 0 && (m.RungAt == 0 || now >= m.RungAt+sv.cfg.RingEvery) {
			due = append(due, m)
		}
	}
	return due, nil
}

// pollRing turns due messages of a live run into a kernel.ring event. The key
// names the first due message and its ring count, so a retried ring is not
// queued twice. A run that has sent no hook may sit at a startup dialog, where
// the doorbell's Enter would pick an option, so it is not rung yet.
func (sv *Supervisor) pollRing(r *store.Run, now int64) error {
	if r.Busy == "" && sv.cfg.Adapter.Caps().HookLiveness {
		return nil
	}
	due, err := sv.dueMessages(r.LaneID, now)
	if err != nil || len(due) == 0 {
		return err
	}
	_, _, err = store.InsertEvent(sv.S.DB, now, store.NewEvent{Source: "kernel", Type: "kernel.ring", LaneID: r.LaneID,
		RunID: r.ID, DedupKey: fmt.Sprintf("ring:%d:%d:%d", r.ID, due[0].ID, due[0].Rings)})
	return err
}

// ring types the doorbell into the worker for its due messages, once for all
// of them. A message that has had MaxRings doorbells is given up on instead:
// it stays unread, and needs_attention shows it to the captain.
func (sv *Supervisor) ring(ev *store.Event) (outcome, error) {
	r, err := store.GetRun(sv.S.DB, ev.RunID)
	if err != nil {
		return outcome{}, err
	}
	l, err := store.GetLane(sv.S.DB, r.LaneID)
	if err != nil {
		return outcome{}, err
	}
	if r.Phase == store.PhaseExited || l.CurrentRunID != r.ID || l.State != string(lane.Running) {
		return outcome{result: "run no longer current; the next run's prompt carries the messages"}, nil
	}
	now := sv.now()
	due, err := sv.dueMessages(l.ID, now)
	if err != nil {
		return outcome{}, err
	}
	var rung, gaveUp []string
	for _, m := range due {
		if m.Rings >= sv.cfg.MaxRings {
			gaveUp = append(gaveUp, fmt.Sprint(m.Seq))
		} else {
			rung = append(rung, fmt.Sprint(m.Seq))
		}
	}
	if len(rung) > 0 {
		if err := sv.cfg.Adapter.Send(handleOf(r), worker.Doorbell); err != nil {
			return outcome{}, err
		}
	}
	result := "nothing due"
	switch {
	case len(rung) > 0:
		result = "rang for messages " + strings.Join(rung, ",")
	case len(gaveUp) > 0:
		result = "messages " + strings.Join(gaveUp, ",") + " unread; the captain is told"
	}
	return outcome{result, func(tx *sql.Tx) error {
		for i := range due {
			m := &due[i]
			if m.Rings >= sv.cfg.MaxRings {
				m.GaveUpAt = now
				if err := sv.audit(tx, l, r.ID, ev.ID, "message_unread",
					fmt.Sprintf("message %d not read after %d doorbells", m.Seq, m.Rings)); err != nil {
					return err
				}
			} else {
				m.Rings, m.RungAt, m.RunID = m.Rings+1, now, r.ID
				if m.DeliveredAt == 0 {
					m.DeliveredAt, m.Via = now, "doorbell"
				}
			}
			if err := store.SaveMessage(tx, m); err != nil {
				return err
			}
		}
		return nil
	}}, nil
}
