package store

import (
	"database/sql"
	"errors"
	"strconv"
	"strings"
)

// Presence modes.
const (
	Present = "present"
	Away    = "away"
	Quiet   = "quiet"
)

// Presence is the captain's mode. Since and AuditMark say when it was set;
// both are 0 for a home that was never put in a mode.
type Presence struct {
	Mode           string
	Since          int64
	AuditMark      int64
	Instructions   string
	AwayID         int64
	ExpectedReturn string
	Session        string
}

func GetPresence(q Q) (Presence, error) {
	p := Presence{Mode: Present}
	err := q.QueryRow(`SELECT mode, since, audit_mark, instructions, away_id, expected_return, session FROM presence WHERE id = 1`).
		Scan(&p.Mode, &p.Since, &p.AuditMark, &p.Instructions, &p.AwayID, &p.ExpectedReturn, &p.Session)
	if errors.Is(err, sql.ErrNoRows) {
		return Presence{Mode: Present}, nil
	}
	return p, err
}

// SetPresence records p as the captain's mode.
func SetPresence(q Q, p Presence) error {
	_, err := q.Exec(`INSERT INTO presence (id, mode, since, audit_mark, instructions, away_id, expected_return, session) VALUES (1,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET mode = excluded.mode, since = excluded.since, audit_mark = excluded.audit_mark,
		instructions = excluded.instructions, away_id = excluded.away_id, expected_return = excluded.expected_return,
		session = excluded.session`, p.Mode, p.Since, p.AuditMark, p.Instructions, p.AwayID, p.ExpectedReturn, p.Session)
	return err
}

// MaxAudit is the id of the newest audit row, or 0.
func MaxAudit(q Q) (int64, error) {
	var id int64
	err := q.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM audit`).Scan(&id)
	return id, err
}

// AuditBefore is the id of the newest audit row at or before at, or 0.
func AuditBefore(q Q, at int64) (int64, error) {
	var id int64
	err := q.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM audit WHERE at <= ?`, at).Scan(&id)
	return id, err
}

// Seen is when a user last caught up. A user who never did has At 0.
type Seen struct {
	At        int64
	AuditMark int64
}

func GetSeen(q Q, user string) (Seen, error) {
	var s Seen
	err := q.QueryRow(`SELECT at, audit_mark FROM seen WHERE user = ?`, user).Scan(&s.At, &s.AuditMark)
	if errors.Is(err, sql.ErrNoRows) {
		return Seen{}, nil
	}
	return s, err
}

// MarkSeen records that user caught up at now, through audit row mark.
func MarkSeen(q Q, user string, now, mark int64) error {
	_, err := q.Exec(`INSERT INTO seen (user, at, audit_mark) VALUES (?,?,?)
		ON CONFLICT(user) DO UPDATE SET at = excluded.at, audit_mark = excluded.audit_mark`, user, now, mark)
	return err
}

// MovesSince returns each lane's latest state change after audit row after,
// oldest first.
func MovesSince(q Q, after int64) ([]AuditRow, error) {
	rows, err := q.Query(`SELECT id, at, actor, lane_id, run_id, event_id, action, before, after, detail FROM audit
		WHERE id IN (SELECT MAX(id) FROM audit WHERE id > ? AND lane_id != '' AND before != after GROUP BY lane_id)
		ORDER BY id`, after)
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

// AuditSince lists the audit rows after row after with one of actions,
// oldest first.
func AuditSince(q Q, after int64, actions ...string) ([]AuditRow, error) {
	args := []any{after}
	marks := make([]string, len(actions))
	for i, a := range actions {
		marks[i], args = "?", append(args, a)
	}
	rows, err := q.Query(`SELECT id, at, actor, lane_id, run_id, event_id, action, before, after, detail FROM audit
		WHERE id > ? AND action IN (`+strings.Join(marks, ",")+`) ORDER BY id`, args...)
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

// AnsweredSince lists decisions answered at or after at, oldest first.
func AnsweredSince(q Q, at int64) ([]Decision, error) {
	all, err := Decisions(q, "", false)
	if err != nil {
		return nil, err
	}
	var out []Decision
	for _, d := range all {
		if d.Status == "answered" && d.AnsweredAt >= at {
			out = append(out, d)
		}
	}
	return out, nil
}

// LeaderNotify reads what the current leader recorded when it started: known
// is false for a leader from a build that predates away and quiet modes (it
// records nothing for its epoch), and notify says whether it has a notify
// command.
func LeaderNotify(q Q) (known, notify bool, err error) {
	l, err := CurrentLeader(q)
	if errors.Is(err, ErrNotFound) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	v, ok, err := MetaValue(q, NotifyMeta)
	if err != nil || !ok {
		return false, false, err
	}
	epoch, on, _ := strings.Cut(v, ":")
	if epoch != strconv.FormatInt(l.Epoch, 10) {
		return false, false, nil
	}
	return true, on == "1", nil
}

// LeaderHarnesses returns the harnesses the current leader can launch. known
// is false when there is no leader or it did not say.
func LeaderHarnesses(q Q) (names []string, known bool, err error) {
	l, err := CurrentLeader(q)
	if errors.Is(err, ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	v, ok, err := MetaValue(q, HarnessesMeta)
	if err != nil || !ok {
		return nil, false, err
	}
	epoch, list, _ := strings.Cut(v, ":")
	if epoch != strconv.FormatInt(l.Epoch, 10) {
		return nil, false, nil
	}
	return strings.Split(list, ","), true, nil
}
