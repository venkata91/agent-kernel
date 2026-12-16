package store

import (
	"errors"
	"testing"
)

func TestRulings(t *testing.T) {
	s := open(t)
	for _, r := range []*Ruling{
		{LaneID: "l1", RunID: 1, What: "kept v1", Why: "v2 is unreleased", Cost: "a later port", CreatedAt: 5},
		{LaneID: "l1", RunID: 1, What: "used make", Why: "the README says so", Cost: "none", CreatedAt: 6},
		{LaneID: "l2", RunID: 2, What: "x", Why: "y", Cost: "z", CreatedAt: 7},
	} {
		if err := InsertRuling(s.DB, r); err != nil || r.ID == 0 {
			t.Fatal(r.ID, err)
		}
	}
	rs, err := LaneRulings(s.DB, "l1")
	if err != nil || len(rs) != 2 || rs[0].What != "kept v1" || rs[1].ID != 2 || rs[0].UndoneAt != 0 {
		t.Fatalf("rulings %+v %v", rs, err)
	}
	r, err := UndoRuling(s.DB, 9, 1)
	if err != nil || r.UndoneAt != 9 || r.LaneID != "l1" {
		t.Fatalf("undo %+v %v", r, err)
	}
	if r, err := UndoRuling(s.DB, 10, 1); !errors.Is(err, ErrUndone) || r.UndoneAt != 9 {
		t.Fatalf("second undo %+v %v", r, err)
	}
	if _, err := UndoRuling(s.DB, 10, 99); !errors.Is(err, ErrNotFound) {
		t.Fatalf("undo of no ruling: %v", err)
	}
	if rs, _ := LaneRulings(s.DB, "l1"); rs[0].UndoneAt != 9 || rs[1].UndoneAt != 0 {
		t.Fatalf("after undo %+v", rs)
	}
}
