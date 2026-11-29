package store

import (
	"database/sql"
	"errors"
	"strings"
)

// RecordAttention stores an attention item unless its key is already
// recorded, and returns its id and whether this call added it.
func RecordAttention(q Q, now int64, key, laneID, kind string) (int64, bool, error) {
	var id int64
	err := q.QueryRow(`SELECT id FROM attention WHERE key = ?`, key).Scan(&id)
	if err == nil || !errors.Is(err, sql.ErrNoRows) {
		return id, false, err
	}
	res, err := q.Exec(`INSERT INTO attention (key, lane_id, kind, created_at) VALUES (?,?,?,?)`, key, laneID, kind, now)
	if err != nil {
		return 0, false, err
	}
	id, err = res.LastInsertId()
	return id, true, err
}

// MaxAttention is the id of the newest attention item, or 0.
func MaxAttention(q Q) (int64, error) {
	var id int64
	err := q.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM attention`).Scan(&id)
	return id, err
}

// AttentionBetween maps the keys of items with after < id <= upTo to their ids.
func AttentionBetween(q Q, after, upTo int64) (map[string]int64, error) {
	rows, err := q.Query(`SELECT key, id FROM attention WHERE id > ? AND id <= ?`, after, upTo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var k string
		var id int64
		if err := rows.Scan(&k, &id); err != nil {
			return nil, err
		}
		out[k] = id
	}
	return out, rows.Err()
}

// LastMove is the id of the audit row of the lane's latest state change, or 0.
func LastMove(q Q, laneID string) (int64, error) {
	var id int64
	err := q.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM audit WHERE lane_id = ? AND before != after`, laneID).Scan(&id)
	return id, err
}

// SinceMove returns the lane's audit rows with one of actions written after
// its latest state change, oldest first.
func SinceMove(q Q, laneID string, actions ...string) ([]AuditRow, error) {
	if len(actions) == 0 {
		return nil, nil
	}
	args := []any{laneID}
	for _, a := range actions {
		args = append(args, a)
	}
	args = append(args, laneID)
	rows, err := q.Query(`SELECT id, at, actor, lane_id, run_id, event_id, action, before, after, detail FROM audit
		WHERE lane_id = ? AND action IN (?`+strings.Repeat(", ?", len(actions)-1)+`)
		AND id > (SELECT COALESCE(MAX(id), 0) FROM audit WHERE lane_id = ? AND before != after)
		ORDER BY id`, args...)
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
