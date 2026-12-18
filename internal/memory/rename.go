package memory

import (
	"database/sql"
	"slices"

	"github.com/venkata91/agent-kernel/internal/store"
)

// Rekey moves all repo notes and aliases in the caller's transaction.
// Duplicate notes retain the newest row, including its review status.
func Rekey(tx *sql.Tx, old, current string) error {
	oldKey, err := store.MemoryRepo(tx, old)
	if err != nil {
		return err
	}
	targetKey, err := store.MemoryRepo(tx, current)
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
	keys := []string{oldKey}
	for _, key := range []string{targetKey, currentKey} {
		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	all := []store.Memory{}
	for _, key := range keys {
		ms, err := store.ListMemory(tx, store.MemoryFilter{Scope: Repo, Repo: key})
		if err != nil {
			return err
		}
		all = append(all, ms...)
	}
	winners := map[string]store.Memory{}
	for _, m := range all {
		norm := Normalize(m.Text)
		w, ok := winners[norm]
		if !ok || newer(m, w) {
			winners[norm] = m
		}
	}
	for _, m := range all {
		w := winners[Normalize(m.Text)]
		if m.ID == w.ID {
			if _, err := tx.Exec(`UPDATE memory SET repo = ?, norm = ? WHERE id = ?`, currentKey, Normalize(m.Text), m.ID); err != nil {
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
	for _, key := range keys {
		if key == currentKey {
			continue
		}
		if _, err := tx.Exec(`UPDATE memory_repo_aliases SET repo = ? WHERE repo = ?`, currentKey, key); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO memory_repo_aliases (old_key, repo) VALUES (?, ?)
			ON CONFLICT(old_key) DO UPDATE SET repo = excluded.repo`, key, currentKey); err != nil {
			return err
		}
	}
	return nil
}

func newer(a, b store.Memory) bool {
	at, bt := max(a.CreatedAt, a.ReinforcedAt, a.ArchivedAt), max(b.CreatedAt, b.ReinforcedAt, b.ArchivedAt)
	return at > bt || at == bt && a.ID > b.ID
}
