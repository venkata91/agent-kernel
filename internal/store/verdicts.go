package store

import "encoding/json"

// Verdict statuses. Rollout step 1 of docs/design/judge-lane.md writes only
// shadow and late.
const (
	VerdictShadow = "shadow"
	VerdictLate   = "late"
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
	Ref         int    `json:"ref"`
	Disposition string `json:"disposition"`
	Note        string `json:"note,omitempty"`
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
	rows, err := q.Query(`SELECT id, lane_id, event_id, judge_lane, class, tier, adapter, model, subject_head,
		subject_occurrence, action, items, reason, confidence, status, rule, created_at, decided_at
		FROM verdicts WHERE lane_id = ? ORDER BY id`, laneID)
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
