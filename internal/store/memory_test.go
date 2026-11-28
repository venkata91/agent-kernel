package store

import (
	"errors"
	"testing"
)

func TestMemoryRoundTrip(t *testing.T) {
	s := open(t)
	m := &Memory{Scope: "repo", Repo: "github.com/o/r", Text: "Run make gen first.", Norm: "run make gen first",
		Tier: "aging", Status: "unreviewed", Source: "worker", LaneID: "l1", CreatedAt: 10, ReinforcedAt: 10}
	if err := InsertMemory(s.DB, m); err != nil || m.ID == 0 {
		t.Fatalf("insert: %d %v", m.ID, err)
	}
	u := &Memory{Scope: "user", Text: "No em dashes.", Norm: "no em dashes", Tier: "pinned", Status: "active",
		Source: "user", CreatedAt: 11, ReinforcedAt: 11}
	if err := InsertMemory(s.DB, u); err != nil {
		t.Fatal(err)
	}
	m.Status, m.Reinforced, m.ReinforcedAt, m.Text = "archived", 2, 20, "ignored"
	m.ArchivedAt, m.ArchiveReason, m.ReplacedBy, m.Until = 20, "replaced by #2", u.ID, "until x"
	if err := SaveMemory(s.DB, m); err != nil {
		t.Fatal(err)
	}
	got, err := GetMemory(s.DB, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != "Run make gen first." || got.Status != "archived" || got.Reinforced != 2 || got.ReinforcedAt != 20 ||
		got.ArchiveReason != "replaced by #2" || got.ReplacedBy != u.ID || got.Until != "until x" || got.LaneID != "l1" {
		t.Fatalf("got %+v", got)
	}
	if _, err := GetMemory(s.DB, 99); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing note: %v", err)
	}

	cases := []struct {
		f    MemoryFilter
		want int
	}{
		{MemoryFilter{}, 2},
		{MemoryFilter{Scope: "user"}, 1},
		{MemoryFilter{Scope: "repo", Repo: "github.com/o/r"}, 1},
		{MemoryFilter{Repo: "other"}, 0},
		{MemoryFilter{LaneID: "l1"}, 1},
		{MemoryFilter{Statuses: []string{"active", "unreviewed"}}, 1},
		{MemoryFilter{Statuses: []string{"archived"}}, 1},
	}
	for _, c := range cases {
		ms, err := ListMemory(s.DB, c.f)
		if err != nil || len(ms) != c.want {
			t.Fatalf("%+v: %d notes, %v; want %d", c.f, len(ms), err, c.want)
		}
	}
	repos, err := MemoryRepos(s.DB)
	if err != nil || len(repos) != 1 || repos[0] != "github.com/o/r" {
		t.Fatalf("repos %v %v", repos, err)
	}
}
