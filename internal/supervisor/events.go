package supervisor

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// currentRun checks the event's token again at consume time: the run may
// have ended or been replaced since the event was written.
func (sv *Supervisor) currentRun(ev *store.Event) (*store.Lane, *store.Run, error) {
	r, err := store.GetRunByToken(sv.S.DB, ev.Token)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, reject("stale: unknown token")
	}
	if err != nil {
		return nil, nil, err
	}
	l, err := store.GetLane(sv.S.DB, r.LaneID)
	if err != nil {
		return nil, nil, err
	}
	if r.ID != ev.RunID || r.Phase == store.PhaseExited || l.CurrentRunID != r.ID || l.State != string(lane.Running) {
		return nil, nil, reject("stale: run %d is no longer the live run of lane %s", r.ID, l.ID)
	}
	return l, r, nil
}

func (sv *Supervisor) handleWorker(ev *store.Event) (outcome, error) {
	l, r, err := sv.currentRun(ev)
	if err != nil {
		return outcome{}, err
	}
	var d worker.Declaration
	if err := json.Unmarshal(ev.Payload, &d); err != nil {
		return outcome{}, reject("bad payload: %v", err)
	}
	kind := strings.TrimPrefix(ev.Type, "worker.")
	le := lane.Event(kind)

	if kind == worker.Progress {
		return outcome{"ok", func(tx *sql.Tx) error {
			r.LastActivityAt = ev.CreatedAt
			if d.WaitMinutes > 0 {
				r.WaitUntil, r.WaitReason = ev.CreatedAt+int64(d.WaitMinutes)*60, d.Note
			}
			if err := store.SaveRun(tx, r); err != nil {
				return err
			}
			return sv.move(tx, l, le, lane.Worker, ev.ID, r.ID, d.Note)
		}}, nil
	}
	if _, err := lane.Next(lane.State(l.State), le, lane.Worker); err != nil {
		return outcome{}, reject("%v", err)
	}
	// Every other declaration ends the run. Stop the session first; the
	// worktree stays.
	if err := sv.cfg.Adapter.Exit(handleOf(r), sv.cfg.ExitTimeout); err != nil {
		return outcome{}, err
	}
	return outcome{"run ended: " + kind, func(tx *sql.Tx) error {
		if err := sv.endRun(tx, r, "worker reported "+kind); err != nil {
			return err
		}
		detail := d.Note
		switch kind {
		case worker.NeedsDecision:
			detail = d.Question
			if err := store.InsertDecision(tx, &store.Decision{LaneID: l.ID, RunID: r.ID, Question: d.Question,
				Options: d.Options, Recommendation: d.Recommendation, CreatedAt: sv.now()}); err != nil {
				return err
			}
		case worker.Blocked, worker.Fail:
			l.OutcomeReason = d.Note
		case worker.Complete:
			if _, _, err := store.InsertEvent(tx, sv.now(), store.NewEvent{Source: "kernel", Type: "kernel.deliver",
				LaneID: l.ID, RunID: r.ID, DedupKey: fmt.Sprintf("deliver:%s:%d", l.ID, r.ID)}); err != nil {
				return err
			}
		}
		return sv.move(tx, l, le, lane.Worker, ev.ID, r.ID, detail)
	}}, nil
}

func (sv *Supervisor) handleHook(ev *store.Event) (outcome, error) {
	_, r, err := sv.currentRun(ev)
	if err != nil {
		return outcome{}, err
	}
	var p struct {
		Event string `json:"event"`
	}
	json.Unmarshal(ev.Payload, &p)
	kind := strings.TrimPrefix(ev.Type, "hook.")
	switch kind {
	case adapter.HookBusy, adapter.HookActivity:
		r.Busy, r.LastActivityAt = adapter.HookBusy, ev.CreatedAt
	case adapter.HookIdle, adapter.HookExiting:
		r.Busy = kind
	default:
		return outcome{}, reject("unknown hook %q", kind)
	}
	// Any later hook changes LastHookEvent, which voids pending idle checks.
	r.LastHook, r.LastHookAt, r.LastHookEvent = p.Event, ev.CreatedAt, ev.ID
	return outcome{"ok", func(tx *sql.Tx) error {
		if err := store.SaveRun(tx, r); err != nil {
			return err
		}
		if kind == adapter.HookIdle {
			return sv.armIdle(tx, r, ev.ID, ev.CreatedAt+sv.cfg.IdleAfter, "")
		}
		return nil
	}}, nil
}
