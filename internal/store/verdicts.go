package store

import (
	"encoding/json"
)

// Verdict statuses (docs/design/judge-lane.md). A verdict on the kernel's own
// decisions is applied, refused by a hard rule (Rule names it), stale or late
// (hard rule 9), or passed up. Shadow is from rollout steps 1 and 2, which
// applied nothing. The forge poller's verdicts move nothing but reach the
// captain; escalated means the rules left the decision to the captain.
const (
	VerdictApplied   = "applied"
	VerdictShadow    = "shadow"
	VerdictLate      = "late"
	VerdictStale     = "stale"
	VerdictRefused   = "refused"
	VerdictPassedUp  = "passed_up"
	VerdictEscalated = "escalated"
)

// Verdict is one tier's answer to a kernel.decide event.
type Verdict struct {
	ID                int64
	LaneID            string
	EventID           int64
	JudgeLane         string
	Class             string
	Tier              string
	Adapter           string
	Model             string
	SubjectHead       string
	SubjectOccurrence string
	Action            string
	Items             []VerdictItem
	Reason            string
	Confidence        string
	Status            string
	Rule              string
	CreatedAt         int64
	DecidedAt         int64
	RunID             int64 // the run the decision was raised for
	Answer            int   // an answer's option, from 1
}

// VerdictItem gives one numbered input item, such as a finding, a disposition.
type VerdictItem struct {
	Ref         int    `json:"ref" jsonschema:"the item's number in your brief"`
	Disposition string `json:"disposition" jsonschema:"must_fix or nit"`
	Note        string `json:"note,omitempty" jsonschema:"at most 200 characters"`
}

func InsertVerdict(q Q, v *Verdict) error {
	items, err := json.Marshal(v.Items)
	if err != nil {
		return err
	}
	if v.Items == nil {
		items = []byte("[]")
	}
	res, err := q.Exec(`INSERT INTO verdicts (lane_id, event_id, judge_lane, class, tier, adapter, model, subject_head,
		subject_occurrence, action, items, reason, confidence, status, rule, created_at, decided_at, run_id, answer)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, v.LaneID, v.EventID, v.JudgeLane, v.Class, v.Tier, v.Adapter,
		v.Model, v.SubjectHead, v.SubjectOccurrence, v.Action, string(items), v.Reason, v.Confidence, v.Status, v.Rule,
		v.CreatedAt, v.DecidedAt, v.RunID, v.Answer)
	if err != nil {
		return err
	}
	v.ID, err = res.LastInsertId()
	return err
}

// Verdicts lists a lane's verdicts, oldest first.
func Verdicts(q Q, laneID string) ([]Verdict, error) {
	return queryVerdicts(q, `WHERE lane_id = ? ORDER BY id`, laneID)
}

func queryVerdicts(q Q, where string, args ...any) ([]Verdict, error) {
	rows, err := q.Query(`SELECT id, lane_id, event_id, judge_lane, class, tier, adapter, model, subject_head,
		subject_occurrence, action, items, reason, confidence, status, rule, created_at, decided_at, run_id, answer
		FROM verdicts `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Verdict
	for rows.Next() {
		var v Verdict
		var items string
		if err := rows.Scan(&v.ID, &v.LaneID, &v.EventID, &v.JudgeLane, &v.Class, &v.Tier, &v.Adapter, &v.Model,
			&v.SubjectHead, &v.SubjectOccurrence, &v.Action, &items, &v.Reason, &v.Confidence, &v.Status, &v.Rule,
			&v.CreatedAt, &v.DecidedAt, &v.RunID, &v.Answer); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(items), &v.Items); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// GetVerdict reads one verdict.
func GetVerdict(q Q, id int64) (*Verdict, error) {
	vs, err := queryVerdicts(q, `WHERE id = ?`, id)
	if err != nil {
		return nil, err
	}
	if len(vs) == 0 {
		return nil, ErrNotFound
	}
	return &vs[0], nil
}

// KernelJudgeVerdicts lists the verdicts on the kernel's own decisions that
// may show as a judge item: escalations and refusals, oldest first. A worker
// question's draft goes on its question item, and no second item appears.
func KernelJudgeVerdicts(q Q) ([]Verdict, error) {
	return queryVerdicts(q, `WHERE class IN ('review_done', 'worker_stuck', 'side_finding')
		AND subject_occurrence NOT LIKE 'forge:%'
		AND (status = 'refused' OR (status = 'applied' AND action = 'escalate'))
		AND lane_id IN (SELECT id FROM lanes WHERE state NOT IN ('closed', 'cancelled'))
		ORDER BY id`)
}

// Rereviewed reports whether laneID already had a rereview applied for head
// (hard rule 5).
func Rereviewed(q Q, laneID, head string) (bool, error) {
	var n int
	err := q.QueryRow(`SELECT COUNT(*) FROM verdicts WHERE lane_id = ? AND subject_head = ? AND action = 'rereview'
		AND status = 'applied'`, laneID, head).Scan(&n)
	return n > 0, err
}

// LastRunVerdict is the newest worker_stuck verdict id for run runID, or 0.
func LastRunVerdict(q Q, runID int64) (int64, error) {
	var id int64
	err := q.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM verdicts WHERE run_id = ? AND class = 'worker_stuck'`, runID).Scan(&id)
	return id, err
}

// ---- side findings ----

// Side finding statuses.
const (
	SideOpen      = "open"
	SideRecorded  = "recorded"
	SideIgnored   = "ignored"
	SideEscalated = "escalated"
)

// SideFinding is a problem a worker saw outside its task.
type SideFinding struct {
	ID        int64
	LaneID    string
	RunID     int64
	Idx       int
	Text      string
	Status    string
	VerdictID int64
	Reason    string
	CreatedAt int64
	UpdatedAt int64
}

// InsertSideFinding stores f once per run and index, and sets f.ID.
func InsertSideFinding(q Q, f *SideFinding) error {
	if _, err := q.Exec(`INSERT OR IGNORE INTO side_findings (lane_id, run_id, idx, text, created_at, updated_at)
		VALUES (?,?,?,?,?,?)`, f.LaneID, f.RunID, f.Idx, f.Text, f.CreatedAt, f.CreatedAt); err != nil {
		return err
	}
	return q.QueryRow(`SELECT id, status FROM side_findings WHERE run_id = ? AND idx = ?`, f.RunID, f.Idx).
		Scan(&f.ID, &f.Status)
}

// GetSideFinding reads run runID's finding idx.
func GetSideFinding(q Q, runID int64, idx int) (*SideFinding, error) {
	fs, err := querySideFindings(q, `WHERE run_id = ? AND idx = ?`, runID, idx)
	if err != nil {
		return nil, err
	}
	if len(fs) == 0 {
		return nil, ErrNotFound
	}
	return &fs[0], nil
}

// SettleSideFinding records what verdict verdictID did with finding id.
func SettleSideFinding(q Q, now, id int64, status string, verdictID int64, reason string) error {
	_, err := q.Exec(`UPDATE side_findings SET status = ?, verdict_id = ?, reason = ?, updated_at = ? WHERE id = ?`,
		status, verdictID, reason, now, id)
	return err
}

// SideFindingsSince lists the findings raised or settled at or after at,
// oldest first.
func SideFindingsSince(q Q, at int64) ([]SideFinding, error) {
	return querySideFindings(q, `WHERE updated_at >= ? ORDER BY id`, at)
}

func querySideFindings(q Q, where string, args ...any) ([]SideFinding, error) {
	rows, err := q.Query(`SELECT id, lane_id, run_id, idx, text, status, verdict_id, reason, created_at, updated_at
		FROM side_findings `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SideFinding
	for rows.Next() {
		var f SideFinding
		if err := rows.Scan(&f.ID, &f.LaneID, &f.RunID, &f.Idx, &f.Text, &f.Status, &f.VerdictID, &f.Reason,
			&f.CreatedAt, &f.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// JudgeRuns counts judge lanes: those made for lane laneID, those of them
// for class, and those made for any lane of repo since since.
func JudgeRuns(q Q, laneID, class, repo string, since int64) (forLane, forClass, forRepo int, err error) {
	err = q.QueryRow(`SELECT
		COUNT(CASE WHEN judge_of = ? THEN 1 END),
		COUNT(CASE WHEN judge_of = ? AND json_extract(judge, '$.class') = ? THEN 1 END),
		COUNT(CASE WHEN repo = ? AND created_at >= ? THEN 1 END)
		FROM lanes WHERE pack = 'judge'`, laneID, laneID, class, repo, since).Scan(&forLane, &forClass, &forRepo)
	return
}
