package supervisor

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
)

// Verification steps a verifying lane waits on; see store.Lane.VerifyStep.
const (
	StepChecks = "checks"
	StepReview = "review"
)

// plan is what verification runs for l.
func (sv *Supervisor) plan(l *store.Lane) (devlane.Plan, error) { return CheckPlan(sv.cfg.Home, l) }

// CheckPlan is what verification would run for l now: the lane's settings
// over the repo's (in AK_HOME), else what its worktree shows, or before it
// has one, the repo checkout.
func CheckPlan(home string, l *store.Lane) (devlane.Plan, error) {
	rc, err := devlane.LoadRepoConfig(home, l.Repo)
	if err != nil {
		return devlane.Plan{}, err
	}
	dir := l.Worktree
	if !HasWorktree(l) {
		dir = l.Repo
	}
	return devlane.Resolve(rc, devlane.LaneChecks{Checks: l.Checks, NoChecks: l.NoChecks, Review: l.Review}, dir), nil
}

// ChecksText says in one line which checks l runs before delivery, and why.
func ChecksText(home string, l *store.Lane) string {
	p, err := CheckPlan(home, l)
	if err != nil {
		return "unknown: " + err.Error()
	}
	s := p.Describe()
	if !HasWorktree(l) && (strings.HasPrefix(p.Source, "detected") || p.Source == "none detected") {
		s += "; found in the repo checkout now, and looked for again in the lane's worktree when it verifies"
	}
	switch {
	case p.Review && l.Review == "on":
		s += "; then a review by a fresh worker (asked for this lane)"
	case p.Review:
		s += "; then a review by a fresh worker (on for this repo)"
	case l.Review == "off":
		s += "; no review (turned off for this lane)"
	}
	return s
}

// laneChecks is l's own check and review settings, for the audit trail.
func laneChecks(l *store.Lane) string {
	s := "auto"
	switch {
	case l.NoChecks:
		s = "off"
	case len(l.Checks) > 0:
		s = strings.Join(l.Checks, "; ")
	}
	return s + ", review " + firstOf(l.Review, "repo")
}

// LastCheckLog is the newest checks log among runs, or "".
func LastCheckLog(home string, runs []store.Run) string {
	for i := len(runs) - 1; i >= 0; i-- {
		p := filepath.Join(RunDir(home, runs[i].LaneID, runs[i].Incarnation), devlane.CheckLog)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// setChecks changes l's own check and review settings. Checks already
// running are stopped and started again with the new ones; a review already
// running is stopped if the review is now off.
func (sv *Supervisor) setChecks(ev *store.Event, l *store.Lane, c Command) (outcome, error) {
	if err := VerifyOptions(&c, true); err != nil {
		return outcome{}, reject("%v", err)
	}
	switch {
	case l.Pack == lane.KindReport:
		return outcome{}, reject("lane %s is a report; it delivers nothing, so it runs no checks", l.ID)
	case l.State == string(lane.Done) || l.State == string(lane.Closed):
		return outcome{}, reject("lane %s is %s; its checks are over", l.ID, l.State)
	}
	checks := len(c.Checks) > 0 || c.NoChecks || c.Auto
	switch {
	case c.Auto:
		l.Checks, l.NoChecks = nil, false
	case c.NoChecks:
		l.Checks, l.NoChecks = nil, true
	case len(c.Checks) > 0:
		l.Checks, l.NoChecks = c.Checks, false
	}
	if checks {
		// Checks that passed under the old setting don't count for the new one.
		l.CheckedHead = ""
	}
	if c.Review != "" {
		l.Review = c.Review
		if c.Review == ReviewRepo {
			l.Review = ""
		}
	}
	p, err := sv.plan(l)
	if err != nil {
		return outcome{}, err
	}
	verifying := l.State == string(lane.Verifying)
	restart := verifying && ((checks && l.VerifyStep == StepChecks) || (!p.Review && l.VerifyStep == StepReview))
	var drop func(tx *sql.Tx) error
	if restart {
		sv.stopChecks(l.ID)
		if drop, err = sv.dropCurrentReview(ev.ID, l, "the lane's settings changed"); err != nil {
			return outcome{}, err
		}
	}
	result := "checks: " + ChecksText(sv.cfg.Home, l)
	if restart {
		result += fmt.Sprintf("; the running %s stopped, and verification goes on with these settings", l.VerifyStep)
	}
	return outcome{result, then(drop, func(tx *sql.Tx) error {
		if restart {
			l.VerifyStep = ""
			l.VerifyRound++
		}
		if err := store.SaveLane(tx, l, sv.now()); err != nil {
			return err
		}
		if err := sv.audit(tx, l, l.CurrentRunID, ev.ID, "set_checks", laneChecks(l)); err != nil {
			return err
		}
		if restart {
			return sv.queueDeliver(tx, l)
		}
		return nil
	})}, nil
}

// advance takes a verifying lane whose worker reported complete one step on:
// the worktree's own checks, then the repo's checks, then delivery. A step
// that starts saves the lane and returns; its result comes back as an event
// that queues the next kernel.deliver.
func (sv *Supervisor) advance(ev *store.Event, l *store.Lane, summary string) (outcome, error) {
	// One deadline for the fetches, pushes and PR calls: they run inside the
	// tick, and a timed-out delivery fails its event to be retried.
	ctx, cancel := context.WithTimeout(context.Background(), sv.cfg.DeliverTimeout)
	defer cancel()
	head, rej, err := devlane.Precheck(ctx, l)
	if err != nil {
		return outcome{}, err
	}
	if rej != "" {
		return sv.verifyReject(ev, l, rej, rej)
	}
	p, err := sv.plan(l)
	if err != nil {
		return outcome{}, err
	}
	if len(p.Checks) > 0 && l.CheckedHead != checkKey(head, p.Checks) {
		return outcome{"running checks: " + p.Describe(), func(tx *sql.Tx) error {
			l.VerifyStep, l.VerifyHead = StepChecks, head
			l.VerifyRound++
			if err := store.SaveLane(tx, l, sv.now()); err != nil {
				return err
			}
			return sv.audit(tx, l, ev.RunID, ev.ID, "checks_started", p.Describe())
		}}, nil
	}
	if p.Review && l.ReviewedHead != head {
		return sv.startReview(ev, l, head)
	}
	d, err := devlane.Deliver(ctx, sv.S, sv.now(), l, sv.cfg.Forge, summary)
	if err != nil {
		return outcome{}, err
	}
	if d.Reject != "" {
		return sv.verifyReject(ev, l, d.Reject, d.Reject)
	}
	return outcome{"delivered " + d.Where, func(tx *sql.Tx) error {
		if len(p.Checks) == 0 {
			if err := sv.audit(tx, l, ev.RunID, ev.ID, "checks_skipped", p.Describe()); err != nil {
				return err
			}
		}
		l.PRURL, l.Feedback, l.VerifyStep = d.PRURL, "", ""
		return sv.move(tx, l, lane.VerifyPass, lane.Kernel, ev.ID, ev.RunID, d.Where+" at "+d.Head)
	}}, nil
}

// verifyReject returns a verifying lane to its worker with feedback, or past
// the bound fails it, keeping the feedback as the evidence. reason is the
// one-line cause for the audit trail and the failed lane.
func (sv *Supervisor) verifyReject(ev *store.Event, l *store.Lane, feedback, reason string) (outcome, error) {
	l.VerifyStep = ""
	if l.VerifyAttempts < sv.cfg.MaxVerifyRejects {
		return outcome{"returned to the worker: " + reason, func(tx *sql.Tx) error {
			l.VerifyAttempts++
			l.Feedback = feedback
			return sv.move(tx, l, lane.VerifyReject, lane.Kernel, ev.ID, ev.RunID, reason)
		}}, nil
	}
	return outcome{"failed verification: " + reason, func(tx *sql.Tx) error {
		l.OutcomeReason, l.Feedback = "failed verification: "+reason, feedback
		return sv.move(tx, l, lane.VerifyRejectFinal, lane.Kernel, ev.ID, ev.RunID, reason)
	}}, nil
}

// queueDeliver queues the next kernel.deliver for l's current run after a
// verification step. Each round has its own, so an earlier round's never
// stands in for it.
func (sv *Supervisor) queueDeliver(tx *sql.Tx, l *store.Lane) error {
	_, _, err := store.InsertEvent(tx, sv.now(), store.NewEvent{Source: "kernel", Type: "kernel.deliver", LaneID: l.ID,
		RunID: l.CurrentRunID, DedupKey: fmt.Sprintf("deliver:%s:%d:r%d", l.ID, l.CurrentRunID, l.VerifyRound),
		Payload: deliverPayload{Summary: l.Summary}})
	return err
}

// checkedPayload is how a lane's checks went.
type checkedPayload struct {
	Round  int                 `json:"round"`
	Head   string              `json:"head"`
	Key    string              `json:"key"` // checkKey of the head and the commands run
	Result devlane.CheckResult `json:"result"`
	Error  string              `json:"error,omitempty"` // the checks could not run at all
}

func (sv *Supervisor) checked(ev *store.Event) (outcome, error) {
	l, err := store.GetLane(sv.S.DB, ev.LaneID)
	if err != nil {
		return outcome{}, err
	}
	var p checkedPayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return outcome{}, reject("bad payload: %v", err)
	}
	if l.State != string(lane.Verifying) || l.VerifyStep != StepChecks || l.VerifyRound != p.Round || ev.RunID != l.CurrentRunID {
		return outcome{}, reject("stale: checks of round %d; the lane is %s, step %q, round %d", p.Round, l.State,
			l.VerifyStep, l.VerifyRound)
	}
	ran := p.Result.Command != ""
	if p.Error != "" || p.Result.Missing != "" {
		// Not the worker's to fix: fail the lane at once, for the captain to
		// fix the cause and retry.
		why := p.Result.Summary()
		if p.Error != "" {
			why = p.Error
			if ran {
				why += "; before that, " + p.Result.Summary()
			}
		}
		return outcome{"checks could not run: " + why, func(tx *sql.Tx) error {
			l.VerifyStep = ""
			l.OutcomeReason = "checks could not run: " + why
			if ran {
				l.Feedback = p.Result.Feedback()
			}
			return sv.move(tx, l, lane.VerifyRejectFinal, lane.Kernel, ev.ID, ev.RunID, l.OutcomeReason)
		}}, nil
	}
	if !p.Result.Passed {
		return sv.verifyReject(ev, l, p.Result.Feedback(), p.Result.Summary())
	}
	return outcome{p.Result.Summary(), func(tx *sql.Tx) error {
		l.CheckedHead, l.VerifyStep = p.Key, ""
		if err := store.SaveLane(tx, l, sv.now()); err != nil {
			return err
		}
		if err := sv.audit(tx, l, ev.RunID, ev.ID, "checks_passed", p.Result.Summary()); err != nil {
			return err
		}
		return sv.queueDeliver(tx, l)
	}}, nil
}

// checkKey names a pass of checks cmds on commit head, so a pass counts only
// for the same commit and the same commands.
func checkKey(head string, cmds []string) string {
	h := sha256.Sum256([]byte(strings.Join(cmds, "\x00")))
	return head + " " + hex.EncodeToString(h[:6])
}

// checkJob is a lane's checks running in the background. It stays in
// sv.checks after it ends, until its lane moves on, so a result the tick has
// not handled yet does not start the same checks again.
type checkJob struct {
	round  int
	cancel context.CancelFunc
	done   chan struct{}
}

func (j *checkJob) ended() bool {
	select {
	case <-j.done:
		return true
	default:
		return false
	}
}

// startChecks starts the checks of each verifying lane that waits on them and
// has none for its round: just asked for, or left by a supervisor that
// stopped. They run off the tick, which must not wait minutes for a test
// suite. Checks of a lane that moved on are stopped, and the lane's next ones
// wait for them to end.
func (sv *Supervisor) startChecks() error {
	lanes, err := store.ListLanes(sv.S.DB, string(lane.Verifying))
	if err != nil {
		return err
	}
	want := map[string]*store.Lane{}
	for i := range lanes {
		if lanes[i].VerifyStep == StepChecks {
			want[lanes[i].ID] = &lanes[i]
		}
	}
	sv.checksMu.Lock()
	defer sv.checksMu.Unlock()
	for id, job := range sv.checks {
		if l := want[id]; l != nil && l.VerifyRound == job.round {
			continue
		}
		job.cancel()
		if job.ended() {
			delete(sv.checks, id)
		}
	}
	for id, l := range want {
		if sv.checks[id] != nil {
			continue
		}
		r, err := store.GetRun(sv.S.DB, l.CurrentRunID)
		if err != nil {
			return err
		}
		sv.runChecks(l, filepath.Join(sv.runDir(l.ID, r.Incarnation), devlane.CheckLog))
	}
	return nil
}

// runChecks starts l's checks; sv.checksMu is held.
func (sv *Supervisor) runChecks(l *store.Lane, logPath string) {
	// The head advance saw: a check that committed before a crash must not
	// move it.
	head, perr := l.VerifyHead, error(nil)
	if head == "" {
		head, perr = devlane.Head(l.Worktree)
	}
	// Detection reads the worktree, which checks cut off by a crash may have
	// changed.
	var p devlane.Plan
	if perr == nil {
		_, perr = devlane.ResetTo(l.Worktree, head)
	}
	if perr == nil {
		p, perr = sv.plan(l)
	}
	ctx, cancel := context.WithCancel(context.Background())
	job := &checkJob{round: l.VerifyRound, cancel: cancel, done: make(chan struct{})}
	sv.checks[l.ID] = job
	sv.logf("lane %s: running checks: %s", l.ID, p.Describe())
	go func() {
		defer close(job.done)
		defer cancel()
		out := checkedPayload{Round: l.VerifyRound, Head: head, Key: checkKey(head, p.Checks)}
		var err error
		switch {
		case perr != nil:
			err = perr
		default:
			out.Result, err = devlane.RunLaneChecks(ctx, l.Worktree, head, p.Checks, logPath, p.Timeout)
		}
		if ctx.Err() != nil {
			return // stopped: the lane moved on, or the supervisor is closing
		}
		if err != nil {
			out.Error = err.Error()
		}
		if _, _, err := store.InsertEvent(sv.S.DB, sv.now(), store.NewEvent{Source: "kernel", Type: "kernel.checked",
			LaneID: l.ID, RunID: l.CurrentRunID, DedupKey: fmt.Sprintf("checked:%s:%d", l.ID, l.VerifyRound),
			Payload: out}); err != nil {
			sv.logf("lane %s: checks result lost, so they run again: %v", l.ID, err)
			sv.checksMu.Lock()
			if sv.checks[l.ID] == job {
				delete(sv.checks, l.ID)
			}
			sv.checksMu.Unlock()
		}
	}()
}

// stopChecks stops lane id's checks, if any run, and waits for them to end,
// so nothing writes in the worktree after.
func (sv *Supervisor) stopChecks(id string) {
	sv.checksMu.Lock()
	job := sv.checks[id]
	delete(sv.checks, id)
	sv.checksMu.Unlock()
	if job != nil {
		job.cancel()
		<-job.done
	}
}

func (sv *Supervisor) stopAllChecks() {
	sv.checksMu.Lock()
	ids := make([]string, 0, len(sv.checks))
	for id := range sv.checks {
		ids = append(ids, id)
	}
	sv.checksMu.Unlock()
	for _, id := range ids {
		sv.stopChecks(id)
	}
}

// VerifyActivity says what a verifying lane waits on.
func VerifyActivity(l *store.Lane) string {
	switch l.VerifyStep {
	case StepChecks:
		return "running checks"
	case StepReview:
		return "in review by lane " + l.ReviewLane
	}
	return "delivering"
}
