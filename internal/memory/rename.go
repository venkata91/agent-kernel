package memory

import (
	"database/sql"

	"github.com/venkata91/agent-kernel/internal/store"
)

// Rekey moves this repo's notes, not the notes behind a reused target name.
// The caller supplies the GitHub id verified for both names.
func Rekey(tx *sql.Tx, old, current, githubID string) error {
	if err := store.ExpireRepoAliases(tx, old, githubID); err != nil {
		return err
	}
	oldKey, err := store.MemoryRepo(tx, old)
	if err != nil {
		return err
	}
	currentKey := current
	if oldKey == currentKey {
		return nil
	}
	// A repo may return to a name that already aliases its current key.
	if _, err := tx.Exec(`DELETE FROM memory_repo_aliases WHERE old_key = ?`, currentKey); err != nil {
		return err
	}
	keys := []string{oldKey, currentKey}
	all := []store.Memory{}
	for _, key := range keys {
		ms, err := store.ListMemory(tx, store.MemoryFilter{Scope: Repo, Repo: key})
		if err != nil {
			return err
		}
		all = append(all, ms...)
	}
	winners := map[string]store.Memory{}
	rank := map[string]int{Active: 3, Unreviewed: 2, Archived: 1}
	for _, m := range all {
		norm := Normalize(m.Text)
		w, ok := winners[norm]
		if !ok || rank[m.Status] > rank[w.Status] || rank[m.Status] == rank[w.Status] && newer(m, w) {
			winners[norm] = m
		}
	}
	for _, m := range all {
		norm := Normalize(m.Text)
		w := winners[norm]
		w.Reinforced, w.ReinforcedAt = max(w.Reinforced, m.Reinforced), max(w.ReinforcedAt, m.ReinforcedAt)
		winners[norm] = w
	}
	for _, m := range all {
		w := winners[Normalize(m.Text)]
		if m.ID == w.ID {
			if _, err := tx.Exec(`UPDATE memory SET repo = ?, norm = ?, reinforced = ?, reinforced_at = ? WHERE id = ?`,
				currentKey, Normalize(w.Text), w.Reinforced, w.ReinforcedAt, w.ID); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.Exec(`UPDATE memory_note_aliases SET note_id = ? WHERE note_id = ?`, w.ID, m.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO memory_note_aliases (old_id, note_id) VALUES (?, ?)`, m.ID, w.ID); err != nil {
			return err
		}
		for _, column := range []string{"corrects", "replaced_by"} {
			if _, err := tx.Exec(`UPDATE memory SET `+column+` = ? WHERE `+column+` = ?`, w.ID, m.ID); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`DELETE FROM memory WHERE id = ?`, m.ID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE memory SET corrects = CASE WHEN corrects = id THEN 0 ELSE corrects END,
		replaced_by = CASE WHEN replaced_by = id THEN 0 ELSE replaced_by END WHERE scope = 'repo' AND repo = ?`, currentKey); err != nil {
		return err
	}
	for _, key := range keys {
		if key == currentKey {
			continue
		}
		if _, err := tx.Exec(`UPDATE memory_repo_aliases SET repo = ? WHERE repo = ? AND github_id = ?`, currentKey, key, githubID); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO memory_repo_aliases (old_key, repo, github_id) VALUES (?, ?, ?)
			ON CONFLICT(old_key) DO UPDATE SET repo = excluded.repo, github_id = excluded.github_id`, key, currentKey, githubID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE memory_lane_repos SET repo = ?, github_id = ?
		WHERE repo = ? AND (github_id = ? OR github_id = '')`, currentKey, githubID, oldKey, githubID); err != nil {
		return err
	}
	lanes, err := store.ListLanes(tx, "")
	if err != nil {
		return err
	}
	for i := range lanes {
		if err := store.BindLaneMemory(tx, &lanes[i]); err != nil {
			return err
		}
	}
	return nil
}

func newer(a, b store.Memory) bool {
	at, bt := max(a.CreatedAt, a.ReinforcedAt, a.ArchivedAt), max(b.CreatedAt, b.ReinforcedAt, b.ArchivedAt)
	return at > bt || at == bt && a.ID > b.ID
}
