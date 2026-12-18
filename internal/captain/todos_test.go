package captain

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/store"
)

func TestTodoTools(t *testing.T) {
	home := t.TempDir()
	s, err := store.Open(filepath.Join(home, "ak.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	svc := &Service{S: s, Home: home, Clock: func() int64 { return 100 }}
	c := connect(t, svc)
	c.ok("list_todos", nil, "no open captain todos")
	repo := checkout(t)
	c.ok("add_todo", map[string]any{"text": "Add the follow-up", "repo": repo, "blocker": "after release"},
		"saved todo #1")
	c.ok("list_todos", nil, "#1 (waiting", "github.com/o/r", "after release", "Add the follow-up")
	c.ok("list_todos", map[string]any{"repo": "github.com/o/r"}, "#1")
	b, err := svc.CatchUp("", true)
	if err != nil || len(b.Todos) != 1 || b.Empty() {
		t.Fatalf("catch-up: %+v %v", b, err)
	}
	if out := svc.FormatBrief(b); !strings.Contains(out, "open captain todos") || !strings.Contains(out, "Add the follow-up") {
		t.Fatalf("catch-up text: %s", out)
	}
	c.ok("done_todo", map[string]any{"id": 1}, "done todo #1")
	c.ok("done_todo", map[string]any{"id": 1}, "done todo #1")
	c.ok("list_todos", nil, "no open captain todos")
	c.ok("list_todos", map[string]any{"all": true}, "#1 (done")
	b, err = svc.CatchUp("", true)
	if err != nil || len(b.Todos) != 0 {
		t.Fatalf("completed todo in catch-up: %+v %v", b, err)
	}
	if err := store.InsertLane(s.DB, &store.Lane{ID: "l1", Pack: "dev", State: "done", Repo: repo, Branch: "ak/l1"}); err != nil {
		t.Fatal(err)
	}
	c.ok("add_todo", map[string]any{"text": "After the lane", "blocker": "l1"}, "saved todo #2")
	c.ok("list_todos", nil, "#2 (waiting")
	if _, err := s.DB.Exec(`UPDATE lanes SET state = 'closed' WHERE id = 'l1'`); err != nil {
		t.Fatal(err)
	}
	c.ok("list_todos", nil, "#2 (ready")
	c.ok("catch_up", map[string]any{"keep_mark": true}, "open captain todos", "#2 (ready", "After the lane")
	c.fails("done_todo", map[string]any{"id": 99}, "no todo #99")
	c.fails("add_todo", map[string]any{"text": " "}, "empty")
	c.fails("add_todo", map[string]any{"text": "token ghp_" + strings.Repeat("a", 36)}, "secret")
	c.fails("add_todo", map[string]any{"text": "safe", "blocker": "ghp_" + strings.Repeat("a", 36)}, "secret")
}
