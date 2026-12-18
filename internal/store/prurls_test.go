package store

import (
	"database/sql"
	"errors"
	"testing"
)

func TestPRRenameStaleWriters(t *testing.T) {
	s := open(t)
	const old, current = "https://github.com/old/r/pull/7", "https://github.com/new/r/pull/7"
	l := &Lane{ID: "l1", State: "following", PRURL: old}
	if err := InsertLane(s.DB, l); err != nil {
		t.Fatal(err)
	}
	f := &ForgePR{LaneID: l.ID, PRURL: old, Status: `{"state":"OPEN"}`, NextAt: 200}
	if err := SaveForgePR(s.DB, f); err != nil {
		t.Fatal(err)
	}
	if err := s.Tx(func(tx *sql.Tx) error { return RenamePRURL(tx, 100, old, current, "42") }); err != nil {
		t.Fatal(err)
	}
	if err := ExpireRepoAliases(s.DB, "github.com/old/r", "99"); err != nil {
		t.Fatal(err)
	}
	// A delivery, poll or adopted run may still hold a pre-rename snapshot.
	if err := SaveLane(s.DB, l, 101); err != nil {
		t.Fatal(err)
	}
	if err := SaveForgePR(s.DB, f); err != nil {
		t.Fatal(err)
	}
	got, err := GetLane(s.DB, l.ID)
	if err != nil || got.PRURL != current || l.PRURL != current {
		t.Fatalf("stale lane reverted rename: %+v, %v", got, err)
	}
	polled, err := GetForgePR(s.DB, l.ID)
	if err != nil || polled.PRURL != current || f.PRURL != current {
		t.Fatalf("stale poll reverted rename: %+v, %v", polled, err)
	}
	if due, err := ForgeDue(s.DB, 101); err != nil || len(due) != 0 {
		t.Fatalf("URL-only change restarted polling early: %+v, %v", due, err)
	}
	e, err := EnsureEffect(s.DB, 100, l.ID, "reply", "reply:l1:1")
	if err != nil {
		t.Fatal(err)
	}
	if err := FinishEffect(s.DB, 101, e.ID, "done", old, "reply"); err != nil {
		t.Fatal(err)
	}
	effects, err := LaneEffects(s.DB, l.ID)
	if err != nil || len(effects) != 1 || effects[0].ExternalID != current {
		t.Fatalf("reply kept old URL: %+v, %v", effects, err)
	}
	if err := InsertLane(s.DB, &Lane{ID: "adopted", State: "running", PRURL: old}); err != nil {
		t.Fatal(err)
	}
	if adopted, err := GetLane(s.DB, "adopted"); err != nil || adopted.PRURL != old {
		t.Fatalf("new lane inherited another PR's alias: %+v, %v", adopted, err)
	}
}

func TestPRRenameRollbackAndChain(t *testing.T) {
	s := open(t)
	const a, b, c = "https://github.com/a/r/pull/7", "https://github.com/b/r/pull/7", "https://github.com/c/r/pull/7"
	if err := InsertLane(s.DB, &Lane{ID: "l1", State: "following", PRURL: a}); err != nil {
		t.Fatal(err)
	}
	rollback := errors.New("rollback")
	if err := s.Tx(func(tx *sql.Tx) error {
		if err := RenamePRURL(tx, 1, a, b, "42"); err != nil {
			return err
		}
		return rollback
	}); !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	if l, err := GetLane(s.DB, "l1"); err != nil || l.PRURL != a {
		t.Fatalf("rollback changed lane: %+v, %v", l, err)
	}
	if u, err := CanonicalPRURL(s.DB, a); err != nil || u != a {
		t.Fatalf("rollback left alias: %q, %v", u, err)
	}
	for _, pair := range [][2]string{{a, b}, {b, c}, {c, a}} {
		if err := s.Tx(func(tx *sql.Tx) error { return RenamePRURL(tx, 1, pair[0], pair[1], "42") }); err != nil {
			t.Fatal(err)
		}
	}
	for _, u := range []string{a, b, c} {
		if got, err := CanonicalPRURL(s.DB, u); err != nil || got != a {
			t.Fatalf("alias %s = %q, %v", u, got, err)
		}
	}
}
