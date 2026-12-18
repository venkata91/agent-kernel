package store

import (
	"database/sql"
	"errors"
	"slices"
)

// CanonicalPRURL resolves a URL whose rename the forge verified.
func CanonicalPRURL(q Q, u string) (string, error) {
	if u == "" {
		return "", nil
	}
	var target string
	err := q.QueryRow(`SELECT pr_url FROM pr_url_aliases WHERE old_url = ?`, u).Scan(&target)
	if errors.Is(err, sql.ErrNoRows) {
		return u, nil
	}
	return target, err
}

// RenamePRURL is called only after a forge identity check. It keeps URL
// joins consistent and flattens aliases, including a rename back.
func RenamePRURL(tx *sql.Tx, now int64, old, current string) error {
	from, err := CanonicalPRURL(tx, old)
	if err != nil {
		return err
	}
	to, err := CanonicalPRURL(tx, current)
	if err != nil {
		return err
	}
	if from == current {
		return nil
	}
	keys := []string{from}
	for _, u := range []string{old, to, current} {
		if !slices.Contains(keys, u) {
			keys = append(keys, u)
		}
	}
	if _, err := tx.Exec(`DELETE FROM pr_url_aliases WHERE old_url = ?`, current); err != nil {
		return err
	}
	for _, u := range keys {
		if u == current {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO audit (at, actor, lane_id, action, before, after, detail)
			SELECT ?, 'kernel', id, 'pr_renamed', state, state, ? || pr_url || ?
			FROM lanes WHERE pr_url = ?`, now, "PR was renamed from ", " to "+current, u); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE lanes SET pr_url = ?, updated_at = ? WHERE pr_url = ?`, current, now, u); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE forge_prs SET pr_url = ? WHERE pr_url = ?`, current, u); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE effects SET external_id = ? WHERE external_id = ? AND kind IN ('pr', 'reply')`, current, u); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE pr_url_aliases SET pr_url = ? WHERE pr_url = ?`, current, u); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO pr_url_aliases (old_url, pr_url) VALUES (?, ?)
			ON CONFLICT(old_url) DO UPDATE SET pr_url = excluded.pr_url`, u, current); err != nil {
			return err
		}
	}
	return nil
}
