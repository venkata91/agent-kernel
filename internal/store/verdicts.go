package store

import (
	"database/sql"
	"encoding/json"
	"errors"
)

// Verdict statuses (docs/design/judge-lane.md). Rollout steps 1 and 2 apply
// no verdict. Applied and escalated are the forge poller's, whose verdicts
// move nothing but reach the captain; escalated means the rules left the
// decision to the captain.
const (
	VerdictApplied   = "applied"
	VerdictShadow    = "shadow"
	VerdictLate      = "late"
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
		subject_occurrence, action, items, reason, confidence, status, rule, created_at, decided_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, v.LaneID, v.EventID, v.JudgeLane, v.Class, v.Tier, v.Adapter,
		v.Model, v.SubjectHead, v.SubjectOccurrence, v.Action, string(items), v.Reason, v.Confidence, v.Status, v.Rule,
		v.CreatedAt, v.DecidedAt)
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
		subject_occurrence, action, items, reason, confidence, status, rule, created_at, decided_at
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
			&v.CreatedAt, &v.DecidedAt); err != nil {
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
	var v Verdict
	var items string
	err := q.QueryRow(`SELECT id, lane_id, event_id, judge_lane, class, tier, adapter, model, subject_head,
		subject_occurrence, action, items, reason, confidence, status, rule, created_at, decided_at
		FROM verdicts WHERE id = ?`, id).Scan(&v.ID, &v.LaneID, &v.EventID, &v.JudgeLane, &v.Class, &v.Tier, &v.Adapter,
		&v.Model, &v.SubjectHead, &v.SubjectOccurrence, &v.Action, &items, &v.Reason, &v.Confidence, &v.Status, &v.Rule,
		&v.CreatedAt, &v.DecidedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &v, json.Unmarshal([]byte(items), &v.Items)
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
