package store

import (
	"database/sql"
	"testing"
)

func TestAdvPRAliasOutlivesName(t *testing.T) {
	s := open(t)
	const old, current = "https://github.com/o/r/pull/7", "https://github.com/o/r2/pull/7"
	if err := s.Tx(func(tx *sql.Tx) error { return RenamePRURL(tx, 1, old, current, "42") }); err != nil {
		t.Fatal(err)
	}
	l := &Lane{ID: "l2", State: "verifying"}
	if err := InsertLane(s.DB, l); err != nil {
		t.Fatal(err)
	}
	l.PRURL = old
	if err := SaveLane(s.DB, l, 2); err != nil {
		t.Fatal(err)
	}
	got, err := GetLane(s.DB, "l2")
	if err != nil || got.PRURL != old {
		t.Fatalf("new PR URL %s rewritten: %+v, %v", old, got, err)
	}
	if err := SaveForgePR(s.DB, &ForgePR{LaneID: l.ID, PRURL: old}); err != nil {
		t.Fatal(err)
	}
	if f, err := GetForgePR(s.DB, l.ID); err != nil || f.PRURL != old {
		t.Fatalf("new PR's poll inherited an alias: %+v, %v", f, err)
	}
	e, err := EnsureEffect(s.DB, 2, l.ID, "pr", "pr:l2")
	if err != nil {
		t.Fatal(err)
	}
	if err := FinishEffect(s.DB, 3, e.ID, "done", old, ""); err != nil {
		t.Fatal(err)
	}
	if es, err := LaneEffects(s.DB, l.ID); err != nil || len(es) != 1 || es[0].ExternalID != old {
		t.Fatalf("new PR's effect inherited an alias: %+v, %v", es, err)
	}
}

func TestPRRenameReusedTarget(t *testing.T) {
	s := open(t)
	const a, b, c = "https://github.com/o/a/pull/7", "https://github.com/o/b/pull/7", "https://github.com/o/c/pull/7"
	for _, l := range []*Lane{{ID: "x", PRURL: a}, {ID: "y", PRURL: c}} {
		if err := InsertLane(s.DB, l); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Tx(func(tx *sql.Tx) error { return RenamePRURL(tx, 1, a, b, "42") }); err != nil {
		t.Fatal(err)
	}
	if err := s.Tx(func(tx *sql.Tx) error { return RenamePRURL(tx, 2, c, a, "99") }); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"x": b, "y": a} {
		if l, err := GetLane(s.DB, id); err != nil || l.PRURL != want {
			t.Fatalf("rename crossed repository identities: %+v, %v", l, err)
		}
	}
}

func TestAdvPRRenameABA(t *testing.T) {
	s := open(t)
	const a, b = "https://github.com/o/a/pull/7", "https://github.com/o/b/pull/7"
	l := &Lane{ID: "l1", State: "following", PRURL: a}
	if err := InsertLane(s.DB, l); err != nil {
		t.Fatal(err)
	}
	for _, p := range [][2]string{{a, b}, {b, a}, {a, b}, {b, a}} {
		if err := s.Tx(func(tx *sql.Tx) error { return RenamePRURL(tx, 1, p[0], p[1], "42") }); err != nil {
			t.Fatal(err)
		}
	}
	got, err := GetLane(s.DB, "l1")
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := CanonicalPRURL(s.DB, a)
	cb, _ := CanonicalPRURL(s.DB, b)
	if got.PRURL != a || ca != a || cb != a {
		t.Fatalf("lane=%s canon(a)=%s canon(b)=%s", got.PRURL, ca, cb)
	}
	l.PRURL = b
	if err := SaveLane(s.DB, l, 3); err != nil {
		t.Fatal(err)
	}
	if got, err := GetLane(s.DB, "l1"); err != nil || got.PRURL != a {
		t.Fatalf("stale writer: %+v, %v", got, err)
	}
}
