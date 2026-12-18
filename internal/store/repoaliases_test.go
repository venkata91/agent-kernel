package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func TestUpgradeRepoAliasBindings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ak.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	const old, current = "https://github.com/old/r/pull/7", "https://github.com/new/r/pull/7"
	l := &Lane{ID: "older-lane", OriginURL: "git@github.com:old/r.git", PRURL: old}
	if err := InsertLane(s.DB, l); err != nil {
		t.Fatal(err)
	}
	if err := s.Tx(func(tx *sql.Tx) error { return RenamePRURL(tx, 1, old, current, "42") }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO memory_repo_aliases (old_key, repo, github_id)
		VALUES ('github.com/old/r', 'github.com/new/r', '42');
		DROP TABLE pr_lane_aliases;
		DROP TABLE memory_lane_repos;
		ALTER TABLE pr_url_aliases DROP COLUMN github_id;
		ALTER TABLE memory_repo_aliases DROP COLUMN github_id;`); err != nil {
		t.Fatal(err)
	}
	if err := ClearMeta(s.DB, repoAliasesBound); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := ExpireRepoAliases(s.DB, "github.com/old/r", "99"); err != nil {
		t.Fatal(err)
	}
	if err := SaveLane(s.DB, l, 2); err != nil {
		t.Fatal(err)
	}
	if got, err := GetLane(s.DB, l.ID); err != nil || got.PRURL != current {
		t.Fatalf("upgrade lost the older PR's binding: %+v, %v", got, err)
	}
	var key string
	if err := s.DB.QueryRow(`SELECT repo FROM memory_lane_repos WHERE lane_id = ?`, l.ID).Scan(&key); err != nil || key != "github.com/new/r" {
		t.Fatalf("upgrade lost the older lane's notes: %q, %v", key, err)
	}
	const next = "https://github.com/next/r/pull/7"
	if err := s.Tx(func(tx *sql.Tx) error { return RenamePRURL(tx, 3, current, next, "42") }); err != nil {
		t.Fatal(err)
	}
	l.PRURL = old
	if err := SaveLane(s.DB, l, 4); err != nil {
		t.Fatal(err)
	}
	if got, err := GetLane(s.DB, l.ID); err != nil || got.PRURL != next {
		t.Fatalf("upgrade lost an alias on the next rename: %+v, %v", got, err)
	}
}
