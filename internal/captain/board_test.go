package captain

import (
	"fmt"
	"testing"

	"github.com/venkata91/agent-kernel/internal/store"
)

func TestSetBoard(t *testing.T) {
	home, _, s := kernel(t)
	t.Setenv("AK_BOARD_TARGET", "")
	c := connect(t, &Service{S: s, Home: home, User: "ann"})
	c.ok("set_board", nil, "board: off")
	c.ok("set_board", map[string]any{"board": "on"}, "board: on", "tmux attach -t ak")
	l, err := store.CurrentLeader(s.DB)
	if err != nil {
		t.Fatal(err)
	}
	store.SetMeta(s.DB, store.BoardStatusMeta, fmt.Sprintf("%d:on, but workers run on hc here", l.Epoch))
	c.ok("set_board", nil, "board: on", "supervisor: on, but workers run on hc here")
	c.ok("set_board", map[string]any{"board": "on"}, "workers run on hc here")
	c.ok("set_board", map[string]any{"board": "OFF"}, "board: off")
	// Switching off owes removing the windows, whether or not a supervisor
	// runs to see it.
	if ok, _ := store.Meta(s.DB, store.BoardCleanupMeta); !ok {
		t.Fatal("removal not owed after set_board off")
	}
	// A removal of the board's windows that keeps failing shows, with why.
	store.SetMeta(s.DB, store.BoardCleanupMeta, "1")
	store.SetMeta(s.DB, store.BoardStatusMeta, fmt.Sprintf("%d:off, but removing the board's windows failed; retrying: boom", l.Epoch))
	c.ok("set_board", nil, "board: off", "supervisor (tmux): off, but removing the board's windows failed; retrying: boom")
	if out, isErr := c.call("set_board", map[string]any{"board": "maybe"}); !isErr {
		t.Fatalf("set_board maybe: %s", out)
	}
	if v, _, _ := store.MetaValue(s.DB, store.BoardMeta); v != "off" {
		t.Fatalf("setting %q", v)
	}
}

func TestSetBoardTarget(t *testing.T) {
	home, _, s := kernel(t)
	t.Setenv("AK_BOARD_TARGET", "")
	c := connect(t, &Service{S: s, Home: home, User: "ann"})
	l, err := store.CurrentLeader(s.DB)
	if err != nil {
		t.Fatal(err)
	}
	// A supervisor from before the Herdr board writes no Herdr status.
	c.ok("set_board", map[string]any{"board": "on", "target": "herdr"}, "board: on, target herdr", "Herdr space agent-kernel",
		"10000 lines unless the supervisor's AK_BOARD_HISTORY", "AK_SESSION_BACKEND=hc",
		"supervisor: an older build that keeps no herdr board")
	// Such a supervisor takes any setting but on as off, so it never shows
	// the Herdr board in tmux.
	if v, _, _ := store.MetaValue(s.DB, store.BoardMeta); v != "herdr" {
		t.Fatalf("setting %q, which a pre-Herdr supervisor must read as off", v)
	}
	// What the supervisor uses comes from its status.
	store.SetMeta(s.DB, store.BoardHerdrStatusMeta, fmt.Sprintf("%d:on, 2 live workers in Herdr space agent-kernel on "+
		"hc core /lab.sock; a viewer of a worker on hc starts with no scrollback", l.Epoch))
	c.ok("set_board", nil, "target herdr", "supervisor: on, 2 live workers in Herdr space", "/lab.sock",
		"with no scrollback")
	// Moving to tmux owes removing the viewers.
	c.ok("set_board", map[string]any{"board": "on", "target": "tmux"}, "board: on, target tmux")
	if v, _, _ := store.MetaValue(s.DB, store.BoardMeta); v != "on" {
		t.Fatalf("setting %q", v)
	}
	if ok, _ := store.Meta(s.DB, store.BoardHerdrCleanupMeta); !ok {
		t.Fatal("viewer removal not owed after moving to tmux")
	}
	if ok, _ := store.Meta(s.DB, store.BoardCleanupMeta); ok {
		t.Fatal("tmux removal owed while the board shows there")
	}
	store.SetMeta(s.DB, store.BoardHerdrStatusMeta, fmt.Sprintf("%d:off, but removing the board's windows failed; retrying: boom", l.Epoch))
	c.ok("set_board", nil, "target tmux", "supervisor (herdr): off, but removing")
	// Without a target, on takes AK_BOARD_TARGET, else the last target.
	c.ok("set_board", map[string]any{"board": "off"}, "board: off")
	c.ok("set_board", map[string]any{"board": "on"}, "target tmux")
	t.Setenv("AK_BOARD_TARGET", "herdr")
	c.ok("set_board", map[string]any{"board": "on"}, "target herdr")
	t.Setenv("AK_BOARD_TARGET", "")
	c.ok("set_board", map[string]any{"board": "off"}, "board: off")
	c.ok("set_board", map[string]any{"board": "on"}, "target herdr")
	for _, in := range []map[string]any{{"board": "on", "target": "screen"}, {"board": "off", "target": "herdr"},
		{"target": "herdr"}} {
		if out, isErr := c.call("set_board", in); !isErr {
			t.Fatalf("set_board %v: %s", in, out)
		}
	}
}
