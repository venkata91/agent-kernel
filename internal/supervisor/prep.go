package supervisor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
)

// errPreparing is a launch waiting on its lane's worktree, which a prepJob
// makes off the tick. The lane holds a slot meanwhile.
var errPreparing = errors.New("the worktree is being prepared")

// prepJob fetches a queued lane's PR head and makes its worktree off the
// tick. A worktree add on a big repo takes most of a minute, and the tick
// must not wait that long for each of 20 lanes. The job touches only git:
// the tick saves what it found when the lane next launches.
type prepJob struct {
	cancel context.CancelFunc
	done   chan struct{}
	head   string // the PR head fetched, "" if none was
	why    string // why the launch is refused, "" if the worktree is ready
	// stopped is the job's context ending before it did, as a shutdown
	// does. Its failure says nothing about the lane.
	stopped bool
	// noted is set once the lane's audit says it is preparing, which status
	// shows. Only the tick reads or sets it.
	noted bool
	began time.Time
}

func (j *prepJob) ended() bool {
	select {
	case <-j.done:
		return true
	default:
		return false
	}
}

// ActionPrep audits a queued lane whose worktree is still being prepared
// when the launch pass's PrepWait runs out, and ActionPrepOver the end of
// that prep. Status reads them through Preparing, so the captain sees
// "preparing worktree" and not a wait for a slot.
const (
	ActionPrep     = "worktree_prep"
	ActionPrepOver = "worktree_prep_over"
)

// Preparing returns when the queued lane's worktree prep began, or 0 if none
// is under way.
func Preparing(q store.Q, laneID string) (int64, error) {
	rows, err := store.SinceMove(q, laneID, ActionPrep, ActionPrepOver)
	var since int64
	for _, r := range rows {
		if since = 0; r.Action == ActionPrep {
			since = r.At
		}
	}
	return since, err
}

// PrepActivity is a queued lane's activity while its worktree is prepared
// since then.
func PrepActivity(since, now int64) string {
	d := max(now-since, 0)
	if d < 60 {
		return fmt.Sprintf("preparing worktree for %ds", d)
	}
	return fmt.Sprintf("preparing worktree for %dm", d/60)
}

// prepared returns l's ended prep job, and forgets it. Until one ends it
// starts one if none runs, waits for it until the launch pass's PrepWait
// runs out, and returns nil. A job a shutdown stopped is forgotten and
// returns nil too, so the lane stays queued. A job that outlasts PrepWait
// is audited as preparing, and its end as well.
func (sv *Supervisor) prepared(l *store.Lane) *prepJob {
	job := sv.preps[l.ID]
	if job == nil {
		job = sv.startPrep(l)
	}
	if wait := time.Until(sv.prepUntil); wait > 0 && !job.ended() {
		t := time.NewTimer(wait)
		select {
		case <-job.done:
		case <-t.C:
		}
		t.Stop()
	}
	if !job.ended() {
		sv.notePrep(l, job)
		return nil
	}
	delete(sv.preps, l.ID)
	stopped := job.stopped || sv.runCtx().Err() != nil
	if job.noted {
		detail := "worktree ready after " + since(job.began)
		switch {
		case stopped:
			detail = "worktree prep stopped by a shutdown after " + since(job.began)
		case job.why != "":
			detail = "worktree prep failed after " + since(job.began)
		}
		// Only status reads it, so a failed write doesn't hold up the launch.
		// A lane that stays queued keeps showing as preparing until the next
		// prep of it, or a restart, ends that.
		if err := sv.audit(sv.S.DB, l, l.CurrentRunID, 0, ActionPrepOver, detail); err != nil {
			sv.logf("lane %s: auditing the end of its worktree prep: %v", l.ID, err)
		}
	}
	if stopped {
		return nil
	}
	return job
}

// notePrep audits l as preparing its worktree, once per job. Only status
// reads it, so a failed write is logged, not returned, and the next launch
// pass tries again.
func (sv *Supervisor) notePrep(l *store.Lane, job *prepJob) {
	if job.noted {
		return
	}
	if err := sv.audit(sv.S.DB, l, l.CurrentRunID, 0, ActionPrep, "preparing the worktree"); err != nil {
		sv.logf("lane %s: auditing its worktree prep: %v", l.ID, err)
		return
	}
	job.noted = true
}

// since is how long ago t was, to a tenth of a second.
func since(t time.Time) string { return time.Since(t).Round(100 * time.Millisecond).String() }

// endStalePreps ends the preparing status of queued lanes whose prep a
// supervisor that died left behind. No prep runs yet in this one. Only
// status reads it, so a failure is logged and startup goes on. The lane
// then shows as preparing until its prep in this supervisor ends.
func (sv *Supervisor) endStalePreps() {
	lanes, err := store.ListLanes(sv.S.DB, string(lane.Queued))
	if err != nil {
		sv.logf("ending stale worktree prep status: %v", err)
		return
	}
	for i := range lanes {
		l := &lanes[i]
		at, err := Preparing(sv.S.DB, l.ID)
		if err == nil && at != 0 {
			err = sv.audit(sv.S.DB, l, l.CurrentRunID, 0, ActionPrepOver,
				"the supervisor restarted before the worktree was ready; it is prepared again")
		}
		if err != nil {
			sv.logf("lane %s: ending its stale worktree prep status: %v", l.ID, err)
		}
	}
}

func (sv *Supervisor) startPrep(l *store.Lane) *prepJob {
	ctx, cancel := context.WithCancel(sv.runCtx())
	job := &prepJob{cancel: cancel, done: make(chan struct{}), began: time.Now()}
	sv.preps[l.ID] = job
	req := devlane.Acquire{Lane: l.ID, Repo: l.Repo, Dir: l.Worktree, Branch: l.Branch, Base: l.BaseBranch, Start: l.StartAt}
	id, pr := l.ID, l.PR
	provider := devlane.ProviderFor(l)
	hook := sv.beforePrep
	timeout := sv.cfg.PrepTimeout
	// Logged from the job's goroutine, which sv.logf allows.
	step := devlane.Step(func(name string) func(error) {
		began := time.Now()
		sv.logf("lane %s: %s started", id, name)
		return func(err error) {
			if err != nil {
				sv.logf("lane %s: %s failed after %s: %v", id, name, since(began), err)
				return
			}
			sv.logf("lane %s: %s done in %s", id, name, since(began))
		}
	})
	req.Step = step
	go func() {
		defer close(job.done)
		defer cancel()
		done := step("worktree prep (" + provider.Name() + ")")
		// A hung fetch would hold the repo's fetch lock for every lane.
		gctx, gcancel := context.WithTimeout(ctx, timeout)
		defer gcancel()
		defer func() {
			if job.stopped = ctx.Err() != nil; !job.stopped && job.why != "" && gctx.Err() != nil {
				job.why = fmt.Sprintf("making the worktree took over %v (ak supervise -prep-timeout); retry the lane", timeout)
			}
			if job.why != "" {
				done(errors.New(job.why))
			} else {
				done(nil)
			}
		}()
		ctx := gctx
		if hook != nil {
			hook(ctx, id)
		}
		// The kernel fetches it, so the worker needs no forge access.
		if pr > 0 && req.Start == "" {
			var head string
			err := step.Run(fmt.Sprintf("fetch PR #%d", pr), func() (err error) {
				head, err = devlane.FetchPR(ctx, req.Repo, req.Branch, pr)
				return err
			})
			if err != nil {
				job.why = fmt.Sprintf("PR #%d: %v", pr, err)
				return
			}
			job.head, req.Start = head, head
		}
		if _, err := provider.Acquire(ctx, req); err != nil {
			job.why = "worktree: " + err.Error()
		}
	}()
	return job
}

// prepStopWait bounds how long the tick waits for a cancelled prep's git to
// exit. Every git call in a prep stops with its context, so only git stuck
// where no signal reaches it, as on a hung disk, takes this long.
var prepStopWait = 10 * time.Second

// sweepPreps cancels the prep jobs of lanes that left the queue, and forgets
// them once they end. Their results are dropped.
func (sv *Supervisor) sweepPreps(queued []store.Lane) {
	in := map[string]bool{}
	for i := range queued {
		in[queued[i].ID] = true
	}
	for id, job := range sv.preps {
		if !in[id] {
			job.cancel()
			if job.ended() {
				delete(sv.preps, id)
			}
		}
	}
}

// stopPrep stops lane id's prep job, if any, and waits for it to end, so
// nothing writes the worktree after. git removes a worktree it was still
// making. A job that doesn't end within prepStopWait is an error. It stays
// cancelled, holding its slot, until the sweep finds it ended.
func (sv *Supervisor) stopPrep(id string) error {
	job := sv.preps[id]
	if job == nil {
		return nil
	}
	job.cancel()
	t := time.NewTimer(prepStopWait)
	defer t.Stop()
	select {
	case <-job.done:
		delete(sv.preps, id)
		return nil
	case <-t.C:
		return fmt.Errorf("git making lane %s's worktree didn't stop within %v", id, prepStopWait)
	}
}

// stopPreps stops every prep job, waiting at most prepStopWait in all.
func (sv *Supervisor) stopPreps() {
	for _, job := range sv.preps {
		job.cancel()
	}
	t := time.NewTimer(prepStopWait)
	defer t.Stop()
	for id, job := range sv.preps {
		select {
		case <-job.done:
		case <-t.C:
			sv.logf("git making lane %s's worktree didn't stop within %v", id, prepStopWait)
			return
		}
	}
}
