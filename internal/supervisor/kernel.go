package supervisor

import (
	"context"
	"database/sql"
	"slices"

	"github.com/venkata91/agent-kernel/internal/app"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
)

// apps is every app this supervisor runs lanes for. Phase 1 of
// docs/design/kernel-app-split.md has one, the factory.
func (sv *Supervisor) apps() []app.App {
	return []app.App{&factory{sv: sv, k: kernel{sv}}}
}

// appOf is the app that owns l's kind. A kind no app claims stays with the
// factory, which runs it as a dev lane, as the kernel's kind switches did.
func (sv *Supervisor) appOf(l *store.Lane) app.App {
	apps := sv.apps()
	for _, a := range apps {
		if slices.Contains(a.Kinds(), l.Pack) {
			return a
		}
	}
	return apps[0]
}

// pollSources polls every app's sources for phase p of the tick.
func (sv *Supervisor) pollSources(p app.Phase) error {
	for _, a := range sv.apps() {
		for _, s := range a.Sources() {
			if s.Phase != p {
				continue
			}
			if err := s.Poll(); err != nil {
				return err
			}
		}
	}
	return nil
}

// take turns an app's step for l into the event's result and the change that
// commits it: the app's change, then the transition the step makes. A step
// back to the worker from verifying uses one of the lane's reject rounds, and
// fails the lane once they are used.
func (sv *Supervisor) take(eventID, runID int64, l *store.Lane, st app.Step, ch app.Change) (string, app.Change, error) {
	result := st.Result
	var counted func()
	if st.Kind == app.BackToWorker && l.State == string(lane.Verifying) {
		reason, feedback := st.Reason, st.Feedback
		st.Detail = reason
		if st.NoRejectLimit || l.VerifyAttempts < sv.cfg.MaxVerifyRejects {
			result = "returned to the worker: " + reason
			counted = func() {
				if !st.NoRejectLimit {
					l.VerifyAttempts++
				}
				l.Feedback = feedback
			}
		} else {
			st.Kind = app.BackToWorkerFinal
			result = "failed verification: " + reason
			counted = func() { l.OutcomeReason, l.Feedback = "failed verification: "+reason, feedback }
		}
	}
	return result, func(tx *sql.Tx) error {
		if ch != nil {
			if err := ch(tx); err != nil {
				return err
			}
		}
		if counted != nil {
			counted()
		}
		return sv.step(tx, l, eventID, runID, st)
	}, nil
}

// step makes the transition st makes from l's state, if any.
func (sv *Supervisor) step(q store.Q, l *store.Lane, eventID, runID int64, st app.Step) error {
	ev, err := app.Transition(st.Kind, lane.State(l.State))
	if err != nil || ev == "" {
		return err
	}
	return sv.move(q, l, ev, lane.Kernel, eventID, runID, st.Detail)
}

// taken is take for a handler: the outcome that commits st for event ev.
func (sv *Supervisor) taken(ev *store.Event, l *store.Lane, st app.Step, ch app.Change, err error) (outcome, error) {
	if err != nil {
		return outcome{}, err
	}
	result, apply, err := sv.take(ev.ID, ev.RunID, l, st, ch)
	return outcome{result, apply}, err
}

// kernel is the services an app gets from the supervisor.
type kernel struct{ sv *Supervisor }

func (k kernel) Now() int64                      { return k.sv.now() }
func (k kernel) Logf(format string, args ...any) { k.sv.logf(format, args...) }
func (k kernel) Context() context.Context        { return k.sv.runCtx() }
func (k kernel) Store() *store.Store             { return k.sv.S }

func (k kernel) Audit(q store.Q, l *store.Lane, runID, eventID int64, action, detail string) error {
	return k.sv.audit(q, l, runID, eventID, action, detail)
}

func (k kernel) Move(q store.Q, l *store.Lane, ev lane.Event, eventID, runID int64, detail string) error {
	return k.sv.move(q, l, ev, lane.Kernel, eventID, runID, detail)
}

func (k kernel) Take(eventID, runID int64, l *store.Lane, st app.Step, ch app.Change) (string, app.Change, error) {
	return k.sv.take(eventID, runID, l, st, ch)
}

func (k kernel) Effect(ctx context.Context, laneID string, e app.Effect) (app.Result, error) {
	return app.RunEffect(ctx, k.sv.S.DB, k.sv.now(), laneID, e)
}

// policy is the app policy that handles decision d, or nil for the kernel's
// own classes.
func (sv *Supervisor) policy(d decision) *app.JudgePolicy {
	for _, a := range sv.apps() {
		for _, p := range a.Policies() {
			if p.Source == d.p.Source && (p.Class == "" || p.Class == d.p.Class) {
				return &p
			}
		}
	}
	return nil
}

// app is d as an app's policy sees it.
func (d decision) app() app.Decision {
	return app.Decision{EventID: d.event, Run: d.run, Lane: d.l, Class: d.p.Class, Source: d.p.Source,
		PRURL: d.p.PRURL, Head: d.p.Head, Occurrence: d.p.Occurrence, Deadline: d.p.Deadline}
}

// decisionOf is an app's decision back as the judge's.
func decisionOf(d app.Decision) decision {
	return decision{l: d.Lane, event: d.EventID, run: d.Run, p: decidePayload{Class: d.Class, Source: d.Source,
		PRURL: d.PRURL, Head: d.Head, Occurrence: d.Occurrence, Deadline: d.Deadline}}
}

// appSubject is an app's subject as the judge settles it.
type appSubject struct{ s app.Subject }

func (a appSubject) stale(eventID int64) (string, func(tx *sql.Tx) error, error) {
	why, c, err := a.s.Stale(eventID)
	return why, c, err
}

func (a appSubject) refuse(v *store.Verdict) (string, string, error) { return a.s.Refuse(v) }

func (a appSubject) act(eventID int64, v *store.Verdict) (string, func(tx *sql.Tx) error, error) {
	result, c, err := a.s.Act(eventID, v)
	return result, c, err
}

func (a appSubject) fallback(eventID int64, v *store.Verdict) (string, func(tx *sql.Tx) error, error) {
	result, c, err := a.s.Fallback(eventID, v)
	return result, c, err
}
