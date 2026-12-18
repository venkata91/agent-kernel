package store

// AwayMandate is one verbatim version of the user's mandate.
type AwayMandate struct {
	ID             int64  `json:"id"`
	AwayID         int64  `json:"away_id"`
	At             int64  `json:"at"`
	Words          string `json:"words"`
	ExpectedReturn string `json:"expected_return,omitempty"`
	Session        string `json:"session"`
}

// StartAway also upgrades an away record written by an older kernel.
func StartAway(q Q, p *Presence) error {
	if p.AwayID != 0 {
		return nil
	}
	r, err := q.Exec(`INSERT INTO away_windows (entered_at) VALUES (?)`, p.Since)
	if err != nil {
		return err
	}
	if p.AwayID, err = r.LastInsertId(); err != nil {
		return err
	}
	return SaveMandate(q, *p, p.Since)
}

func SaveMandate(q Q, p Presence, at int64) error {
	_, err := q.Exec(`INSERT INTO away_mandates (away_id, at, words, expected_return, session) VALUES (?,?,?,?,?)`,
		p.AwayID, at, p.Instructions, p.ExpectedReturn, p.Session)
	return err
}

func EndAway(q Q, id, now int64) error {
	_, err := q.Exec(`UPDATE away_windows SET ended_at = ? WHERE id = ?`, now, id)
	return err
}

// AwayMandates includes every version in each away window that overlaps the
// brief, even when the words were replaced before its start.
func AwayMandates(q Q, since, now int64) ([]AwayMandate, error) {
	rows, err := q.Query(`SELECT m.id, m.away_id, m.at, m.words, m.expected_return, m.session
		FROM away_mandates m JOIN away_windows w ON w.id = m.away_id
		WHERE w.entered_at <= ? AND (w.ended_at = 0 OR w.ended_at >= ?) ORDER BY m.id`, now, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AwayMandate{}
	for rows.Next() {
		var m AwayMandate
		if err := rows.Scan(&m.ID, &m.AwayID, &m.At, &m.Words, &m.ExpectedReturn, &m.Session); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
