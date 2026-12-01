package supervisor

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// Decision classes from docs/design/judge-lane.md: those of rollout step 1,
// which already have events, and the forge poller's.
const (
	ClassReviewDone     = "review_done"
	ClassWorkerStuck    = "worker_stuck"
	ClassWorkerQuestion = "worker_question"
	ClassCIRed          = "ci_red"
	ClassCIGreen        = "ci_green"
	ClassMergeConflict  = "merge_conflict"
)

// DecideDeadline is how long a decision has, in seconds, before its fallback
// applies. A verdict given later is stored late. The design's placeholder.
const DecideDeadline = 120

// fallbacks says what the kernel does for each class when a decision doesn't
// resolve: today's path. In shadow, today's path has already run when the
// decision is raised, so nothing here is applied.
var fallbacks = map[string]string{
	ClassReviewDone:     "the lane goes back to its worker with the findings",
	ClassWorkerStuck:    "the stale ladder's next step, nudge or park",
	ClassWorkerQuestion: "the question waits for the captain",
	ClassCIRed:          "nothing moves; a judge item carries the PR URL",
	ClassMergeConflict:  "nothing moves; a judge item carries the PR URL",
	ClassCIGreen:        "nothing moves; the captain merges by hand",
}

type decidePayload struct {
	Class      string `json:"class"`
	Source     string `json:"source,omitempty"` // SourceForge, or "" for the kernel's own
	PRURL      string `json:"pr_url,omitempty"`
	Head       string `json:"head,omitempty"`
	Occurrence string `json:"occurrence"`
	Deadline   int64  `json:"deadline"`
}

// judgeConfig is l's repo's judge block, or nil without one. An unreadable
// repos.json counts as none: a shadow decision must never stop today's path.
// A block that doesn't validate runs the rule tier alone.
func (sv *Supervisor) judgeConfig(l *store.Lane) *devlane.JudgeConfig {
	rc, err := devlane.LoadRepoConfig(sv.cfg.Home, l.Repo)
	if err != nil {
		sv.logf("lane %s: no judge decisions: %v", l.ID, err)
		return nil
	}
	if rc.Judge == nil {
		return nil
	}
	if err := rc.Judge.Validate(); err != nil {
		sv.logf("lane %s: %v; the rule tier decides alone", l.ID, err)
		return &devlane.JudgeConfig{}
	}
	return rc.Judge
}

// judging reports whether decisions are raised for l: its repo has a judge
// block and l isn't a judge itself. Without a block nothing is raised, so the
// repo behaves as before the judge existed.
func (sv *Supervisor) judging(l *store.Lane) bool {
	return l.Pack != lane.KindJudge && sv.judgeConfig(l) != nil
}

// raiseDecision queues a kernel.decide for l, once per class and occurrence.
// Call it in the same transaction as today's path for the same event.
func (sv *Supervisor) raiseDecision(q store.Q, l *store.Lane, runID int64, class, head, occurrence string) error {
	return sv.raise(q, l, runID, decidePayload{Class: class, Head: head, Occurrence: occurrence})
}

func (sv *Supervisor) raise(q store.Q, l *store.Lane, runID int64, p decidePayload) error {
	now := sv.now()
	p.Deadline = now + DecideDeadline
	_, _, err := store.InsertEvent(q, now, store.NewEvent{Source: "kernel", Type: "kernel.decide", LaneID: l.ID,
		RunID: runID, DedupKey: fmt.Sprintf("decide:%s:%s:%s", p.Class, l.ID, p.Occurrence), Payload: p})
	return err
}

// decision is one kernel.decide on its way through the tiers.
type decision struct {
	l     *store.Lane
	p     decidePayload
	event int64 // the kernel.decide event
	run   int64 // the run it was raised for
}

func (d decision) about() string {
	s := "occurrence " + d.p.Occurrence
	if d.p.Head != "" {
		s += " at " + d.p.Head
	}
	if d.p.PRURL != "" {
		s += " on " + d.p.PRURL
	}
	return s
}

// decide runs a decision's first tier. The rule tier's verdict is stored as
// shadow, or late past the deadline. What it leaves undecided goes to the
// class's first model tier, if it lists one. Rollout step 2 acts on no
// verdict: the lane, its runs and its messages are left as today's path left
// them. A forge decision gets the rule tier only, which always decides it. Its
// verdict moves nothing either, and is stored as applied or escalated because
// the captain sees it as an attention item (forgeItems).
func (sv *Supervisor) decide(ev *store.Event) (outcome, error) {
	var p decidePayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return outcome{}, reject("bad payload: %v", err)
	}
	if _, ok := fallbacks[p.Class]; !ok {
		return outcome{}, reject("unknown decision class %q", p.Class)
	}
	l, err := store.GetLane(sv.S.DB, ev.LaneID)
	if errors.Is(err, store.ErrNotFound) {
		return outcome{}, reject("no lane %q", ev.LaneID)
	}
	if err != nil {
		return outcome{}, err
	}
	d := decision{l: l, p: p, event: ev.ID, run: ev.RunID}
	tiers := []string{devlane.TierRule}
	if cfg := sv.judgeConfig(l); cfg != nil && p.Source != SourceForge {
		tiers = cfg.Tiers(p.Class)
	}
	if tiers[0] != devlane.TierRule {
		return sv.nextTier(ev, d, "", 0, "no rule tier")
	}
	v, decided, err := sv.ruleTier(d)
	if err != nil {
		return outcome{}, err
	}
	if !decided {
		return sv.nextTier(ev, d, devlane.TierRule, 0, "rule tier undecided")
	}
	now := sv.now()
	v.LaneID, v.EventID, v.Class, v.Tier = l.ID, ev.ID, p.Class, devlane.TierRule
	v.SubjectHead, v.SubjectOccurrence, v.CreatedAt, v.DecidedAt = p.Head, p.Occurrence, ev.CreatedAt, now
	result := "not acted on"
	switch {
	case now > p.Deadline && p.Source != SourceForge: // no fallback waits on a forge decision
		v.Status = store.VerdictLate
	case v.Status == "":
		v.Status = store.VerdictShadow
	default:
		result = "for the captain"
	}
	return outcome{fmt.Sprintf("%s verdict %s, %s", p.Class, v.Status, result), func(tx *sql.Tx) error {
		return sv.storeVerdict(tx, d, ev.ID, &v, "")
	}}, nil
}

// storeVerdict stores v with a judge_verdict audit row on the judged lane.
func (sv *Supervisor) storeVerdict(tx *sql.Tx, d decision, eventID int64, v *store.Verdict, note string) error {
	if err := store.InsertVerdict(tx, v); err != nil {
		return err
	}
	tier := v.Tier + " tier"
	if v.Model != "" {
		tier += ", " + v.Model
	}
	detail := fmt.Sprintf("%s verdict %d (%s, %s): %s; %s", v.Class, v.ID, v.Status, tier, v.Action, d.about())
	if note != "" {
		detail += "; " + note
	}
	return sv.audit(tx, d.l, d.run, eventID, "judge_verdict", detail)
}

// fallBack records that d resolves to its class's fallback. In shadow that's
// today's path, which has already run.
func (sv *Supervisor) fallBack(d decision, eventID int64, why string) outcome {
	detail := fmt.Sprintf("%s, %s: %s; fallback: %s", d.p.Class, d.about(), why, fallbacks[d.p.Class])
	return outcome{detail, func(tx *sql.Tx) error {
		return sv.audit(tx, d.l, d.run, eventID, "judge_fallback", detail)
	}}
}

// nextTier sends d to the class's first model tier after tier after, or to
// its fallback when there is none or the deadline has passed. passedUp is
// the verdict a lower tier passed up, or 0.
func (sv *Supervisor) nextTier(ev *store.Event, d decision, after string, passedUp int64, why string) (outcome, error) {
	start, err := sv.prepareJudge(d, after)
	if err != nil {
		return outcome{}, err
	}
	if start == nil {
		if sv.now() >= d.p.Deadline {
			why += "; deadline passed"
		}
		return sv.fallBack(d, ev.ID, why), nil
	}
	return outcome{fmt.Sprintf("%s; judge lane %s starts on the %s tier", why, start.j.ID, start.spec.Tier),
		func(tx *sql.Tx) error { return start.run(tx, ev.ID, passedUp, why) }}, nil
}

// judgeStart is a judge lane ready to be made.
type judgeStart struct {
	sv   *Supervisor
	d    decision
	j    *store.Lane
	spec worker.JudgeSpec
}

// prepareJudge builds the judge lane for d's first model tier after tier
// after, or returns nil when there is none or the deadline has passed.
func (sv *Supervisor) prepareJudge(d decision, after string) (*judgeStart, error) {
	cfg := sv.judgeConfig(d.l)
	if cfg == nil || sv.now() >= d.p.Deadline {
		return nil, nil
	}
	tiers := cfg.Tiers(d.p.Class)
	i := 0
	if after != "" {
		i = slices.Index(tiers, after) + 1
		if i == 0 {
			return nil, nil
		}
	}
	for ; i < len(tiers) && tiers[i] == devlane.TierRule; i++ {
	}
	if i >= len(tiers) {
		return nil, nil
	}
	tier := tiers[i]
	forLane, _, _, err := store.JudgeRuns(sv.S.DB, d.l.ID, "", "", 0)
	if err != nil {
		return nil, err
	}
	in, err := sv.judgeInput(d)
	if err != nil {
		return nil, err
	}
	spec := worker.JudgeSpec{Class: d.p.Class, Tier: tier, Model: cfg.Model(d.p.Class, tier),
		Subject: worker.JudgeSubject{Lane: d.l.ID, Head: d.p.Head, Occurrence: d.p.Occurrence},
		Refs:    in.refs, Actions: classActions[d.p.Class], Event: d.event, Deadline: d.p.Deadline}
	id := fmt.Sprintf("%s-j%d", d.l.ID, forLane+1)
	j := &store.Lane{ID: id, Pack: lane.KindJudge, Title: clipLine(fmt.Sprintf("judge %s: %s", d.p.Class, d.l.Title), 72),
		Task: judgePrompt(spec, in), Repo: d.l.Repo, WorktreeState: "none", Delivery: devlane.DeliverNone,
		CreatedAt: sv.now(), JudgeOf: d.l.ID, Harness: cfg.Harness}
	return &judgeStart{sv: sv, d: d, j: j, spec: spec}, nil
}

// run makes the judge lane, queues it and arms its deadline. passedUp is set
// here because a verdict passed up in the same transaction has its id only
// now.
func (s *judgeStart) run(tx *sql.Tx, eventID, passedUp int64, why string) error {
	sv, d, j := s.sv, s.d, s.j
	s.spec.PassedUp = passedUp
	b, err := json.Marshal(s.spec)
	if err != nil {
		return err
	}
	j.Judge = string(b)
	if err := store.InsertLane(tx, j); err != nil {
		return err
	}
	if err := sv.move(tx, j, lane.Submit, lane.Kernel, eventID, 0,
		fmt.Sprintf("%s for lane %s, %s", d.p.Class, d.l.ID, d.about())); err != nil {
		return err
	}
	if err := store.ArmTimer(tx, sv.now(), store.NewTimer{FireAt: d.p.Deadline, Type: "judge_deadline", LaneID: j.ID,
		DedupKey: "judge_deadline:" + j.ID}); err != nil {
		return err
	}
	// No budget caps these yet; the counts are kept for when one does.
	day := sv.now() - sv.now()%86400
	forLane, forClass, forRepo, err := store.JudgeRuns(tx, d.l.ID, d.p.Class, d.l.Repo, day)
	if err != nil {
		return err
	}
	return sv.audit(tx, d.l, d.run, eventID, "judge_started", fmt.Sprintf(
		"%s, %s: %s; lane %s judges on the %s tier (%s); judge runs: %d for %s on this lane, %d on this lane, %d in the repo today (UTC)",
		d.p.Class, d.about(), why, j.ID, s.spec.Tier, s.spec.Model, forClass, d.p.Class, forLane, forRepo))
}

// The actions each class allows a model tier, from the design's action set.
var classActions = map[string][]string{
	ClassReviewDone:     {"fix", "proceed", "rereview", "escalate"},
	ClassWorkerStuck:    {"wait", "nudge", "escalate"},
	ClassWorkerQuestion: {"escalate"},
}

// actionFloor is the lowest model tier whose verdict on an action stands. A
// lower tier's is passed up.
var actionFloor = map[string]string{
	"fix": devlane.TierCheap, "proceed": devlane.TierStrong, "rereview": devlane.TierStrong,
	"escalate": devlane.TierCheap, "wait": devlane.TierCheap, "nudge": devlane.TierCheap,
}

// judgedPayload names the judge lane that ended.
type judgedPayload struct {
	Judge string `json:"judge"`
}

// judgeEnded tells the judged lane that judge lane l has stopped, with a
// verdict or without one. Called on each move.
func (sv *Supervisor) judgeEnded(q store.Q, l *store.Lane) error {
	if l.JudgeOf == "" {
		return nil
	}
	switch lane.State(l.State) {
	case lane.Done, lane.Failed, lane.Parked, lane.Cancelled, lane.Closed:
	default:
		return nil
	}
	_, _, err := store.InsertEvent(q, sv.now(), store.NewEvent{Source: "kernel", Type: "kernel.judged", LaneID: l.JudgeOf,
		DedupKey: "judged:" + l.ID, Payload: judgedPayload{Judge: l.ID}})
	return err
}

// judged stores a judge lane's verdict and closes the lane. A verdict below
// its action's floor, with low confidence, or that marks a blocking finding
// a nit, is passed up to the next tier. Nothing is applied.
func (sv *Supervisor) judged(ev *store.Event) (outcome, error) {
	var p judgedPayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return outcome{}, reject("bad payload: %v", err)
	}
	l, err := store.GetLane(sv.S.DB, ev.LaneID)
	if errors.Is(err, store.ErrNotFound) {
		return outcome{}, reject("no lane %q", ev.LaneID)
	}
	if err != nil {
		return outcome{}, err
	}
	j, err := store.GetLane(sv.S.DB, p.Judge)
	if errors.Is(err, store.ErrNotFound) {
		return outcome{}, reject("no judge lane %q", p.Judge)
	}
	if err != nil {
		return outcome{}, err
	}
	spec, err := worker.ParseJudgeSpec(j)
	if err != nil {
		return outcome{}, reject("%v", err)
	}
	var adapterName string
	if j.CurrentRunID != 0 {
		r, err := store.GetRun(sv.S.DB, j.CurrentRunID)
		if err != nil {
			return outcome{}, err
		}
		adapterName = r.Adapter
	}
	d := decision{l: l, event: spec.Event, run: l.CurrentRunID, p: decidePayload{Class: spec.Class,
		Head: spec.Subject.Head, Occurrence: spec.Subject.Occurrence, Deadline: spec.Deadline}}
	drop, err := sv.dropJudge(ev.ID, j, "judgement over")
	if err != nil {
		return outcome{}, err
	}
	with := func(o outcome, err error) (outcome, error) {
		o.apply = then(drop, o.apply)
		return o, err
	}
	tierName := spec.Tier + " tier"
	var jm worker.Judgement
	if j.State == string(lane.Done) && j.Verdict != "" {
		if err := json.Unmarshal([]byte(j.Report), &jm); err != nil {
			return outcome{}, reject("judge lane %s: bad verdict: %v", j.ID, err)
		}
	}
	now := sv.now()
	switch {
	case jm.Action == "":
		why := fmt.Sprintf("judge lane %s (%s) ended %s with no verdict", j.ID, tierName, j.State)
		if j.OutcomeReason != "" {
			why += ": " + clipLine(j.OutcomeReason, 200)
		}
		if strings.HasPrefix(j.OutcomeReason, adapter.ModelUnavailable) {
			why += fmt.Sprintf("; the %s's model %s isn't available", tierName, spec.Model)
		}
		return with(sv.fallBack(d, ev.ID, why), nil)
	case jm.Action == worker.Undecided:
		return with(sv.nextTier(ev, d, spec.Tier, 0, fmt.Sprintf("%s undecided (lane %s)", tierName, j.ID)))
	}
	v := store.Verdict{LaneID: l.ID, EventID: spec.Event, JudgeLane: j.ID, Class: spec.Class, Tier: spec.Tier,
		Adapter: adapterName, Model: spec.Model, SubjectHead: spec.Subject.Head, SubjectOccurrence: spec.Subject.Occurrence,
		Action: jm.Action, Items: jm.Items, Reason: jm.Reason, Confidence: jm.Confidence, CreatedAt: j.CreatedAt,
		DecidedAt: now, Status: store.VerdictShadow}
	if now > spec.Deadline {
		v.Status = store.VerdictLate
		return with(outcome{fmt.Sprintf("%s verdict late, not acted on", spec.Class), func(tx *sql.Tx) error {
			return sv.storeVerdict(tx, d, ev.ID, &v, "")
		}}, nil)
	}
	sevs, err := sv.reviewSeverities(d)
	if err != nil {
		return outcome{}, err
	}
	if why := passUp(spec.Tier, &jm, sevs); why != "" {
		v.Status = store.VerdictPassedUp
		start, err := sv.prepareJudge(d, spec.Tier)
		if err != nil {
			return outcome{}, err
		}
		return with(outcome{fmt.Sprintf("%s verdict passed up: %s", spec.Class, why), func(tx *sql.Tx) error {
			if err := sv.storeVerdict(tx, d, ev.ID, &v, why); err != nil {
				return err
			}
			if start == nil {
				return sv.fallBack(d, ev.ID, fmt.Sprintf("%s passed verdict %d up and no tier is left", tierName, v.ID)).apply(tx)
			}
			return start.run(tx, ev.ID, v.ID, fmt.Sprintf("%s passed verdict %d up: %s", tierName, v.ID, why))
		}}, nil)
	}
	if spec.PassedUp == 0 {
		return with(outcome{fmt.Sprintf("%s verdict shadow, not acted on", spec.Class), func(tx *sql.Tx) error {
			return sv.storeVerdict(tx, d, ev.ID, &v, "")
		}}, nil)
	}
	// This tier only settles whether the verdict passed up to it stands.
	low, err := store.GetVerdict(sv.S.DB, spec.PassedUp)
	if err != nil {
		return outcome{}, err
	}
	if low.Action == v.Action {
		return with(outcome{fmt.Sprintf("%s verdict shadow, agrees with verdict %d", spec.Class, low.ID), func(tx *sql.Tx) error {
			return sv.storeVerdict(tx, d, ev.ID, &v, fmt.Sprintf("agrees with %s verdict %d", low.Tier, low.ID))
		}}, nil)
	}
	why := fmt.Sprintf("%s verdict %%d (%s) disagrees with %s verdict %d (%s)", tierName, v.Action, low.Tier, low.ID, low.Action)
	return with(outcome{fmt.Sprintf("%s verdicts disagree", spec.Class), func(tx *sql.Tx) error {
		if err := sv.storeVerdict(tx, d, ev.ID, &v, fmt.Sprintf("disagrees with %s verdict %d", low.Tier, low.ID)); err != nil {
			return err
		}
		return sv.fallBack(d, ev.ID, fmt.Sprintf(why, v.ID)).apply(tx)
	}}, nil)
}

// passUp says why a tier's verdict goes to the next tier instead of standing,
// or "" if it stands.
func passUp(tier string, jm *worker.Judgement, severities []string) string {
	if floor := actionFloor[jm.Action]; slices.Index(tierOrder, tier) < slices.Index(tierOrder, floor) {
		return fmt.Sprintf("%s needs the %s tier", jm.Action, floor)
	}
	if jm.Confidence == "low" {
		return "low confidence"
	}
	if tier == devlane.TierCheap {
		for _, it := range jm.Items {
			if it.Disposition == "nit" && it.Ref >= 1 && it.Ref <= len(severities) && severities[it.Ref-1] == worker.SevBlocking {
				return fmt.Sprintf("finding %d is blocking, not a nit", it.Ref)
			}
		}
	}
	return ""
}

var tierOrder = []string{devlane.TierRule, devlane.TierCheap, devlane.TierStrong}

// dropJudge ends judge lane j's session and closes it. A judge has no
// worktree to remove.
func (sv *Supervisor) dropJudge(eventID int64, j *store.Lane, why string) (func(tx *sql.Tx) error, error) {
	if j.State == string(lane.Closed) {
		return nil, nil
	}
	r, err := sv.exitCurrent(j)
	if err != nil {
		return nil, err
	}
	return func(tx *sql.Tx) error {
		if r != nil {
			if err := sv.endRun(tx, r, why); err != nil {
				return err
			}
		}
		return sv.move(tx, j, lane.Discard, lane.Kernel, eventID, j.CurrentRunID, why)
	}, nil
}

// judgeDeadline closes a judge lane still queued or running when its
// decision's deadline passes, so it takes no slot or run for a decision the
// fallback has settled. Closing it raises kernel.judged, which records the
// fallback.
func (sv *Supervisor) judgeDeadline(ev *store.Event) (outcome, error) {
	j, err := store.GetLane(sv.S.DB, ev.LaneID)
	if errors.Is(err, store.ErrNotFound) {
		return outcome{}, reject("no judge lane %q", ev.LaneID)
	}
	if err != nil {
		return outcome{}, err
	}
	switch lane.State(j.State) {
	case lane.Queued, lane.Running:
	default:
		return outcome{result: "judge already ended"}, nil
	}
	j.OutcomeReason = "deadline passed"
	drop, err := sv.dropJudge(ev.ID, j, j.OutcomeReason)
	if err != nil {
		return outcome{}, err
	}
	return outcome{"judge lane " + j.ID + " closed: deadline passed", drop}, nil
}

// ruleTier is the deterministic first tier. Of the kernel's own decisions it
// decides only review_done: worker_stuck has no rule, and the rule tier never
// answers a worker question.
func (sv *Supervisor) ruleTier(d decision) (store.Verdict, bool, error) {
	if d.p.Source == SourceForge {
		return forgeRule(d.p), true, nil
	}
	if d.p.Class != ClassReviewDone {
		return store.Verdict{}, false, nil
	}
	sevs, err := sv.reviewSeverities(d)
	if err != nil {
		return store.Verdict{}, false, err
	}
	v, ok := reviewRule(sevs)
	return v, ok, nil
}

// reviewSeverities is the severity of each finding of a review_done
// decision's review, in order. A reviewer that gave no severities sent its
// findings as one item, which counts as blocking.
func (sv *Supervisor) reviewSeverities(d decision) ([]string, error) {
	if d.p.Class != ClassReviewDone {
		return nil, nil
	}
	c, err := store.GetLane(sv.S.DB, d.p.Occurrence)
	if errors.Is(err, store.ErrNotFound) || err == nil && !c.Severities {
		return []string{worker.SevBlocking}, nil
	}
	if err != nil {
		return nil, err
	}
	var sevs []string
	for _, f := range c.Findings {
		sevs = append(sevs, f.Severity)
	}
	return sevs, nil
}

// reviewRule gives fix when every finding is blocking and proceed when every
// one is a nit. Anything else is undecided. Each finding is ref i+1.
func reviewRule(severities []string) (store.Verdict, bool) {
	if len(severities) == 0 {
		return store.Verdict{}, false
	}
	all := func(sev string) bool {
		for _, s := range severities {
			if s != sev {
				return false
			}
		}
		return true
	}
	v := store.Verdict{Confidence: "high"}
	disposition := ""
	switch {
	case all("blocking"):
		v.Action, v.Reason, disposition = "fix", "every finding is blocking", "must_fix"
	case all("nit"):
		v.Action, v.Reason, disposition = "proceed", "every finding is a nit", "nit"
	default:
		return store.Verdict{}, false
	}
	for i := range severities {
		v.Items = append(v.Items, store.VerdictItem{Ref: i + 1, Disposition: disposition})
	}
	return v, true
}
