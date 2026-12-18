package memory

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/venkata91/agent-kernel/internal/store"
)

func TestRekeyBindsLaneOrigins(t *testing.T) {
	s := open(t)
	var lanes []*store.Lane
	for i, origin := range []string{
		"https://github.com/old/r.git", "git@github.com:old/r.git",
		"ssh://git@GitHub.com/old/r.git", "https://github.com/old/r/",
	} {
		l := &store.Lane{ID: fmt.Sprintf("old-%d", i), OriginURL: origin}
		if err := store.InsertLane(s.DB, l); err != nil {
			t.Fatal(err)
		}
		lanes = append(lanes, l)
	}
	const old, current = "github.com/old/r", "github.com/new/r"
	if err := s.Tx(func(tx *sql.Tx) error { return Rekey(tx, old, current, "42") }); err != nil {
		t.Fatal(err)
	}
	if err := store.ExpireRepoAliases(s.DB, old, "99"); err != nil {
		t.Fatal(err)
	}
	for _, l := range lanes {
		if key, err := LaneKey(s.DB, l); err != nil || key != current {
			t.Fatalf("lane at %s lost its repo binding: %q, %v", l.OriginURL, key, err)
		}
	}
}

func TestRekey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ak.db")
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	const old, current = "github.com/old/r", "github.com/new/r"
	a := add(t, s, 10, Note{Scope: Repo, Repo: old, Text: "Run `make gen` first."}).Note
	b := add(t, s, 20, Note{Scope: Repo, Repo: current, Text: "run make gen first", Tier: Pinned}).Note
	u := add(t, s, 30, Note{Scope: Repo, Repo: old, Text: "Unreviewed fact", Source: FromWorker}).Note
	h := add(t, s, 40, Note{Scope: Repo, Repo: old, Text: "Archived fact"}).Note
	if _, err := Forget(s.DB, 50, []int64{h.ID}, "obsolete"); err != nil {
		t.Fatal(err)
	}

	if err := s.Tx(func(tx *sql.Tx) error { return Rekey(tx, old, current, "42") }); err != nil {
		t.Fatal(err)
	}
	ms, err := store.ListMemory(s.DB, store.MemoryFilter{Scope: Repo, Repo: current})
	if err != nil || len(ms) != 3 {
		t.Fatalf("merged notes = %+v, %v", ms, err)
	}
	for _, m := range ms {
		if m.Repo != current || m.ID == a.ID {
			t.Fatalf("not rekeyed/deduped: %+v", m)
		}
	}
	if got := get(t, s, a.ID); *got != b {
		t.Fatalf("older id did not resolve to newer metadata: %+v", got)
	}
	if get(t, s, u.ID).Status != Unreviewed || get(t, s, h.ID).Status != Archived {
		t.Fatal("migration changed review/archive status")
	}
	l := &store.Lane{Repo: "/unused", OriginURL: "git@github.com:old/r.git"}
	key, err := LaneKey(s.DB, l)
	if err != nil || key != current {
		t.Fatalf("old lane key = %q, %v", key, err)
	}
	set, err := Load(s.DB, key)
	if err != nil || len(set.Approved) != 1 || set.Approved[0].ID != b.ID {
		t.Fatalf("old lane notes = %+v, %v", set, err)
	}
	restated := add(t, s, 60, Note{Scope: Repo, Repo: old, Text: "RUN MAKE GEN FIRST!"})
	if !restated.Existing || restated.Note.ID != b.ID {
		t.Fatalf("old key created duplicate: %+v", restated)
	}
	// A second rename and a rollback must not break the original alias.
	const next = "github.com/new/renamed"
	rollback := errors.New("rollback")
	if err := s.Tx(func(tx *sql.Tx) error {
		if err := Rekey(tx, current, next, "42"); err != nil {
			return err
		}
		return rollback
	}); !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	if key, err := LaneKey(s.DB, l); err != nil || key != current {
		t.Fatalf("rollback changed alias: %q, %v", key, err)
	}
	if err := s.Tx(func(tx *sql.Tx) error { return Rekey(tx, current, next, "42") }); err != nil {
		t.Fatal(err)
	}
	if key, err := LaneKey(s.DB, l); err != nil || key != next {
		t.Fatalf("rename chain = %q, %v", key, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s = reopened
	if key, err := LaneKey(s.DB, l); err != nil || key != next || get(t, s, a.ID).ID != b.ID {
		t.Fatalf("aliases lost on reopen: %q, %v", key, err)
	}
}

func TestRekeyActiveOutranksNewerArchiveAndKeepsIDs(t *testing.T) {
	s := open(t)
	const old, current = "github.com/old/r", "github.com/new/r"
	archived := add(t, s, 30, Note{Scope: Repo, Repo: current, Text: "Same fact"}).Note
	active := add(t, s, 10, Note{Scope: Repo, Repo: old, Text: "`SAME` FACT."}).Note
	if _, err := Forget(s.DB, 40, []int64{archived.ID}, "no longer true"); err != nil {
		t.Fatal(err)
	}
	if err := s.Tx(func(tx *sql.Tx) error { return Rekey(tx, old, current, "42") }); err != nil {
		t.Fatal(err)
	}
	got := get(t, s, active.ID)
	if got.ID != active.ID || got.Status != Active || get(t, s, archived.ID).ID != active.ID {
		t.Fatalf("archived duplicate replaced active note: %+v", got)
	}
	fresh := add(t, s, 50, Note{Scope: Repo, Repo: current, Text: "A distinct new note"}).Note
	if fresh.ID <= max(active.ID, archived.ID) || get(t, s, fresh.ID).Text != fresh.Text {
		t.Fatalf("deduped id was reused: %+v", fresh)
	}
	// A repository can be renamed back to a previously used name.
	if err := s.Tx(func(tx *sql.Tx) error { return Rekey(tx, current, old, "42") }); err != nil {
		t.Fatal(err)
	}
	key, err := LaneKey(s.DB, &store.Lane{OriginURL: "https://github.com/new/r"})
	if err != nil || key != old || get(t, s, archived.ID).Repo != old {
		t.Fatalf("rename back = %q, %v", key, err)
	}
}

func TestRekeyAliasesCountOnce(t *testing.T) {
	s := open(t)
	a := add(t, s, 10, Note{Scope: Repo, Repo: "github.com/old/r", Text: "Same fact"}).Note
	b := add(t, s, 20, Note{Scope: Repo, Repo: "github.com/new/r", Text: "SAME FACT."}).Note
	if err := s.Tx(func(tx *sql.Tx) error { return Rekey(tx, a.Repo, b.Repo, "42") }); err != nil {
		t.Fatal(err)
	}
	if _, err := Reinforce(s.DB, 30, []int64{a.ID, b.ID}, b.Repo); err != nil {
		t.Fatal(err)
	}
	if got := get(t, s, b.ID); got.Reinforced != 1 {
		t.Fatalf("alias reinforced twice: %+v", got)
	}
	confirmed, err := Confirm(s.DB, 40, []int64{a.ID, b.ID}, "")
	if err != nil || len(confirmed) != 1 || confirmed[0].Note.Reinforced != 2 {
		t.Fatalf("alias confirmed twice: %+v, %v", confirmed, err)
	}
	revised, err := Revise(s.DB, 50, []int64{a.ID, b.ID}, "Revised fact", "", "")
	if err != nil || len(revised.Archived) != 1 || revised.Note.Reinforced != 2 {
		t.Fatalf("alias revised twice: %+v, %v", revised, err)
	}
	// Both old ids now name the same archived note, not the revision.
	if get(t, s, a.ID).Status != Archived || get(t, s, b.ID).ReplacedBy != revised.Note.ID {
		t.Fatal("revision lost alias history")
	}
}

func TestRekeySeparatesReusedAliasNames(t *testing.T) {
	s := open(t)
	a := add(t, s, 10, Note{Scope: Repo, Repo: "github.com/a/r", Text: "Shared text", Tier: Pinned}).Note
	c := add(t, s, 20, Note{Scope: Repo, Repo: "github.com/c/r", Text: "Shared text"}).Note
	if err := s.Tx(func(tx *sql.Tx) error { return Rekey(tx, a.Repo, "github.com/b/r", "42") }); err != nil {
		t.Fatal(err)
	}
	if err := s.Tx(func(tx *sql.Tx) error { return Rekey(tx, c.Repo, "github.com/d/r", "99") }); err != nil {
		t.Fatal(err)
	}
	// Another repo takes the vacated name, without taking its former target's notes.
	if err := s.Tx(func(tx *sql.Tx) error { return Rekey(tx, "github.com/d/r", a.Repo, "99") }); err != nil {
		t.Fatal(err)
	}
	for _, owner := range []string{"a", "b", "c", "d"} {
		key, err := LaneKey(s.DB, &store.Lane{OriginURL: "https://github.com/" + owner + "/r"})
		wantKey, wantID := a.Repo, c.ID
		if owner == "b" {
			wantKey, wantID = "github.com/b/r", a.ID
		}
		if err != nil || key != wantKey {
			t.Fatalf("%s key = %q, %v", owner, key, err)
		}
		set, err := Load(s.DB, key)
		if err != nil || len(set.Approved) != 1 || set.Approved[0].ID != wantID {
			t.Fatalf("%s lost notes: %+v, %v", owner, set, err)
		}
	}
}
