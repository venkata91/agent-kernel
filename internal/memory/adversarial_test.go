package memory

import (
	"database/sql"
	"testing"

	"github.com/venkata91/agent-kernel/internal/store"
)

func rekey(t *testing.T, s *store.Store, old, current string) {
	t.Helper()
	if err := s.Tx(func(tx *sql.Tx) error { return Rekey(tx, old, current, "42") }); err != nil {
		t.Fatal(err)
	}
}

func TestAdvRekeyKeepsConfirmedNote(t *testing.T) {
	s := open(t)
	const old, current = "github.com/old/r", "github.com/new/r"
	a := add(t, s, 10, Note{Scope: Repo, Repo: old, Text: "Run make gen first."}).Note
	add(t, s, 20, Note{Scope: Repo, Repo: current, Text: "run make gen first", Source: FromWorker})
	rekey(t, s, old, current)
	set, err := Load(s.DB, current)
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Approved) != 1 {
		t.Fatalf("confirmed note #%d lost from briefs: approved=%+v, now %+v", a.ID, set.Approved, get(t, s, a.ID))
	}
}

func TestAdvRekeyNameReuseMergesRepos(t *testing.T) {
	s := open(t)
	const a, b, c = "github.com/o/a", "github.com/o/b", "github.com/o/c"
	add(t, s, 10, Note{Scope: Repo, Repo: a, Text: "X only: use bazel"})
	rekey(t, s, a, b)
	add(t, s, 20, Note{Scope: Repo, Repo: c, Text: "Y only: use make"})
	if err := s.Tx(func(tx *sql.Tx) error { return Rekey(tx, c, a, "99") }); err != nil {
		t.Fatal(err)
	}
	setX, err := Load(s.DB, b)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range setX.Approved {
		if m.Text == "Y only: use make" {
			t.Fatalf("X's lanes now see Y's note: %+v", setX.Approved)
		}
	}
}

func TestAdvAliasOutlivesName(t *testing.T) {
	s := open(t)
	const a, b = "github.com/o/a", "github.com/o/b"
	l := &store.Lane{ID: "older-lane", OriginURL: "git@github.com:o/a.git"}
	if err := store.InsertLane(s.DB, l); err != nil {
		t.Fatal(err)
	}
	add(t, s, 10, Note{Scope: Repo, Repo: a, Text: "old repo fact"})
	rekey(t, s, a, b)
	// Registration or submission verifies that the reused name has a new id.
	if err := store.ExpireRepoAliases(s.DB, a, "99"); err != nil {
		t.Fatal(err)
	}
	n := add(t, s, 20, Note{Scope: Repo, Repo: a, Text: "new repo fact"}).Note
	if n.Repo != a {
		t.Fatalf("note for new repo at %s filed under %s", a, n.Repo)
	}
	key, err := LaneKey(s.DB, l)
	if err != nil || key != b {
		t.Fatalf("old lane followed the reused name: %q, %v", key, err)
	}
	set, err := Load(s.DB, key)
	if err != nil || len(set.Approved) != 1 || set.Approved[0].Text != "old repo fact" {
		t.Fatalf("old lane read the new repo's notes: %+v, %v", set, err)
	}
}

func TestRekeyPreservesReinforcementAndReferences(t *testing.T) {
	s := open(t)
	const old, current = "github.com/old/r", "github.com/new/r"
	a := add(t, s, 10, Note{Scope: Repo, Repo: old, Text: "Same fact"}).Note
	b := add(t, s, 20, Note{Scope: Repo, Repo: current, Text: "SAME FACT.", Source: FromWorker}).Note
	a.Reinforced, a.ReinforcedAt, a.Corrects, a.ReplacedBy = 7, 50, b.ID, b.ID
	b.Reinforced, b.ReinforcedAt = 9, 60
	for _, m := range []*store.Memory{&a, &b} {
		if err := store.SaveMemory(s.DB, m); err != nil {
			t.Fatal(err)
		}
	}
	rekey(t, s, old, current)
	got := get(t, s, b.ID)
	if got.ID != a.ID || got.Status != Active || got.Source != FromUser || got.CreatedAt != 10 ||
		got.Reinforced != 9 || got.ReinforcedAt != 60 || got.Corrects != 0 || got.ReplacedBy != 0 {
		t.Fatalf("dedupe lost review metadata or created a self-reference: %+v", got)
	}
}

func TestRekeyUnreviewedOutranksArchived(t *testing.T) {
	s := open(t)
	const old, current = "github.com/old/r", "github.com/new/r"
	a := add(t, s, 10, Note{Scope: Repo, Repo: old, Text: "Same fact", Source: FromWorker}).Note
	b := add(t, s, 20, Note{Scope: Repo, Repo: current, Text: "SAME FACT."}).Note
	if _, err := Forget(s.DB, 30, []int64{b.ID}, "obsolete"); err != nil {
		t.Fatal(err)
	}
	rekey(t, s, old, current)
	if got := get(t, s, b.ID); got.ID != a.ID || got.Status != Unreviewed {
		t.Fatalf("archived duplicate replaced unreviewed note: %+v", got)
	}
}

func TestAdvRekeyABA(t *testing.T) {
	s := open(t)
	const a, b = "github.com/o/a", "github.com/o/b"
	add(t, s, 10, Note{Scope: Repo, Repo: a, Text: "fact one"})
	rekey(t, s, a, b)
	rekey(t, s, b, a)
	rekey(t, s, a, b)
	rekey(t, s, a, b)
	for _, k := range []string{a, b} {
		set, err := Load(s.DB, k)
		if err != nil || len(set.Approved) != 1 {
			t.Fatalf("key %s: %+v %v", k, set, err)
		}
	}
}
