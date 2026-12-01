package store

import (
	"errors"
	"reflect"
	"testing"
)

func TestForgeDue(t *testing.T) {
	s := open(t)
	lane := func(id, state, pr string) {
		l := &Lane{ID: id, Pack: "dev", Title: "t", Task: "do", Repo: "/r", BaseBranch: "main", Branch: "ak/" + id,
			WorktreeState: "none", State: state, Delivery: "pr", PRURL: pr}
		if err := InsertLane(s.DB, l); err != nil {
			t.Fatal(err)
		}
	}
	lane("a", "done", "https://x/o/r/pull/1")
	lane("b", "running", "https://x/o/r/pull/2")
	lane("c", "closed", "https://x/o/r/pull/3")
	lane("d", "done", "")
	lane("e", "failed", "https://x/o/r/pull/5")
	due := func(now int64) []string {
		t.Helper()
		ls, err := ForgeDue(s.DB, now)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, l := range ls {
			ids = append(ids, l.ID)
		}
		return ids
	}
	if got := due(0); !reflect.DeepEqual(got, []string{"a", "c", "e"}) {
		t.Fatalf("due %q", got)
	}
	if _, err := GetForgePR(s.DB, "a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get: %v", err)
	}
	f := &ForgePR{LaneID: "a", PRURL: "https://x/o/r/pull/1", Status: `{"state":"OPEN"}`, ReadAt: 5, PolledAt: 5, NextAt: 10,
		Failures: 1, LastError: "e"}
	if err := SaveForgePR(s.DB, f); err != nil {
		t.Fatal(err)
	}
	if got, err := GetForgePR(s.DB, "a"); err != nil || !reflect.DeepEqual(got, f) {
		t.Fatalf("got %+v %v", got, err)
	}
	if got := due(9); !reflect.DeepEqual(got, []string{"c", "e"}) {
		t.Fatalf("due %q", got)
	}
	if got := due(10); !reflect.DeepEqual(got, []string{"c", "e", "a"}) {
		t.Fatalf("due %q", got)
	}
	// Finished stops reads, unless the lane names another PR.
	f.Finished = true
	if err := SaveForgePR(s.DB, f); err != nil {
		t.Fatal(err)
	}
	if got := due(100); !reflect.DeepEqual(got, []string{"c", "e"}) {
		t.Fatalf("due %q", got)
	}
	if open, err := OpenForgePRs(s.DB); err != nil || len(open) != 0 {
		t.Fatalf("open %+v %v", open, err)
	}
	f.PRURL = "https://x/o/r/pull/9"
	if err := SaveForgePR(s.DB, f); err != nil {
		t.Fatal(err)
	}
	if got := due(100); !reflect.DeepEqual(got, []string{"c", "e", "a"}) {
		t.Fatalf("due %q", got)
	}
}
