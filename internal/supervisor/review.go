package supervisor

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/app"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// A review runs in a lane of its own: a fresh worker session in a worktree
// at the commit under review, told the task and nothing of how the change was
// made. Its verdict comes back to the lane it reviews as kernel.reviewed.

// startReview starts a review of l at head.
func (sv *Supervisor) startReview(ev *store.Event, l *store.Lane, head string) (app.Step, app.Change, error) {
	rc, err := devlane.LoadRepoConfig(sv.S.DB, l.Repo)
	if err != nil {
		return app.Step{}, nil, err
	}
	models, limit, rotating, err := sv.defaults.reviewRotation(l, rc, firstOf(l.Harness, sv.cfg.Adapter.Name()))
	if err != nil {
		return app.Step{}, nil, err
	}
	if rotating && len(l.ReviewCycle.History)-l.ReviewCycle.Since >= limit {
		return sv.reviewLimit(l, head, limit, nil)
	}
	reviewer := models[l.ReviewCycle.Next%len(models)]
	if l.ReviewCycle.Retry && len(l.ReviewCycle.History) > 0 {
		last := l.ReviewCycle.History[len(l.ReviewCycle.History)-1]
		reviewer = store.ReviewModel{Model: last.Model, Harness: last.Harness, Effort: last.Effort}
	}
	round := max(l.ReviewCycle.Started, l.VerifyRound) + 1
	id := fmt.Sprintf("%s-r%d", l.ID, round)
	delta := ""
	if n := len(l.ReviewCycle.History); n > 0 {
		delta = l.ReviewCycle.History[n-1].Head
	}
	c := &store.Lane{ID: id, Pack: lane.KindReview, Title: clipLine("review: "+l.Title, 72), Task: l.Task,
		Repo: l.Repo, BaseBranch: l.BaseBranch, Branch: "ak/" + id, Worktree: filepath.Join(sv.cfg.Home, "worktrees", id),
		WorktreeState: "none", Delivery: devlane.DeliverNone, CreatedAt: sv.now(), ReviewOf: l.ID, StartAt: head,
		Severities: rotating || sv.judgeConfig(l).Severities(), Harness: reviewer.Harness, Model: reviewer.Model,
		ReasoningEffort: reviewer.Effort, ReviewDelta: delta}
	if rotating {
		c.ReviewCycle.Models, c.ReviewCycle.Rounds = models, limit
	}
	return app.Step{Kind: app.Wait, Result: "review started in lane " + id}, func(tx *sql.Tx) error {
		if !l.ReviewCycle.Retry {
			l.ReviewCycle.Next++
		}
		l.VerifyStep, l.ReviewLane = StepReview, id
		l.ReviewCycle.Started = round
		l.VerifyRound++
		if err := store.SaveLane(tx, l, sv.now()); err != nil {
			return err
		}
		if err := store.InsertLane(tx, c); err != nil {
			return err
		}
		if err := sv.move(tx, c, lane.Submit, lane.Kernel, ev.ID, 0, fmt.Sprintf("review of lane %s at %s", l.ID, head)); err != nil {
			return err
		}
		return sv.audit(tx, l, ev.RunID, ev.ID, "review_started",
			fmt.Sprintf("lane %s model %s harness %s effort %s reviews %s", id, reviewer.Model, reviewer.Harness, reviewer.Effort, head))
	}, nil
}

type reviewedPayload struct {
	Review string `json:"review"` // the review lane
}

// reviewEnded tells the reviewed lane that review lane l has stopped: with a
// verdict, or failed, parked or cancelled without one. Called on each move.
func (sv *Supervisor) reviewEnded(q store.Q, l *store.Lane) error {
	if l.ReviewOf == "" {
		return nil
	}
	switch lane.State(l.State) {
	case lane.Done, lane.Failed, lane.Parked, lane.Cancelled:
	default:
		return nil
	}
	p, err := store.GetLane(q, l.ReviewOf)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	_, _, err = store.InsertEvent(q, sv.now(), store.NewEvent{Source: "kernel", Type: "kernel.reviewed", LaneID: p.ID,
		RunID: p.CurrentRunID, DedupKey: "reviewed:" + l.ID, Payload: reviewedPayload{Review: l.ID}})
	return err
}

// reviewed applies a review lane's end to the lane it reviews, and closes the
// review lane.
func (sv *Supervisor) reviewed(ev *store.Event, l *store.Lane) (app.Step, app.Change, error) {
	var p reviewedPayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return app.Step{}, nil, reject("bad payload: %v", err)
	}
	c, err := store.GetLane(sv.S.DB, p.Review)
	if errors.Is(err, store.ErrNotFound) {
		return app.Step{}, nil, reject("no review lane %q", p.Review)
	}
	if err != nil {
		return app.Step{}, nil, err
	}
	state, verdict, findings, why := lane.State(c.State), c.Verdict, c.Report, c.OutcomeReason
	// With severities only blocking findings go back; with none, the review
	// counts as approved.
	blocking := c.Findings[:0:0]
	for _, f := range c.Findings {
		if f.Severity == worker.SevBlocking {
			blocking = append(blocking, f)
		}
	}
	if c.Severities && verdict == worker.VerdictChanges {
		findings = worker.RenderFindings(blocking)
	}
	byWorker, err := ReasonByWorker(sv.S.DB, c)
	if err != nil {
		return app.Step{}, nil, err
	}
	drop, err := sv.dropReview(ev.ID, c, "review over")
	if err != nil {
		return app.Step{}, nil, err
	}
	if l.State != string(lane.Verifying) || l.VerifyStep != StepReview || l.ReviewLane != c.ID || ev.RunID != l.CurrentRunID {
		return app.Step{Kind: app.Wait, Result: "stale: lane " + l.ID + " no longer waits on this review; review lane closed"},
			drop, nil
	}
	if len(c.ReviewCycle.Models) > 0 {
		rc, err := devlane.LoadRepoConfig(sv.S.DB, l.Repo)
		if err != nil {
			return app.Step{}, nil, err
		}
		limit, _, err := sv.defaults.reviewRoundLimit(l, rc)
		if err != nil {
			return app.Step{}, nil, err
		}
		return sv.rotationReviewed(ev, l, c, c.ReviewCycle.Models, limit, drop)
	}
	if c.Verdict == "invalid" {
		// Malformed output gets one retry even on the legacy path; normal
		// legacy findings still use the existing bounce limit.
		return sv.rotationReviewed(ev, l, c, []store.ReviewModel{{Model: c.Model}},
			len(l.ReviewCycle.History)+2, drop)
	}
	l.ReviewCycle.Retry = false
	history := func(tx *sql.Tx) error {
		count := len(blocking)
		fs := c.Findings
		if !c.Severities && verdict == worker.VerdictChanges {
			count = 1
			fs = []store.Finding{{Text: c.Report, Severity: worker.SevBlocking}}
		}
		l.ReviewCycle.History = append(l.ReviewCycle.History, store.ReviewRound{Lane: c.ID,
			Model: c.Model, Harness: c.Harness, Effort: c.ReasoningEffort, Head: c.StartAt, Verdict: verdict,
			Blocking: count, Findings: fs})
		return store.SaveLane(tx, l, sv.now())
	}
	drop = then(drop, history)
	nonBlocking := c.Severities && verdict == worker.VerdictChanges && len(blocking) == 0
	switch {
	case state == lane.Done && verdict == worker.VerdictChanges && sv.judging(l):
		// The judge decides what the findings mean; the lane waits on it.
		return app.Step{Kind: app.Wait, Result: fmt.Sprintf("review by lane %s asked for changes; held for the judge", c.ID)},
			then(drop, func(tx *sql.Tx) error {
				l.VerifyStep = StepJudge
				if err := store.SaveLane(tx, l, sv.now()); err != nil {
					return err
				}
				if err := sv.audit(tx, l, ev.RunID, ev.ID, "review_held",
					fmt.Sprintf("lane %s asked for changes in %s: %s", c.ID, c.StartAt, clipLine(c.Report, 300))); err != nil {
					return err
				}
				return sv.raiseDecision(tx, l, ev.RunID, ClassReviewDone, c.StartAt, c.ID)
			}), nil
	case state == lane.Done && (verdict == worker.VerdictApprove || nonBlocking):
		result, action, said := "review approved by lane "+c.ID, "review_approved", "approved"
		if nonBlocking {
			result, action, said = fmt.Sprintf("review by lane %s found nothing blocking", c.ID), "review_nonblocking",
				"found nothing blocking in"
			findings = c.Report
		}
		return app.Step{Kind: app.Wait, Result: result}, then(drop, func(tx *sql.Tx) error {
			l.ReviewedHead, l.VerifyStep, l.ProceedVerdict = c.StartAt, "", 0
			if err := store.SaveLane(tx, l, sv.now()); err != nil {
				return err
			}
			if err := sv.audit(tx, l, ev.RunID, ev.ID, action,
				fmt.Sprintf("lane %s %s %s: %s", c.ID, said, c.StartAt, clipLine(findings, 300))); err != nil {
				return err
			}
			return sv.queueDeliver(tx, l)
		}), nil
	case state == lane.Done && verdict == worker.VerdictChanges:
		st, ch, err := sv.verifyReject(l, reviewFeedback(findings),
			fmt.Sprintf("review by lane %s asked for changes: %s", c.ID, clipLine(findings, 200)))
		return st, then(drop, ch), err
	}
	ended := string(state)
	if state == lane.Parked {
		// The park reason tells a kernel stale park from a reviewer's own
		// blocked report, which could copy a stale park's words.
		ended += "/" + c.ParkedReason
	}
	reason := fmt.Sprintf("review could not finish: review lane %s ended %s", c.ID, ended)
	switch {
	case !byWorker && adapter.HarnessFix(why) != "":
		// A harness failure a new reviewer would meet again. Its detail can
		// come from the reviewer's hook, so it stays quoted; see reviewerWords.
		reason = fmt.Sprintf("review could not finish: review lane %s could not run: %s", c.ID, why)
	case why != "":
		reason += ": " + why
	}
	return app.Step{Kind: app.BackToWorkerFinal, Result: reason, Detail: reason}, then(drop, func(tx *sql.Tx) error {
		l.VerifyStep, l.OutcomeReason = "", reason
		return nil
	}), nil
}

func reviewFeedback(findings string) string {
	return "A reviewer, a fresh worker that saw only the task and your change, asked for changes:\n\n" + findings +
		"\n\nFix them, commit, and report complete again. The change is reviewed again from scratch."
}

// dropCurrentReview stops l's review, if it waits on one; see dropReview.
func (sv *Supervisor) dropCurrentReview(eventID int64, l *store.Lane, why string) (func(tx *sql.Tx) error, error) {
	if l.VerifyStep != StepReview || l.ReviewLane == "" {
		return nil, nil
	}
	c, err := store.GetLane(sv.S.DB, l.ReviewLane)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return sv.dropReview(eventID, c, why)
}

// dropReview ends review lane c's session and removes its worktree and
// branch, returning the change that closes it.
func (sv *Supervisor) dropReview(eventID int64, c *store.Lane, why string) (func(tx *sql.Tx) error, error) {
	if c.State == string(lane.Closed) {
		return nil, nil
	}
	// A prep still making the worktree would make it again after the removal.
	if err := sv.stopPrep(c.ID); err != nil {
		return nil, err
	}
	r, err := sv.exitCurrent(c)
	if err != nil {
		return nil, err
	}
	if err := devlane.RemoveWorktree(c.Repo, c.Worktree, c.Branch, true); err != nil {
		return nil, err
	}
	return func(tx *sql.Tx) error {
		if r != nil {
			if err := sv.endRun(tx, r, why); err != nil {
				return err
			}
		}
		c.WorktreeState = "removed"
		return sv.move(tx, c, lane.Discard, lane.Kernel, eventID, c.CurrentRunID, why)
	}, nil
}

// then runs a, if any, then b.
func then(a, b func(tx *sql.Tx) error) func(tx *sql.Tx) error {
	if a == nil {
		return b
	}
	return func(tx *sql.Tx) error {
		if err := a(tx); err != nil {
			return err
		}
		if b == nil {
			return nil
		}
		return b(tx)
	}
}
