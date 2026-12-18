package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ---- lanes ----

type Lane struct {
	ID             string
	Pack           string
	Title          string
	Task           string
	Repo           string
	BaseBranch     string
	Branch         string
	Worktree       string
	WorktreeState  string
	State          string
	ParkedReason   string
	CurrentRunID   int64
	Relaunches     int
	VerifyAttempts int
	NotBefore      int64
	Feedback       string
	PRURL          string
	Delivery       string // pr | push | local, or none for a report lane; see devlane.Deliver
	// Report is what a lane ended with instead of a delivery: a report lane's
	// findings, or a dev lane's reason that no change was needed.
	Report        string
	OutcomeReason string
	CreatedAt     int64
	UpdatedAt     int64

	// Verification settings, which win over the repo's; see devlane.Resolve.
	Checks   []string // nil: the repo's
	NoChecks bool
	Review   string // on | off | "" (the repo's setting)
	// Summary is the worker's complete summary, kept for the PR body while
	// checks and a review run.
	Summary string
	// VerifyStep is what a verifying lane waits on: "" (nothing yet), checks,
	// review, or judge (the judge deciding on a review). VerifyRound counts
	// the steps started, so the result of an older one is ignored.
	VerifyStep   string
	VerifyRound  int
	CheckedHead  string // the commit and commands the checks last passed on; see supervisor.checkKey
	VerifyHead   string // the commit the running checks are on
	ReviewedHead string // the commit a reviewer last approved
	ReviewLane   string // the current review lane

	// A review lane's: the lane it reviews, the commit it reviews, and its
	// verdict (approve or changes; Report holds the findings).
	// StartAt is the commit its worktree starts from, as it does for a report
	// lane on a PR.
	ReviewOf string
	StartAt  string
	Verdict  string

	// Origin's fetch and push URLs at submit. A worker can rewrite origin in
	// the config its worktree shares, so memory and delivery use these. Empty
	// on review lanes, which deliver nothing, and on lanes from before they
	// were recorded.
	OriginURL string
	PushURL   string
	// The no-mistakes remote's push URL at submit, on a no-mistakes lane.
	HandoffURL string
	// Harness names the adapter that runs the lane; "" is the supervisor's
	// default.
	Harness               string
	Model                 string
	ReviewHarness         string
	ReviewModel           string
	ReasoningEffort       string
	ReviewReasoningEffort string
	ReviewCycle           ReviewCycle
	ReviewDelta           string // previous reviewed head, for the reviewer brief

	// Severities: a review lane's reviewer gives each finding a severity, and
	// Findings holds them once it asks for changes.
	Severities bool
	Findings   []Finding
	// A judge lane's: the lane it judges, and its spec as JSON (see
	// worker.JudgeSpec).
	JudgeOf string
	Judge   string
	// ProceedVerdict is the verdict whose proceed sent the current head on
	// over the review's findings, or 0 (docs/design/judge-lane.md).
	ProceedVerdict int64
	// PR is the number of the PR a report lane reviews, or 0. Its worktree
	// starts at the PR's head, and each run gets the PR's context in its run
	// dir (devlane.PRPacker).
	PR int

	// Following the lane's PR (docs/internals.md, "Following a PR"). Follow
	// is on, off, or "" for the repo's setting. FollowRounds counts the fix
	// rounds the kernel started since the captain last stepped in, and
	// FollowRound is what the current one answers ("" when none runs): a
	// comma list of review, ci, conflict or steer. FollowSeen is the PR
	// items already acted on, as JSON (devlane.FollowSeen). FollowBrief is
	// what the PR showed, for the round's prompt. FollowEnd is merged or
	// closed once the PR is. FollowTotal counts every round the lane ever
	// started, steers included, and never resets: it numbers the rounds'
	// PR replies.
	Follow       string
	FollowRounds int
	FollowTotal  int
	FollowRound  string
	FollowSeen   string
	FollowBrief  string
	FollowEnd    string
	// Skills is the skills pack version the lane's worker loads, tag@sha,
	// set at its first launch from the pin; "" is none. SkillsRepo is the
	// repo it came from, which a lost clone is cloned from again.
	Skills     string
	SkillsRepo string
	// FirstCheck is pass or fail: how the lane's checks went the first time
	// they ran, kept for the scorecard. "" until they run.
	FirstCheck string
}

// Finding is one of a reviewer's findings.
type Finding struct {
	Where    string `json:"where,omitempty" jsonschema:"file:line, if the finding has one"`
	Text     string `json:"text" jsonschema:"what is wrong, and why"`
	Severity string `json:"severity" jsonschema:"blocking (must change before it ships), should_fix or nit"`
}

const laneCols = `id, pack, title, task, repo, base_branch, branch, worktree, worktree_state, state, parked_reason,
	current_run_id, relaunches, verify_attempts, not_before, feedback, pr_url, outcome_reason, created_at, updated_at, delivery,
	report, checks, no_checks, review, summary, verify_step, verify_round, checked_head, reviewed_head, review_lane, review_of,
	start_at, verdict, verify_head, origin_url, push_url, handoff_url, harness, severities, findings, judge_of, judge,
	proceed_verdict, pr, follow, follow_rounds, follow_round, follow_seen, follow_brief, follow_end, follow_total, skills, skills_repo, first_check, model, review_harness, review_model, reasoning_effort, review_reasoning_effort, review_cycle, review_delta`

func scanLane(sc interface{ Scan(...any) error }) (*Lane, error) {
	var l Lane
	var checks, findings, cycle string
	err := sc.Scan(&l.ID, &l.Pack, &l.Title, &l.Task, &l.Repo, &l.BaseBranch, &l.Branch, &l.Worktree, &l.WorktreeState,
		&l.State, &l.ParkedReason, &l.CurrentRunID, &l.Relaunches, &l.VerifyAttempts, &l.NotBefore, &l.Feedback,
		&l.PRURL, &l.OutcomeReason, &l.CreatedAt, &l.UpdatedAt, &l.Delivery, &l.Report, &checks, &l.NoChecks, &l.Review,
		&l.Summary, &l.VerifyStep, &l.VerifyRound, &l.CheckedHead, &l.ReviewedHead, &l.ReviewLane, &l.ReviewOf, &l.StartAt,
		&l.Verdict, &l.VerifyHead, &l.OriginURL, &l.PushURL, &l.HandoffURL, &l.Harness,
		&l.Severities, &findings, &l.JudgeOf, &l.Judge, &l.ProceedVerdict, &l.PR,
		&l.Follow, &l.FollowRounds, &l.FollowRound, &l.FollowSeen, &l.FollowBrief, &l.FollowEnd, &l.FollowTotal, &l.Skills, &l.SkillsRepo, &l.FirstCheck,
		&l.Model, &l.ReviewHarness, &l.ReviewModel, &l.ReasoningEffort, &l.ReviewReasoningEffort, &cycle, &l.ReviewDelta)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err == nil && checks != "" {
		err = json.Unmarshal([]byte(checks), &l.Checks)
	}
	if err == nil && findings != "" {
		err = json.Unmarshal([]byte(findings), &l.Findings)
	}
	if err == nil && cycle != "" {
		err = json.Unmarshal([]byte(cycle), &l.ReviewCycle)
	}
	return &l, err
}

func checksJSON(c []string) string {
	if len(c) == 0 {
		return ""
	}
	return toJSON(c)
}

func findingsJSON(f []Finding) string {
	if len(f) == 0 {
		return ""
	}
	return toJSON(f)
}

func InsertLane(q Q, l *Lane) error {
	if l.Delivery == "" {
		l.Delivery = "pr"
	}
	_, err := q.Exec(`INSERT INTO lanes (`+laneCols+`) VALUES (`+strings.TrimSuffix(strings.Repeat("?,", len(strings.Split(laneCols, ","))), ",")+`)`,
		l.ID, l.Pack, l.Title, l.Task, l.Repo, l.BaseBranch, l.Branch, l.Worktree, l.WorktreeState, l.State,
		l.ParkedReason, l.CurrentRunID, l.Relaunches, l.VerifyAttempts, l.NotBefore, l.Feedback, l.PRURL,
		l.OutcomeReason, l.CreatedAt, l.UpdatedAt, l.Delivery, l.Report, checksJSON(l.Checks), l.NoChecks, l.Review,
		l.Summary, l.VerifyStep, l.VerifyRound, l.CheckedHead, l.ReviewedHead, l.ReviewLane, l.ReviewOf, l.StartAt, l.Verdict,
		l.VerifyHead, l.OriginURL, l.PushURL, l.HandoffURL, l.Harness, l.Severities, findingsJSON(l.Findings), l.JudgeOf,
		l.Judge, l.ProceedVerdict, l.PR, l.Follow, l.FollowRounds, l.FollowRound, l.FollowSeen, l.FollowBrief, l.FollowEnd, l.FollowTotal, l.Skills, l.SkillsRepo, l.FirstCheck,
		l.Model, l.ReviewHarness, l.ReviewModel, l.ReasoningEffort, l.ReviewReasoningEffort, toJSON(l.ReviewCycle), l.ReviewDelta)
	return err
}

// SetLaneOrigin records a forge-verified change to the remotes pinned at submit.
func SetLaneOrigin(q Q, id, fetch, push string, now int64) error {
	_, err := q.Exec(`UPDATE lanes SET origin_url = ?, push_url = ?, updated_at = ? WHERE id = ?`, fetch, push, now, id)
	return err
}

// SaveLane writes every mutable lane column.
func SaveLane(q Q, l *Lane, now int64) error {
	l.UpdatedAt = now
	_, err := q.Exec(`UPDATE lanes SET worktree = ?, worktree_state = ?, state = ?, parked_reason = ?, current_run_id = ?,
		relaunches = ?, verify_attempts = ?, not_before = ?, feedback = ?,
		pr_url = `+stalePRURLSQL("?")+`, outcome_reason = ?, report = ?,
		checks = ?, no_checks = ?, review = ?, summary = ?, verify_step = ?, verify_round = ?, checked_head = ?,
		reviewed_head = ?, review_lane = ?, verdict = ?, verify_head = ?, findings = ?, proceed_verdict = ?, start_at = ?,
		follow = ?, follow_rounds = ?, follow_round = ?, follow_seen = ?, follow_brief = ?, follow_end = ?, follow_total = ?,
		skills = ?, skills_repo = ?, first_check = ?, review_harness = ?, review_model = ?, review_reasoning_effort = ?, review_cycle = ?, updated_at = ? WHERE id = ?`,
		l.Worktree, l.WorktreeState, l.State, l.ParkedReason, l.CurrentRunID, l.Relaunches,
		l.VerifyAttempts, l.NotBefore, l.Feedback, l.ID, l.PRURL, l.PRURL, l.OutcomeReason, l.Report,
		checksJSON(l.Checks), l.NoChecks, l.Review, l.Summary, l.VerifyStep, l.VerifyRound, l.CheckedHead,
		l.ReviewedHead, l.ReviewLane, l.Verdict, l.VerifyHead, findingsJSON(l.Findings), l.ProceedVerdict, l.StartAt,
		l.Follow, l.FollowRounds, l.FollowRound, l.FollowSeen, l.FollowBrief, l.FollowEnd, l.FollowTotal,
		l.Skills, l.SkillsRepo, l.FirstCheck, l.ReviewHarness, l.ReviewModel, l.ReviewReasoningEffort, toJSON(l.ReviewCycle), l.UpdatedAt, l.ID)
	if err != nil {
		return err
	}
	l.PRURL, err = CanonicalLanePRURL(q, l.ID, l.PRURL)
	return err
}

func GetLane(q Q, id string) (*Lane, error) {
	return scanLane(q.QueryRow(`SELECT `+laneCols+` FROM lanes WHERE id = ?`, id))
}

// ListLanes returns lanes in submit order, optionally only those in state.
func ListLanes(q Q, state string) ([]Lane, error) {
	rows, err := q.Query(`SELECT `+laneCols+` FROM lanes WHERE (? = '' OR state = ?) ORDER BY created_at, id`, state, state)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Lane
	for rows.Next() {
		l, err := scanLane(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *l)
	}
	return out, rows.Err()
}

// ---- runs ----

type Run struct {
	ID               int64
	LaneID           string
	Incarnation      int
	Token            string
	Adapter          string
	AdapterVersion   string
	Backend          string
	SessionName      string
	HarnessSessionID string
	PID              int
	PIDStart         string
	Phase            string
	Busy             string
	LastHook         string
	LastHookAt       int64
	LastHookEvent    int64
	LastActivityAt   int64
	WaitUntil        int64
	WaitReason       string
	Nudges           int
	StartedAt        int64
	EndedAt          int64
	EndCause         string
	ExitConfirmed    bool
	MemoryIDs        []int64 // the memory notes its brief showed; set at insert
	// JudgeLooks counts the judge's wait and extra nudge verdicts applied to
	// the run (hard rule 8).
	JudgeLooks int
}

const (
	PhaseLaunching = "launching"
	PhaseLive      = "live"
	PhaseExited    = "exited"
)

const runCols = `id, lane_id, incarnation, token, adapter, adapter_version, backend, session_name, harness_session_id,
	pid, pid_start, phase, busy, last_hook, last_hook_at, last_hook_event, last_activity_at, wait_until, wait_reason,
	nudges, started_at, ended_at, end_cause, exit_confirmed, memory_ids, judge_looks`

func scanRun(sc interface{ Scan(...any) error }) (*Run, error) {
	var r Run
	var mem string
	err := sc.Scan(&r.ID, &r.LaneID, &r.Incarnation, &r.Token, &r.Adapter, &r.AdapterVersion, &r.Backend,
		&r.SessionName, &r.HarnessSessionID, &r.PID, &r.PIDStart, &r.Phase, &r.Busy, &r.LastHook, &r.LastHookAt,
		&r.LastHookEvent, &r.LastActivityAt, &r.WaitUntil, &r.WaitReason, &r.Nudges, &r.StartedAt, &r.EndedAt,
		&r.EndCause, &r.ExitConfirmed, &mem, &r.JudgeLooks)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	for _, f := range strings.Fields(mem) {
		id, err := strconv.ParseInt(f, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("run %d: memory_ids %q: %v", r.ID, mem, err)
		}
		r.MemoryIDs = append(r.MemoryIDs, id)
	}
	return &r, nil
}

// InsertRun stores a new run and sets r.ID.
func InsertRun(q Q, r *Run) error {
	mem := make([]string, len(r.MemoryIDs))
	for i, id := range r.MemoryIDs {
		mem[i] = strconv.FormatInt(id, 10)
	}
	res, err := q.Exec(`INSERT INTO runs (lane_id, incarnation, token, adapter, adapter_version, backend, session_name,
		harness_session_id, phase, started_at, memory_ids) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		r.LaneID, r.Incarnation, r.Token, r.Adapter, r.AdapterVersion, r.Backend, r.SessionName,
		r.HarnessSessionID, r.Phase, r.StartedAt, strings.Join(mem, " "))
	if err != nil {
		return err
	}
	r.ID, err = res.LastInsertId()
	return err
}

// SaveRun writes every mutable run column.
func SaveRun(q Q, r *Run) error {
	_, err := q.Exec(`UPDATE runs SET session_name = ?, harness_session_id = ?, pid = ?, pid_start = ?, phase = ?,
		busy = ?, last_hook = ?, last_hook_at = ?, last_hook_event = ?, last_activity_at = ?, wait_until = ?,
		wait_reason = ?, nudges = ?, started_at = ?, ended_at = ?, end_cause = ?, exit_confirmed = ?, judge_looks = ?
		WHERE id = ?`,
		r.SessionName, r.HarnessSessionID, r.PID, r.PIDStart, r.Phase, r.Busy, r.LastHook, r.LastHookAt,
		r.LastHookEvent, r.LastActivityAt, r.WaitUntil, r.WaitReason, r.Nudges, r.StartedAt, r.EndedAt, r.EndCause,
		r.ExitConfirmed, r.JudgeLooks, r.ID)
	return err
}

func GetRun(q Q, id int64) (*Run, error) {
	return scanRun(q.QueryRow(`SELECT `+runCols+` FROM runs WHERE id = ?`, id))
}

func GetRunByToken(q Q, token string) (*Run, error) {
	return scanRun(q.QueryRow(`SELECT `+runCols+` FROM runs WHERE token = ?`, token))
}

func queryRuns(q Q, where string, args ...any) ([]Run, error) {
	rows, err := q.Query(`SELECT `+runCols+` FROM runs WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// UnendedRuns returns runs whose exit has not been recorded.
func UnendedRuns(q Q) ([]Run, error) {
	return queryRuns(q, `phase != 'exited' ORDER BY id`)
}

func LaneRuns(q Q, laneID string) ([]Run, error) {
	return queryRuns(q, `lane_id = ? ORDER BY incarnation`, laneID)
}

func MaxIncarnation(q Q, laneID string) (int, error) {
	var n int
	err := q.QueryRow(`SELECT COALESCE(MAX(incarnation), 0) FROM runs WHERE lane_id = ?`, laneID).Scan(&n)
	return n, err
}

// ---- effects ----

type Effect struct {
	ID         int64
	LaneID     string
	Kind       string
	IdemKey    string
	Status     string
	ExternalID string
	Detail     string
	CreatedAt  int64
	UpdatedAt  int64
}

const effectCols = `id, lane_id, kind, idem_key, status, external_id, detail, created_at, updated_at`

func scanEffect(sc interface{ Scan(...any) error }) (*Effect, error) {
	var e Effect
	err := sc.Scan(&e.ID, &e.LaneID, &e.Kind, &e.IdemKey, &e.Status, &e.ExternalID, &e.Detail, &e.CreatedAt, &e.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &e, err
}

// EnsureEffect records the intent to perform an external effect, or returns
// the existing record for the same idempotency key.
func EnsureEffect(q Q, now int64, laneID, kind, idemKey string) (*Effect, error) {
	if _, err := q.Exec(`INSERT INTO effects (lane_id, kind, idem_key, created_at, updated_at) VALUES (?,?,?,?,?)
		ON CONFLICT(idem_key) DO NOTHING`, laneID, kind, idemKey, now, now); err != nil {
		return nil, err
	}
	return scanEffect(q.QueryRow(`SELECT `+effectCols+` FROM effects WHERE idem_key = ?`, idemKey))
}

func FinishEffect(q Q, now, id int64, status, externalID, detail string) error {
	_, err := q.Exec(`UPDATE effects SET status = ?,
		external_id = `+stalePRURLSQL("(SELECT lane_id FROM effects WHERE id = ?)")+`, detail = ?, updated_at = ? WHERE id = ?`,
		status, id, externalID, externalID, detail, now, id)
	return err
}

func LaneEffects(q Q, laneID string) ([]Effect, error) {
	rows, err := q.Query(`SELECT `+effectCols+` FROM effects WHERE lane_id = ? ORDER BY id`, laneID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Effect
	for rows.Next() {
		e, err := scanEffect(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	return out, rows.Err()
}

// ---- decisions ----

type Decision struct {
	ID             int64
	LaneID         string
	RunID          int64
	Question       string
	Options        []string
	Recommendation string
	Status         string
	Answer         string
	CreatedAt      int64
	AnsweredAt     int64
	// HeldUntil: the question waits for the judge until then, unless
	// released sooner. VerdictID is the judge's verdict that answered it, and
	// Draft the judge's draft when it left the question to the captain.
	HeldUntil int64
	VerdictID int64
	Draft     string
	Refusal   string // the hard rule that refused the judge's answer, and why: kernel text, unlike Draft
}

func InsertDecision(q Q, d *Decision) error {
	opts, _ := json.Marshal(d.Options)
	res, err := q.Exec(`INSERT INTO decisions (lane_id, run_id, question, options, recommendation, created_at)
		VALUES (?,?,?,?,?,?)`, d.LaneID, d.RunID, d.Question, string(opts), d.Recommendation, d.CreatedAt)
	if err != nil {
		return err
	}
	d.ID, err = res.LastInsertId()
	d.Status = "open"
	return err
}

// Decisions lists decisions, optionally only open ones or only one lane's.
func Decisions(q Q, laneID string, openOnly bool) ([]Decision, error) {
	return queryDecisions(q, `WHERE (? = '' OR lane_id = ?) AND (? = 0 OR status = 'open') ORDER BY id`,
		laneID, laneID, openOnly)
}

func queryDecisions(q Q, where string, args ...any) ([]Decision, error) {
	rows, err := q.Query(`SELECT id, lane_id, run_id, question, options, recommendation, status, answer, created_at,
		answered_at, held_until, verdict_id, draft, refusal FROM decisions `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Decision
	for rows.Next() {
		var d Decision
		var opts string
		if err := rows.Scan(&d.ID, &d.LaneID, &d.RunID, &d.Question, &opts, &d.Recommendation, &d.Status, &d.Answer,
			&d.CreatedAt, &d.AnsweredAt, &d.HeldUntil, &d.VerdictID, &d.Draft, &d.Refusal); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(opts), &d.Options)
		out = append(out, d)
	}
	return out, rows.Err()
}

// CloseDecisions marks a lane's open decisions answered (with answer) or
// withdrawn (answer empty).
func CloseDecisions(q Q, now int64, laneID, answer string) error {
	status := "withdrawn"
	if answer != "" {
		status = "answered"
	}
	_, err := q.Exec(`UPDATE decisions SET status = ?, answer = ?, answered_at = ? WHERE lane_id = ? AND status = 'open'`,
		status, answer, now, laneID)
	return err
}

// JudgeAnswered marks decision id answered by the judge's verdict.
func JudgeAnswered(q Q, now, id, verdictID int64, answer string) error {
	_, err := q.Exec(`UPDATE decisions SET status = 'answered', answer = ?, answered_at = ?, verdict_id = ?, held_until = 0
		WHERE id = ? AND status = 'open'`, answer, now, verdictID, id)
	return err
}

// HoldDecision holds decision id's question for the judge until until.
func HoldDecision(q Q, id, until int64) error {
	_, err := q.Exec(`UPDATE decisions SET held_until = ? WHERE id = ?`, until, id)
	return err
}

// ReleaseDecision ends decision id's hold, with the judge's draft if it left
// one and the refusal if a hard rule stopped its answer.
func ReleaseDecision(q Q, id int64, draft, refusal string) error {
	_, err := q.Exec(`UPDATE decisions SET held_until = 0, draft = ?, refusal = ? WHERE id = ?`, draft, refusal, id)
	return err
}

// GetDecision reads one decision.
func GetDecision(q Q, id int64) (*Decision, error) {
	ds, err := queryDecisions(q, `WHERE id = ?`, id)
	if err != nil {
		return nil, err
	}
	if len(ds) == 0 {
		return nil, ErrNotFound
	}
	return &ds[0], nil
}

// LastJudgeAnswer is laneID's newest decision if the judge answered it, or nil.
func LastJudgeAnswer(q Q, laneID string) (*Decision, error) {
	all, err := Decisions(q, laneID, false)
	if err != nil || len(all) == 0 || all[len(all)-1].VerdictID == 0 {
		return nil, err
	}
	return &all[len(all)-1], nil
}

// ---- leader ----

type Leader struct {
	Epoch      int64
	PID        int
	PIDStart   string
	BootID     string
	Host       string
	AcquiredAt int64
	// Kinds: the leader runs report lanes and delivery modes. One from an
	// older ak bumps the epoch without setting it, and runs every lane as a
	// dev lane delivered as a PR.
	Kinds bool
	// Verify: the leader runs checks, reviews and no-mistakes delivery.
	Verify bool
	// Judge: the leader runs judge lanes.
	Judge bool
	// Follow: the leader follows a lane's PR after delivery.
	Follow bool
	// Accounts: the leader runs a repo's GitHub calls and pushes as the
	// repo's account.
	Accounts bool
	// Skills: the leader launches workers with the pinned skills pack.
	Skills bool
}

// BumpEpoch records a new leader and returns its epoch. Only call it while
// holding the leader file lock.
func BumpEpoch(q Q, l Leader) (int64, error) {
	var epoch int64
	err := q.QueryRow(`INSERT INTO leader (id, epoch, pid, pid_start, boot_id, host, acquired_at, kinds_epoch, verify_epoch,
		judge_epoch, act_epoch, follow_epoch, account_epoch, skills_epoch) VALUES (1, 1, ?,?,?,?,?, 1, 1, 1, 1, 1, 1, 1)
		ON CONFLICT(id) DO UPDATE SET epoch = epoch + 1, kinds_epoch = epoch + 1, verify_epoch = epoch + 1,
		judge_epoch = epoch + 1, act_epoch = epoch + 1, follow_epoch = epoch + 1, account_epoch = epoch + 1, skills_epoch = epoch + 1, pid = excluded.pid, pid_start = excluded.pid_start,
		boot_id = excluded.boot_id, host = excluded.host, acquired_at = excluded.acquired_at
		RETURNING epoch`, l.PID, l.PIDStart, l.BootID, l.Host, l.AcquiredAt).Scan(&epoch)
	return epoch, err
}

func CurrentLeader(q Q) (*Leader, error) {
	var l Leader
	err := q.QueryRow(`SELECT epoch, pid, pid_start, boot_id, host, acquired_at, kinds_epoch = epoch,
		verify_epoch = epoch, judge_epoch = epoch, follow_epoch = epoch, account_epoch = epoch, skills_epoch = epoch FROM leader WHERE id = 1`).Scan(&l.Epoch,
		&l.PID, &l.PIDStart, &l.BootID, &l.Host, &l.AcquiredAt, &l.Kinds, &l.Verify, &l.Judge, &l.Follow, &l.Accounts, &l.Skills)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &l, err
}

// ---- audit ----

type AuditRow struct {
	ID      int64
	At      int64
	Actor   string
	LaneID  string
	RunID   int64
	EventID int64
	Action  string
	Before  string
	After   string
	Detail  string
}

func Audit(q Q, a AuditRow) error {
	_, err := q.Exec(`INSERT INTO audit (at, actor, lane_id, run_id, event_id, action, before, after, detail)
		VALUES (?,?,?,?,?,?,?,?,?)`, a.At, a.Actor, a.LaneID, a.RunID, a.EventID, a.Action, a.Before, a.After, a.Detail)
	return err
}

// AuditLog returns the newest audit rows first.
func AuditLog(q Q, laneID string, limit int) ([]AuditRow, error) {
	rows, err := q.Query(`SELECT id, at, actor, lane_id, run_id, event_id, action, before, after, detail FROM audit
		WHERE (? = '' OR lane_id = ?) ORDER BY id DESC LIMIT ?`, laneID, laneID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditRow
	for rows.Next() {
		var a AuditRow
		if err := rows.Scan(&a.ID, &a.At, &a.Actor, &a.LaneID, &a.RunID, &a.EventID, &a.Action, &a.Before, &a.After,
			&a.Detail); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// MoveActor returns who made the newest move of a lane that carried detail,
// or "" if none did.
func MoveActor(q Q, laneID, detail string) (string, error) {
	var actor string
	err := q.QueryRow(`SELECT actor FROM audit WHERE lane_id = ? AND detail = ? AND before != after
		ORDER BY id DESC LIMIT 1`, laneID, detail).Scan(&actor)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return actor, err
}

// ResumedFromBlock reports whether the lane's latest park was a worker's
// blocked report that the captain then resumed, and the worker's reason.
func ResumedFromBlock(q Q, laneID string) (reason string, ok bool, err error) {
	var parkID int64
	var action string
	err = q.QueryRow(`SELECT id, action, detail FROM audit WHERE lane_id = ? AND after = 'parked' AND before != after
		ORDER BY id DESC LIMIT 1`, laneID).Scan(&parkID, &action, &reason)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && action != "blocked") {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	var leave string
	err = q.QueryRow(`SELECT action FROM audit WHERE lane_id = ? AND before = 'parked' AND before != after AND id > ?
		ORDER BY id LIMIT 1`, laneID, parkID).Scan(&leave)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil || leave != "resume" {
		return "", false, err
	}
	return reason, true, nil
}

// ---- messages ----

type Message struct {
	ID          int64
	LaneID      string
	Seq         int
	Text        string
	CreatedAt   int64
	RunID       int64
	Via         string
	DeliveredAt int64
	Rings       int
	RungAt      int64
	GaveUpAt    int64
	AckedAt     int64
}

// State is pending (no worker has it yet), delivered, unacked (the doorbell
// ran out of rings) or acked.
func (m *Message) State() string {
	switch {
	case m.AckedAt > 0:
		return "acked"
	case m.GaveUpAt > 0:
		return "unacked"
	case m.DeliveredAt > 0:
		return "delivered"
	}
	return "pending"
}

const messageCols = `id, lane_id, seq, text, created_at, run_id, via, delivered_at, rings, rung_at, gave_up_at, acked_at`

// InsertMessage stores m as the lane's next message and sets its ID and Seq.
func InsertMessage(q Q, m *Message) error {
	err := q.QueryRow(`INSERT INTO messages (lane_id, seq, text, created_at)
		VALUES (?, (SELECT COALESCE(MAX(seq), 0) + 1 FROM messages WHERE lane_id = ?), ?, ?) RETURNING id, seq`,
		m.LaneID, m.LaneID, m.Text, m.CreatedAt).Scan(&m.ID, &m.Seq)
	return err
}

// SaveMessage writes every mutable message column.
func SaveMessage(q Q, m *Message) error {
	_, err := q.Exec(`UPDATE messages SET run_id = ?, via = ?, delivered_at = ?, rings = ?, rung_at = ?, gave_up_at = ?,
		acked_at = ? WHERE id = ?`, m.RunID, m.Via, m.DeliveredAt, m.Rings, m.RungAt, m.GaveUpAt, m.AckedAt, m.ID)
	return err
}

// Messages lists a lane's messages in order, optionally only unacked ones.
func Messages(q Q, laneID string, unackedOnly bool) ([]Message, error) {
	rows, err := q.Query(`SELECT `+messageCols+` FROM messages WHERE lane_id = ? AND (? = 0 OR acked_at = 0)
		ORDER BY seq`, laneID, unackedOnly)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.ID, &m.LaneID, &m.Seq, &m.Text, &m.CreatedAt, &m.RunID, &m.Via, &m.DeliveredAt,
			&m.Rings, &m.RungAt, &m.GaveUpAt, &m.AckedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// AckMessages marks a lane's messages up to seq through acked and returns how
// many it changed.
func AckMessages(q Q, now int64, laneID string, through int) (int64, error) {
	res, err := q.Exec(`UPDATE messages SET acked_at = ? WHERE lane_id = ? AND seq <= ? AND acked_at = 0`,
		now, laneID, through)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
