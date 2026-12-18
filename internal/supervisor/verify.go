package supervisor

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/app"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
)

// Verification steps a verifying lane waits on; see store.Lane.VerifyStep.
const (
	StepChecks = "checks"
	StepReview = "review"
	// StepJudge: the review asked for changes and the judge decides what
	// happens; ReviewLane is still the review it decides on.
	StepJudge = "judge"
	// stepDelivery is a running delivery's step in set_checks' reply; it is
	// never saved.
	stepDelivery = "delivery"
)

// plan is what verification runs for l.
func (sv *Supervisor) plan(l *store.Lane) (devlane.Plan, error) { return CheckPlan(sv.S.DB, l) }

// CheckPlan is what verification would run for l now: the lane's settings
// over the repo's (in the registry), else what its worktree shows, or before
// it has one, the repo checkout.
func CheckPlan(q store.Q, l *store.Lane) (devlane.Plan, error) {
	rc, err := devlane.LoadRepoConfig(q, l.Repo)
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
func ChecksText(q store.Q, l *store.Lane) string {
	p, err := CheckPlan(q, l)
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
	reviewerChanged := hasReviewer(c)
	if len(c.ReviewModels) > 0 {
		l.ReviewCycle.Models = c.ReviewModels
	}
	if c.ReviewRounds > 0 {
		l.ReviewCycle.Rounds = c.ReviewRounds
	}
	if c.ReviewHarnessSet || c.ReviewHarness != "" {
		l.ReviewHarness = c.ReviewHarness
	}
	if c.ReviewModelSet || c.ReviewModel != "" {
		l.ReviewModel = c.ReviewModel
	}
	if c.ReviewReasoningEffortSet || c.ReviewReasoningEffort != "" {
		l.ReviewReasoningEffort = c.ReviewReasoningEffort
	}
	if reviewerChanged {
		rc, err := devlane.LoadRepoConfig(sv.S.DB, l.Repo)
		if err != nil {
			return outcome{}, err
		}
		models, _, _, err := reviewRotation(l, rc, firstOf(l.Harness, sv.cfg.Adapter.Name()))
		if err != nil {
			return outcome{}, reject("%v", err)
		}
		for _, m := range models {
			a, ok := sv.adapterNamed(m.Harness)
			if !ok {
				return outcome{}, reject("review harness %s is not configured on this supervisor", m.Harness)
			}
			if why := a.Caps().Refuses(adapter.LaunchSpec{Model: m.Model, ReasoningEffort: m.Effort}); why != "" {
				return outcome{}, reject("%s", why)
			}
		}
		l.ReviewedHead = ""
	}
	p, err := sv.plan(l)
	if err != nil {
		return outcome{}, err
	}
	verifying := l.State == string(lane.Verifying)
	step := l.VerifyStep
	// A delivery still deciding under the old settings starts over with the
	// new ones. One that has begun pushing finishes: stopped, it would leave a
	// pushed branch or open PR the lane doesn't record.
	pushing := false
	if step == "" && verifying && sv.delivering(l.ID) {
		if pushing = !sv.takeBackDelivery(l.ID); !pushing {
			step = stepDelivery
		}
	}
	restart := verifying && ((checks && step == StepChecks) || ((!p.Review || reviewerChanged) && (step == StepReview || step == StepJudge)) || step == stepDelivery)
	var drop func(tx *sql.Tx) error
	if restart {
		sv.stopChecks(l.ID)
		sv.stopDeliveries(l.ID)
		if drop, err = sv.dropCurrentReview(ev.ID, l, "the lane's settings changed"); err != nil {
			return outcome{}, err
		}
	}
	result := "checks: " + ChecksText(sv.S.DB, l)
	if restart {
		result += fmt.Sprintf("; the running %s stopped, and verification goes on with these settings", step)
	}
	if pushing {
		result += fmt.Sprintf("; the delivery under the old settings has begun pushing %s, so it finishes, "+
			"and these settings apply if the lane is verified again", l.Branch)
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
// that queues the next kernel.deliver. The fetch, push and PR calls run off
// the tick in a deliverJob, and the event comes back here when it ends.
func (sv *Supervisor) advance(ev *store.Event, l *store.Lane, summary string) (app.Step, app.Change, error) {
	job := sv.deliveries[ev.ID]
	if job == nil {
		for _, j := range sv.deliveries {
			if j.lane == l.ID && !j.ended() {
				return app.Step{}, nil, reject("lane %s is delivering already", l.ID)
			}
		}
		sv.startDelivery(ev.ID, *l, summary)
		return app.Step{}, nil, errDelivering
	}
	if !job.ended() {
		return app.Step{}, nil, errDelivering
	}
	// A result counts once: if this event fails, its retry delivers again.
	delete(sv.deliveries, ev.ID)
	if job.round != l.VerifyRound {
		return app.Step{}, nil, reject("stale: the lane's checks changed during its delivery")
	}
	res := job.res
	if res.err != nil {
		// Infrastructure errors (a timeout, say) fail the event to be retried.
		return app.Step{}, nil, res.err
	}
	if res.reject.Feedback != "" {
		return sv.verifyReject(l, res.reject.Feedback, res.reject.Reason)
	}
	if res.prEnd != "" {
		return sv.roundPREnded(l, res.prEnd)
	}
	head, p := res.head, res.plan
	switch res.step {
	case StepChecks:
		return app.Step{Kind: app.Wait, Result: "running checks: " + p.Describe()}, func(tx *sql.Tx) error {
			l.VerifyStep, l.VerifyHead = StepChecks, head
			l.VerifyRound++
			if err := store.SaveLane(tx, l, sv.now()); err != nil {
				return err
			}
			return sv.audit(tx, l, ev.RunID, ev.ID, "checks_started", p.Describe())
		}, nil
	case StepReview:
		return sv.startReview(ev, l, head)
	}
	d := res.delivery
	if d.Reject.Feedback != "" {
		return sv.verifyReject(l, d.Reject.Feedback, d.Reject.Reason)
	}
	l.PRURL = d.PRURL
	st := app.Step{Kind: app.Done, Result: "delivered " + d.Where, Detail: d.Where + " at " + d.Head}
	if sv.follows(l) {
		st.Kind = app.Follow
	}
	return st, func(tx *sql.Tx) error {
		if len(p.Checks) == 0 {
			if err := sv.audit(tx, l, ev.RunID, ev.ID, "checks_skipped", p.Describe()); err != nil {
				return err
			}
		}
		l.Feedback, l.VerifyStep = "", ""
		l.ReviewCycle.Since = len(l.ReviewCycle.History)
		l.ReviewCycle.Extra, l.ReviewCycle.OverrideHead, l.ReviewCycle.Retry = 0, "", false
		if st.Kind == app.Follow {
			return sv.followOn(tx, l, summary, d.Head)
		}
		l.FollowRound, l.FollowBrief = "", ""
		return nil
	}, nil
}

// deliverJob is one kernel.deliver's network work running off the tick, so a
// stalled fetch, push or gh call holds up only its own lane. Its event stays
// claimed meanwhile. So a failed delivery retries and goes dead as any event
// does, and one cut off by a restart runs again once the next supervisor
// releases the claim; effect rows keep it from pushing or opening a PR twice.
type deliverJob struct {
	lane   string
	round  int // the lane's VerifyRound when it started
	phase  atomic.Int32
	cancel context.CancelFunc
	done   chan struct{}
	res    deliverResult // set before done closes
}

// A deliverJob's phase. It moves from deciding to pushing in the job, or to
// stopped by set_checks, whichever comes first.
const (
	jobDeciding int32 = iota // prechecks and plans; safe to start over
	jobPushing               // in devlane.DeliverHead, whose effects can't be taken back
	jobStopped               // taken back before it pushed
)

func (j *deliverJob) ended() bool {
	select {
	case <-j.done:
		return true
	default:
		return false
	}
}

// deliverResult is what a deliverJob found: a reject for the worker, the next
// verification step, or the delivery.
type deliverResult struct {
	head     string
	reject   devlane.Reject
	plan     devlane.Plan
	step     string // StepChecks or StepReview when one comes first
	delivery devlane.Delivery
	// prEnd is MERGED or CLOSED for a lane with a PR, whose PR ended while
	// it ran: nothing was pushed.
	prEnd string
	err   error
}

// startDelivery runs event evID's delivery of l in the background, under one
// deadline for all its git and gh calls.
func (sv *Supervisor) startDelivery(evID int64, l store.Lane, summary string) {
	ctx, cancel := context.WithTimeout(sv.runCtx(), sv.cfg.DeliverTimeout)
	job := &deliverJob{lane: l.ID, round: l.VerifyRound, cancel: cancel, done: make(chan struct{})}
	sv.deliveries[evID] = job
	sv.logf("lane %s: delivering", l.ID)
	go func() {
		defer close(job.done)
		defer cancel()
		job.res = sv.deliver(ctx, job, &l, summary)
	}()
}

func (sv *Supervisor) deliver(ctx context.Context, job *deliverJob, l *store.Lane, summary string) (r deliverResult) {
	if r.head, r.reject, r.err = devlane.Precheck(ctx, l); r.err != nil || r.reject.Feedback != "" {
		return r
	}
	if r.plan, r.err = sv.plan(l); r.err != nil {
		return r
	}
	switch {
	case len(r.plan.Checks) > 0 && l.CheckedHead != checkKey(r.head, r.plan.Checks):
		r.step = StepChecks
	case r.plan.Review && l.ReviewedHead != r.head:
		r.step = StepReview
	default:
		if l.PRURL != "" {
			if r.prEnd, r.err = sv.followedPRState(ctx, l); r.err != nil || r.prEnd != "" {
				return r
			}
		}
		if sv.beforePush != nil {
			sv.beforePush(ctx, l.ID)
		}
		if r.err = ctx.Err(); r.err != nil {
			return r
		}
		if !job.phase.CompareAndSwap(jobDeciding, jobPushing) {
			r.err = errors.New("delivery taken back")
			return r
		}
		r.delivery, r.err = devlane.DeliverHead(ctx, sv.S, sv.now(), l, sv.cfg.Forge, summary, r.head)
	}
	return r
}

// finishDeliveries hands each ended delivery's result to its event.
func (sv *Supervisor) finishDeliveries() error {
	// Stopping: a delivery cut short stays claimed for the next supervisor.
	if sv.runCtx().Err() != nil {
		return nil
	}
	for _, id := range slices.Sorted(maps.Keys(sv.deliveries)) {
		if job := sv.deliveries[id]; job == nil || !job.ended() {
			continue
		}
		ev, err := store.GetEvent(sv.S.DB, id)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		// Not claimed: handled already, after its claim expired.
		if err == nil && ev.Status == "claimed" && ev.ClaimedBy == sv.owner {
			if err := sv.process(ev); err != nil {
				return err
			}
		}
		delete(sv.deliveries, id)
	}
	return nil
}

// delivering reports whether lane id has a delivery whose result the tick has
// not taken yet.
func (sv *Supervisor) delivering(id string) bool {
	for _, job := range sv.deliveries {
		if job.lane == id {
			return true
		}
	}
	return false
}

// stopDeliveries stops lane id's deliveries, or with "" all of them, and
// waits for them to end. Their events stay claimed: the tick rejects one
// whose lane moved on, and a closing supervisor leaves it to the next.
func (sv *Supervisor) stopDeliveries(id string) {
	for _, job := range sv.deliveries {
		if id == "" || job.lane == id {
			job.cancel()
			<-job.done
		}
	}
}

// takeBackDelivery stops lane id's delivery unless it has begun pushing, and
// reports whether it stopped.
func (sv *Supervisor) takeBackDelivery(id string) bool {
	for _, job := range sv.deliveries {
		if job.lane == id && !job.phase.CompareAndSwap(jobDeciding, jobStopped) && job.phase.Load() == jobPushing {
			return false
		}
	}
	sv.stopDeliveries(id)
	return true
}

// verifyReject returns a verifying lane to its worker with feedback; the
// kernel fails it past the bound, keeping the feedback as the evidence (see
// take). reason is the one-line cause for the audit trail and the failed lane.
func (sv *Supervisor) verifyReject(l *store.Lane, feedback, reason string) (app.Step, app.Change, error) {
	l.VerifyStep = ""
	return app.Step{Kind: app.BackToWorker, Reason: reason, Feedback: feedback}, nil, nil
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

func (sv *Supervisor) checked(ev *store.Event, l *store.Lane) (app.Step, app.Change, error) {
	var p checkedPayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return app.Step{}, nil, reject("bad payload: %v", err)
	}
	if l.State != string(lane.Verifying) || l.VerifyStep != StepChecks || l.VerifyRound != p.Round || ev.RunID != l.CurrentRunID {
		return app.Step{}, nil, reject("stale: checks of round %d; the lane is %s, step %q, round %d", p.Round, l.State,
			l.VerifyStep, l.VerifyRound)
	}
	ran := p.Result.Command != ""
	// The checks ran when they passed or a command failed by itself, even if
	// the kernel then could not clean up after them.
	first := func() {
		switch {
		case l.FirstCheck != "":
		case p.Result.Passed:
			l.FirstCheck = "pass"
		case ran && p.Result.Missing == "":
			l.FirstCheck = "fail"
		}
	}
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
		why = "checks could not run: " + why
		return app.Step{Kind: app.BackToWorkerFinal, Result: why, Detail: why}, func(tx *sql.Tx) error {
			first()
			l.VerifyStep = ""
			l.OutcomeReason = why
			if ran {
				l.Feedback = p.Result.Feedback()
			}
			return nil
		}, nil
	}
	if !p.Result.Passed {
		st, _, err := sv.verifyReject(l, p.Result.Feedback(), p.Result.Summary())
		return st, func(*sql.Tx) error { first(); return nil }, err
	}
	return app.Step{Kind: app.Wait, Result: p.Result.Summary()}, func(tx *sql.Tx) error {
		first()
		l.CheckedHead, l.VerifyStep = p.Key, ""
		if err := store.SaveLane(tx, l, sv.now()); err != nil {
			return err
		}
		if err := sv.audit(tx, l, ev.RunID, ev.ID, "checks_passed", p.Result.Summary()); err != nil {
			return err
		}
		return sv.queueDeliver(tx, l)
	}, nil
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
		head, perr = devlane.Head(devlane.LaneWorktree(l))
	}
	// Detection reads the worktree, which checks cut off by a crash may have
	// changed.
	var p devlane.Plan
	if perr == nil {
		_, perr = devlane.ResetTo(devlane.LaneWorktree(l), head)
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
			out.Result, err = devlane.RunLaneChecks(ctx, devlane.LaneWorktree(l), head, p.Checks, logPath, p.Timeout)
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
	case StepJudge:
		return "waiting on the kernel's judge about lane " + l.ReviewLane + "'s review"
	}
	return "delivering"
}
