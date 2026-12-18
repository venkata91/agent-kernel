package store

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestTodos(t *testing.T) {
	s := open(t)
	id, err := AddTodo(s.DB, "Follow up", "github.com/o/r", "", 10)
	if err != nil {
		t.Fatal(err)
	}

	items, err := ListTodos(s.DB, "", false)
	if err != nil || len(items) != 1 {
		t.Fatalf("list: %+v %v", items, err)
	}
	if got := items[0]; got.ID != id || got.Text != "Follow up" || got.Repo != "github.com/o/r" ||
		got.CreatedAt != 10 || got.DoneAt != 0 || !got.Ready {
		t.Fatalf("todo: %+v", got)
	}
	if items, err := ListTodos(s.DB, "other", false); err != nil || len(items) != 0 {
		t.Fatalf("repo filter: %+v %v", items, err)
	}
	if err := DoneTodo(s.DB, id, 20); err != nil {
		t.Fatal(err)
	}
	if err := DoneTodo(s.DB, id, 30); err != nil {
		t.Fatal(err)
	}
	if items, err := ListTodos(s.DB, "", false); err != nil || len(items) != 0 {
		t.Fatalf("open: %+v %v", items, err)
	}
	items, err = ListTodos(s.DB, "", true)
	if err != nil || len(items) != 1 || items[0].DoneAt != 20 {
		t.Fatalf("done: %+v %v", items, err)
	}
	if err := DoneTodo(s.DB, id+1, 30); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
}

func TestTodoBlockers(t *testing.T) {
	s := open(t)
	l := &Lane{ID: "l1", Pack: "dev", State: "done", Repo: "/r", Branch: "ak/l1"}
	if err := InsertLane(s.DB, l); err != nil {
		t.Fatal(err)
	}
	pr := "https://github.com/o/r/pull/1"
	for _, blocker := range []string{"l1", pr, "after the release", "unknown-lane"} {
		if _, err := AddTodo(s.DB, "Follow up", "", blocker, 10); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want ...bool) {
		t.Helper()
		items, err := ListTodos(s.DB, "", false)
		if err != nil || len(items) != len(want) {
			t.Fatalf("list: %+v %v", items, err)
		}
		for i, ready := range want {
			if items[i].Ready != ready {
				t.Fatalf("todo %+v: want ready %v", items[i], ready)
			}
		}
	}
	check(false, false, false, false)
	if _, err := s.DB.Exec(`UPDATE lanes SET state = 'closed' WHERE id = 'l1'`); err != nil {
		t.Fatal(err)
	}
	check(true, false, false, false)
	f := &ForgePR{LaneID: "l1", PRURL: pr, ReadAt: 20}
	for _, status := range []string{"", `{"state":"OPEN"}`, `{"state":"CLOSED"}`, "bad json"} {
		f.Status = status
		if err := SaveForgePR(s.DB, f); err != nil {
			t.Fatal(err)
		}
		check(true, false, false, false)
	}
	f.Status = `{"state":"MERGED"}`
	if err := SaveForgePR(s.DB, f); err != nil {
		t.Fatal(err)
	}
	check(true, true, false, false)
}

func TestTodosSurviveReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ak.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	id, err := AddTodo(s.DB, "After the release", "", "release", 10)
	if err != nil {
		s.Close()
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	items, err := ListTodos(s.DB, "", false)
	if err != nil || len(items) != 1 || items[0].ID != id || items[0].Blocker != "release" || items[0].Ready {
		t.Fatalf("reopened: %+v %v", items, err)
	}
}
