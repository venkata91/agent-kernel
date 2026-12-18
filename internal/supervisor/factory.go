package supervisor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/venkata91/agent-kernel/internal/app"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// factory is today's dev code as an app: dev, report and review lanes, their
// checks, review, delivery and PR following. It still lives in this package
// and in devlane; moving it out is phase 3 of docs/design/kernel-app-split.md.
type factory struct {
	sv *Supervisor
	k  app.Kernel
}

var _ app.App = (*factory)(nil)

func (f *factory) Name() string { return "factory" }

func (f *factory) Kinds() []string {
	return []string{lane.KindDev, lane.KindReport, lane.KindReview, lane.KindJudge}
}

func (f *factory) Profile(l *store.Lane) app.Profile {
	switch l.Pack {
	case lane.KindReport:
		return app.Profile{Priority: 2, Nudge: ReportNudgeText, Memory: true}
	case lane.KindReview:
		return app.Profile{Priority: 1, Nudge: ReviewNudgeText}
	case lane.KindJudge:
		return app.Profile{Priority: 0, Nudge: JudgeNudgeText, QuickNudge: true}
	}
	return app.Profile{Priority: 2, Nudge: NudgeText, Memory: true, Finish: true}
}

func (f *factory) Acquire(_ context.Context, l *store.Lane) error {
	sv := f.sv
	if l.Pack == lane.KindJudge {
		return nil // a judge works in an empty dir of its run
	}
	if why := sv.originMoved(l); why != "" {
		return app.Refuse("%s, then retry the lane", why)
	}
	job := sv.prepared(l)
	if job == nil {
		return errPreparing
	}
	// Once fetched, the lane keeps that commit as its start.
	if job.head != "" && l.StartAt == "" {
		l.StartAt = job.head
		if err := store.SaveLane(sv.S.DB, l, sv.now()); err != nil {
			return err
		}
	}
	if job.why != "" {
		return app.Refuse("%s", job.why)
	}
	// Saved now: a launch that dies before its run is recorded leaves the
	// worktree, and cleanup must know it is there.
	l.WorktreeState = "present"
	return store.SaveLane(sv.S.DB, l, sv.now())
}

func (f *factory) Launch(_ context.Context, l *store.Lane, r app.Run) (app.LaunchPlan, error) {
	if l.Pack == lane.KindJudge {
		// Its prompt holds all it reads, so it gets an empty dir, no
		// worktree, and no built-in tools to look further. Each run has a
		// new dir, so it starts a fresh session too.
		js, err := worker.ParseJudgeSpec(l)
		if err != nil {
			return app.LaunchPlan{}, app.Refuse("%s", err.Error())
		}
		return app.LaunchPlan{Brief: devlane.BriefPR(l, r.Incarnation, r.Answered, r.Unread, r.Memory, "", nil),
			Workdir: filepath.Join(r.Dir, "work"), Model: js.Model, NoTools: true, Tools: js.Tools(), Fresh: true}, nil
	}
	prDir := ""
	if l.PR > 0 {
		prDir = filepath.Join(r.Dir, devlane.PRPackDir)
		if err := f.sv.writePRPack(l, prDir); err != nil {
			return app.LaunchPlan{}, app.Refuse("PR #%d context: %v", l.PR, err)
		}
	}
	return app.LaunchPlan{Brief: devlane.BriefPR(l, r.Incarnation, r.Answered, r.Unread, r.Memory, prDir, r.Unblocked)}, nil
}

// Finish takes a worker's claim that it finished: deliver the change, or
// confirm there is none to deliver.
func (f *factory) Finish(_ context.Context, l *store.Lane, c app.Completion) (app.Step, app.Change, error) {
	sv := f.sv
	ev := &store.Event{ID: c.EventID, RunID: c.RunID, LaneID: l.ID}
	// The event goes dead, not the lane, so restoring the remote and
	// redriving delivers without a new run.
	if why := sv.originMoved(l); why != "" {
		return app.Step{}, nil, errors.New(why + ", then redrive the delivery")
	}
	// Infrastructure errors return as errors, so the event retries with
	// backoff and goes dead for the captain to redrive.
	if !c.NoChange {
		if l.VerifyStep != "" {
			return app.Step{}, nil, reject("lane is waiting on its %s", l.VerifyStep)
		}
		// An event queued by an older ak carries the summary; later ones
		// find it on the lane.
		return sv.advance(ev, l, firstOf(c.Summary, l.Summary))
	}
	if l.FollowRound != "" {
		return sv.followNoChange(l, c.Summary)
	}
	rej, err := devlane.ConfirmNoChange(l)
	if err != nil {
		return app.Step{}, nil, err
	}
	if rej.Feedback != "" {
		return sv.verifyReject(l, rej.Feedback, rej.Reason)
	}
	return app.Step{Kind: app.NoChange, Result: "no change needed", Detail: c.Summary}, func(*sql.Tx) error {
		l.Report, l.Feedback = c.Summary, ""
		return nil
	}, nil
}

// Observe takes the kernel events the factory's own work queues: checks
// that ended, a review lane that ended, and a merged PR's cleanup.
func (f *factory) Observe(_ context.Context, l *store.Lane, e app.Event) (app.Step, app.Change, error) {
	switch e.Type {
	case "kernel.checked":
		return f.sv.checked(e.Stored, l)
	case "kernel.reviewed":
		return f.sv.reviewed(e.Stored, l)
	case "kernel.cleanup":
		return f.sv.mergedCleanup(e.Stored, l)
	}
	return app.Step{}, nil, fmt.Errorf("factory: no observer for %s", e.Type)
}

// Transition resets review attempts on retry and notifies a review's parent
// when that review stops.
func (f *factory) Transition(q store.Q, l *store.Lane, from, to lane.State) error {
	if to == lane.Queued && (from == lane.Failed || from == lane.Cancelled) {
		resetReviewBudget(l)
		if err := store.SaveLane(q, l, f.sv.now()); err != nil {
			return err
		}
	}
	return f.sv.reviewEnded(q, l)
}

// Stop stops the lane's checks, delivery and review for a pause or cancel.
// A cancel notes what a delivery left behind.
func (f *factory) Stop(_ context.Context, l *store.Lane, ev lane.Event, eventID int64) (app.Stopped, error) {
	sv := f.sv
	if err := sv.stopPrep(l.ID); err != nil {
		// Still cancelled: the lane stops, and the sweep forgets the job.
		sv.logf("stop %s: %v", l.ID, err)
	}
	sv.stopChecks(l.ID)
	sv.stopDeliveries(l.ID)
	drop, err := sv.dropCurrentReview(eventID, l, "the lane it reviews: "+string(ev)+" by captain")
	if err != nil {
		return app.Stopped{}, err
	}
	var s app.Stopped
	if ev == lane.Cancel {
		// From the effect rows, not the job: a delivery that failed after it
		// pushed or opened a PR may be backing off, or dead, with no job. A
		// paused lane was never verifying, so it had no delivery.
		effs, err := store.LaneEffects(sv.S.DB, l.ID)
		if err != nil {
			return app.Stopped{}, err
		}
		s.Note = leftBehind(effs, l.Branch)
	}
	s.Change = func(tx *sql.Tx) error {
		if drop != nil {
			if err := drop(tx); err != nil {
				return err
			}
		}
		if ev == lane.Cancel {
			l.VerifyStep = ""
		}
		return nil
	}
	return s, nil
}

// Release removes the lane's worktree: once the guards show nothing would be
// lost, or with force, the branch too.
func (f *factory) Release(_ context.Context, l *store.Lane, force bool) (string, error) {
	if err := f.sv.stopPrep(l.ID); err != nil {
		return "", reject("%v; try again", err)
	}
	if !force {
		return f.sv.cleanWorktree(l)
	}
	if err := devlane.RemoveWorktree(l.Repo, l.Worktree, l.Branch, true); errors.Is(err, devlane.ErrWontRemove) {
		// The detail can name a file the worker made.
		detail := strings.TrimPrefix(err.Error(), devlane.ErrWontRemove.Error()+": ")
		return "", reject("%v (%s); remove %s by hand, then discard again",
			devlane.ErrWontRemove, strconv.Quote(detail), l.Worktree)
	} else if err != nil {
		return "", err
	}
	return "worktree and branch discarded; lane closed", nil
}

// Sources are the factory's background work, polled each tick: deliveries
// that ended, checks to start, and PR reads.
func (f *factory) Sources() []app.Source {
	sv := f.sv
	return []app.Source{
		{Name: "deliveries", Phase: app.BeforeEvents, Poll: sv.finishDeliveries},
		{Name: "checks", Phase: app.AfterEvents, Poll: sv.startChecks},
		{Name: "forge", Phase: app.AfterRuns, Poll: sv.pollForge},
	}
}

func (f *factory) Close() {
	f.sv.stopDeliveries("")
	f.sv.stopAllChecks()
	f.sv.stopForge()
}

// Policies settle forge decisions and a review's findings by rule, and a
// review's verdict as the lane's next step.
func (f *factory) Policies() []app.JudgePolicy {
	sv := f.sv
	return []app.JudgePolicy{
		{Source: SourceForge, Rule: func(d app.Decision) (store.Verdict, bool, error) {
			v, err := sv.forgeRule(decisionOf(d))
			return v, err == nil, err
		}},
		{Class: ClassReviewDone, Rule: func(d app.Decision) (store.Verdict, bool, error) {
			sevs, err := sv.reviewSeverities(decisionOf(d))
			if err != nil {
				return store.Verdict{}, false, err
			}
			v, ok := reviewRule(sevs)
			return v, ok, nil
		}, Subject: func(d app.Decision) (app.Subject, error) {
			l := *d.Lane
			c, err := store.GetLane(sv.S.DB, d.Occurrence)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, err
			}
			return &reviewSubject{sv: sv, k: f.k, d: decisionOf(d), l: &l, c: c}, nil
		}},
	}
}
