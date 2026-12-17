package supervisor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/venkata91/agent-kernel/internal/devlane"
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
}

func (j *prepJob) ended() bool {
	select {
	case <-j.done:
		return true
	default:
		return false
	}
}

// prepared returns l's ended prep job, and forgets it. Until one ends it
// starts one if none runs, waits for it until the launch pass's PrepWait
// runs out, and returns nil. A job a shutdown stopped is forgotten and
// returns nil too, so the lane stays queued.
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
		return nil
	}
	delete(sv.preps, l.ID)
	if job.stopped || sv.runCtx().Err() != nil {
		return nil
	}
	return job
}

func (sv *Supervisor) startPrep(l *store.Lane) *prepJob {
	ctx, cancel := context.WithCancel(sv.runCtx())
	job := &prepJob{cancel: cancel, done: make(chan struct{})}
	sv.preps[l.ID] = job
	id, repo, wt, branch, base, start, pr := l.ID, l.Repo, l.Worktree, l.Branch, l.BaseBranch, l.StartAt, l.PR
	hook := sv.beforePrep
	timeout := sv.cfg.PrepTimeout
	go func() {
		defer close(job.done)
		defer cancel()
		// A hung fetch would hold the repo's fetch lock for every lane.
		gctx, gcancel := context.WithTimeout(ctx, timeout)
		defer gcancel()
		defer func() {
			if job.stopped = ctx.Err() != nil; !job.stopped && job.why != "" && gctx.Err() != nil {
				job.why = fmt.Sprintf("making the worktree took over %v (ak supervise -prep-timeout); retry the lane", timeout)
			}
		}()
		ctx := gctx
		if hook != nil {
			hook(ctx, id)
		}
		// The kernel fetches it, so the worker needs no forge access.
		if pr > 0 && start == "" {
			head, err := devlane.FetchPR(ctx, repo, branch, pr)
			if err != nil {
				job.why = fmt.Sprintf("PR #%d: %v", pr, err)
				return
			}
			job.head, start = head, head
		}
		if err := devlane.EnsureWorktree(ctx, repo, wt, branch, base, start); err != nil {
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
