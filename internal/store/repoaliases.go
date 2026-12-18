package store

import (
	"database/sql"
	"errors"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
)

var memorySCP = regexp.MustCompile(`^(?:[^@/]+@)?([^:/]+):(.+)$`)

// MemoryOriginKey normalizes git origins for repo notes and lane bindings.
func MemoryOriginKey(raw, top string) string {
	u := strings.TrimSpace(raw)
	trim := func(p string) string { return strings.TrimSuffix(strings.TrimRight(p, "/"), ".git") }
	if strings.Contains(u, "://") {
		if p, err := url.Parse(u); err == nil {
			if p.Scheme == "file" {
				return trim(filepath.Clean(p.Path))
			}
			return strings.ToLower(p.Hostname()) + "/" + trim(strings.TrimLeft(p.Path, "/"))
		}
	}
	if m := memorySCP.FindStringSubmatch(u); m != nil {
		return strings.ToLower(m[1]) + "/" + trim(strings.TrimLeft(m[2], "/"))
	}
	if !filepath.IsAbs(u) {
		u = filepath.Join(top, u)
	}
	return trim(filepath.Clean(u))
}

// BindLaneMemory preserves a lane's verified repo key after its old name is reused.
func BindLaneMemory(q Q, l *Lane) error {
	if l.OriginURL == "" {
		return nil
	}
	_, err := q.Exec(`INSERT INTO memory_lane_repos (lane_id, repo, github_id)
		SELECT ?, repo, github_id FROM memory_repo_aliases WHERE old_key = ?
		ON CONFLICT(lane_id) DO NOTHING`, l.ID, MemoryOriginKey(l.OriginURL, l.Repo))
	return err
}

// BindLaneMemories binds existing lanes after a verified repo rename.
func BindLaneMemories(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT id, origin_url, repo FROM lanes
		WHERE origin_url != '' AND id NOT IN (SELECT lane_id FROM memory_lane_repos)`)
	if err != nil {
		return err
	}
	var keys [][2]string
	for rows.Next() {
		var id, origin, repo string
		if err := rows.Scan(&id, &origin, &repo); err != nil {
			rows.Close()
			return err
		}
		keys = append(keys, [2]string{id, MemoryOriginKey(origin, repo)})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO memory_lane_repos (lane_id, repo, github_id)
		SELECT json_extract(l.value, '$[0]'), a.repo, a.github_id
		FROM json_each(?) l JOIN memory_repo_aliases a ON a.old_key = json_extract(l.value, '$[1]')
		WHERE true ON CONFLICT(lane_id) DO NOTHING`, toJSON(keys))
	return err
}

// HasRepoAliases reports whether reusing key could resolve another repo's notes or PRs.
func HasRepoAliases(q Q, key string) (bool, error) {
	prefix := "https://" + key + "/pull/"
	var found bool
	err := q.QueryRow(`SELECT EXISTS(
		SELECT 1 FROM memory_repo_aliases WHERE old_key = ?
		UNION ALL SELECT 1 FROM pr_url_aliases WHERE substr(old_url, 1, ?) = ?)`,
		key, len(prefix), prefix).Scan(&found)
	return found, err
}

// ExpireRepoAliases drops redirects when GitHub proves a name now belongs
// to another repo. Notes and already-rewritten lanes stay with their repo.
func ExpireRepoAliases(q Q, key, githubID string) error {
	if githubID == "" {
		return errors.New("cannot expire repo aliases without a verified GitHub id")
	}
	if _, err := q.Exec(`DELETE FROM memory_repo_aliases WHERE old_key = ? AND github_id != ?`, key, githubID); err != nil {
		return err
	}
	prefix := "https://" + key + "/pull/"
	_, err := q.Exec(`DELETE FROM pr_url_aliases WHERE substr(old_url, 1, ?) = ? AND github_id != ?`,
		len(prefix), prefix, githubID)
	return err
}
