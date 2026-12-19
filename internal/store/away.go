package store

import (
	"errors"
	"strings"
	"unicode/utf8"
)

type AwayAction struct {
	ID        int64  `json:"id"`
	AwayID    int64  `json:"away_id"`
	MandateID int64  `json:"mandate_id"`
	At        int64  `json:"at"`
	Action    string `json:"action"`
	Mandate   string `json:"mandate"`
	LaneID    string `json:"lane,omitempty"`
	EventID   int64  `json:"event,omitempty"`
	Session   string `json:"session,omitempty"`
	Status    string `json:"status"`
	Result    string `json:"result,omitempty"`
}

// RecordAwayAction must share a transaction with the command it attributes.
func RecordAwayAction(q Q, now int64, a AwayAction) error {
	p, err := GetPresence(q)
	if err != nil {
		return err
	}
	if p.Mode != Away {
		return errors.New("mandate is for away mode only; nothing was recorded")
	}
	if !validMandateQuote(p.Instructions, a.Mandate) {
		return errors.New("mandate must quote a whole line or at least 8 characters from the current away mandate; " +
			"if the user is back, call set_mode present first; nothing was recorded")
	}
	if strings.TrimSpace(a.Action) == "" {
		return errors.New("action is required; describe what happened and its outcome")
	}
	if err := StartAway(q, &p); err != nil {
		return err
	}
	if err := SetPresence(q, p); err != nil {
		return err
	}
	_, err = q.Exec(`INSERT INTO away_actions (away_id, mandate_id, at, action, mandate, lane_id, event_id, session)
		VALUES (?,(SELECT MAX(id) FROM away_mandates WHERE away_id = ?),?,?,?,?,?,?)`,
		p.AwayID, p.AwayID, now, a.Action, a.Mandate, a.LaneID, a.EventID, a.Session)
	return err
}

func validMandateQuote(words, quote string) bool {
	text := strings.TrimSpace(quote)
	if text == "" || !strings.Contains(words, quote) {
		return false
	}
	if utf8.RuneCountInString(text) >= 8 {
		return true
	}
	for line := range strings.SplitSeq(words, "\n") {
		if strings.TrimSpace(line) == text {
			return true
		}
	}
	return false
}

func AwayActions(q Q, since, now int64, includeWindow ...int64) ([]AwayAction, error) {
	var returning int64
	if len(includeWindow) > 0 {
		returning = includeWindow[0]
	}
	rows, err := q.Query(`SELECT a.id, a.away_id, a.mandate_id, a.at, a.action, a.mandate, a.lane_id,
		a.event_id, a.session, COALESCE(e.status, 'recorded'),
		CASE WHEN e.last_error != '' AND e.status != 'done' THEN e.last_error ELSE COALESCE(e.result, '') END
		FROM away_actions a LEFT JOIN events e ON e.id = a.event_id
		WHERE a.away_id IN (
			SELECT id FROM away_windows WHERE entered_at <= ? AND (ended_at = 0 OR ended_at > ? OR id = ?)
		) AND a.at <= ? ORDER BY a.at, a.id`, now, since, returning, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AwayAction{}
	for rows.Next() {
		var a AwayAction
		if err := rows.Scan(&a.ID, &a.AwayID, &a.MandateID, &a.At, &a.Action, &a.Mandate, &a.LaneID,
			&a.EventID, &a.Session, &a.Status, &a.Result); err != nil {
			return nil, err
		}
		if a.Status == "done" && strings.HasPrefix(a.Result, "rejected: ") {
			a.Status = "rejected"
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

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
func AwayMandates(q Q, since, now int64, includeWindow ...int64) ([]AwayMandate, error) {
	var returning int64
	if len(includeWindow) > 0 {
		returning = includeWindow[0]
	}
	rows, err := q.Query(`SELECT m.id, m.away_id, m.at, m.words, m.expected_return, m.session
		FROM away_mandates m JOIN away_windows w ON w.id = m.away_id
		WHERE w.entered_at <= ? AND (w.ended_at = 0 OR w.ended_at > ? OR w.id = ?) ORDER BY m.id`, now, since, returning)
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
