package store

import (
	"database/sql"
	"errors"
)

// Ruling is a call a worker made on its own and kept going.
type Ruling struct {
	ID        int64  `json:"id"`
	LaneID    string `json:"lane_id"`
	RunID     int64  `json:"run_id"`
	What      string `json:"what"`
	Why       string `json:"why"`
	Cost      string `json:"cost"`      // what it costs if the call is wrong
	UndoneAt  int64  `json:"undone_at"` // when the user undid it; 0 if they haven't
	CreatedAt int64  `json:"created_at"`
}

// ErrUndone is UndoRuling's refusal of a ruling already undone.
var ErrUndone = errors.New("already undone")

func InsertRuling(q Q, r *Ruling) error {
	res, err := q.Exec(`INSERT INTO rulings (lane_id, run_id, what, why, cost, created_at) VALUES (?,?,?,?,?,?)`,
		r.LaneID, r.RunID, r.What, r.Why, r.Cost, r.CreatedAt)
	if err != nil {
		return err
	}
	r.ID, err = res.LastInsertId()
	return err
}

const rulingCols = `id, lane_id, run_id, what, why, cost, undone_at, created_at`

func scanRuling(sc interface{ Scan(...any) error }) (Ruling, error) {
	var r Ruling
	err := sc.Scan(&r.ID, &r.LaneID, &r.RunID, &r.What, &r.Why, &r.Cost, &r.UndoneAt, &r.CreatedAt)
	return r, err
}

// LaneRulings lists a lane's rulings, oldest first.
func LaneRulings(q Q, laneID string) ([]Ruling, error) {
	rows, err := q.Query(`SELECT `+rulingCols+` FROM rulings WHERE lane_id = ? ORDER BY id`, laneID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Ruling
	for rows.Next() {
		r, err := scanRuling(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UndoRuling marks ruling id undone at now and returns it. A ruling undone
// before is refused with ErrUndone and returned as it was.
func UndoRuling(q Q, now, id int64) (*Ruling, error) {
	res, err := q.Exec(`UPDATE rulings SET undone_at = ? WHERE id = ? AND undone_at = 0`, now, id)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	r, err := scanRuling(q.QueryRow(`SELECT `+rulingCols+` FROM rulings WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return &r, ErrUndone
	}
	return &r, nil
}
