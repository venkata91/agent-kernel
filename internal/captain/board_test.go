package captain

import (
	"fmt"
	"testing"

	"github.com/venkata91/agent-kernel/internal/store"
)

func TestSetBoard(t *testing.T) {
	home, _, s := kernel(t)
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
	if out, isErr := c.call("set_board", map[string]any{"board": "maybe"}); !isErr {
		t.Fatalf("set_board maybe: %s", out)
	}
	if v, _, _ := store.MetaValue(s.DB, store.BoardMeta); v != "off" {
		t.Fatalf("setting %q", v)
	}
}
