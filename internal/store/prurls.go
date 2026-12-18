package store

import (
	"database/sql"
	"errors"
	"net/url"
	"slices"
	"strings"
)

// stalePRURLSQL rewrites only an older snapshot of a lane already moved to
// the target. A new lane or PR at a reused name keeps its own URL.
func stalePRURLSQL(laneID string) string {
	return `COALESCE((SELECT a.pr_url FROM pr_lane_aliases a JOIN lanes l ON l.id = a.lane_id AND l.pr_url = a.pr_url
		WHERE l.id = ` + laneID + ` AND a.old_url = ?), ?)`
}

func CanonicalLanePRURL(q Q, laneID, u string) (string, error) {
	if u == "" {
		return "", nil
	}
	var target string
	err := q.QueryRow(`SELECT `+stalePRURLSQL("?"), laneID, u, u).Scan(&target)
	return target, err
}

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
func RenamePRURL(tx *sql.Tx, now int64, old, current, githubID string) error {
	for _, raw := range []string{old, current} {
		u, err := url.Parse(raw)
		if err != nil {
			return err
		}
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) != 4 || parts[2] != "pull" {
			return errors.New("cannot rename an invalid PR URL")
		}
		if err := ExpireRepoAliases(tx, u.Host+"/"+parts[0]+"/"+parts[1], githubID); err != nil {
			return err
		}
	}
	from, err := CanonicalPRURL(tx, old)
	if err != nil {
		return err
	}
	if from == current {
		return nil
	}
	keys := []string{from}
	for _, u := range []string{old, current} {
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
		if _, err := tx.Exec(`DELETE FROM pr_lane_aliases WHERE old_url = ?
			AND lane_id IN (SELECT id FROM lanes WHERE pr_url = ?)`, current, u); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE pr_lane_aliases SET pr_url = ?, github_id = ?
			WHERE pr_url = ? AND (github_id = ? OR github_id = '')
			AND lane_id IN (SELECT id FROM lanes WHERE pr_url = ?)`, current, githubID, u, githubID, u); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO pr_lane_aliases (lane_id, old_url, pr_url, github_id)
			SELECT id, ?, ?, ? FROM lanes WHERE pr_url = ?
			ON CONFLICT(lane_id, old_url) DO UPDATE SET pr_url = excluded.pr_url, github_id = excluded.github_id`,
			u, current, githubID, u); err != nil {
			return err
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
		if _, err := tx.Exec(`UPDATE pr_url_aliases SET pr_url = ? WHERE pr_url = ? AND github_id = ?`, current, u, githubID); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO pr_url_aliases (old_url, pr_url, github_id) VALUES (?, ?, ?)
			ON CONFLICT(old_url) DO UPDATE SET pr_url = excluded.pr_url, github_id = excluded.github_id`, u, current, githubID); err != nil {
			return err
		}
	}
	return nil
}
