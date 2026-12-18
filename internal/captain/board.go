package captain

import (
	"database/sql"
	"fmt"
	"os"
	"strings"

	"github.com/venkata91/agent-kernel/internal/session"
	"github.com/venkata91/agent-kernel/internal/store"
)

// boardTargets are where the board can show workers, with each target's
// store keys.
var boardTargets = map[string]struct{ status, cleanup string }{
	"tmux":  {store.BoardStatusMeta, store.BoardCleanupMeta},
	"herdr": {store.BoardHerdrStatusMeta, store.BoardHerdrCleanupMeta},
}

// SetBoard turns the board on or off, or with no value reports it. target,
// with on, picks where it shows workers: tmux or herdr. Without one, on
// takes AK_BOARD_TARGET, else the target last set, else tmux. The setting
// lives in the store, so it survives supervisor restarts; the supervisor
// picks a change up on its next tick.
func (c *Service) SetBoard(v, target string) (string, error) {
	v = strings.ToLower(strings.TrimSpace(v))
	target = strings.ToLower(strings.TrimSpace(target))
	switch {
	case v != "" && v != "on" && v != "off":
		return "", fmt.Errorf("unknown board setting %q; use on or off", v)
	case target != "" && v != "on":
		return "", fmt.Errorf("a board target goes with on: ak board on -target %s", target)
	}
	if v == "on" && target == "" {
		target = strings.ToLower(strings.TrimSpace(os.Getenv("AK_BOARD_TARGET")))
	}
	if _, ok := boardTargets[target]; target != "" && !ok {
		return "", fmt.Errorf("unknown board target %q; use tmux or herdr", target)
	}
	if v != "" {
		err := c.S.Tx(func(tx *sql.Tx) error {
			was, _, err := store.MetaValue(tx, store.BoardMeta)
			if err != nil {
				return err
			}
			wasTarget, err := boardTarget(tx)
			if err != nil {
				return err
			}
			if target == "" {
				target = wasTarget
			}
			// Switching off, or to another target, owes removing what the
			// board showed, which the next supervisor takes up should none
			// run now or this one stop before its next tick.
			if wasOn := boardOn(was); wasOn != "" && (v == "off" || target != wasOn) {
				if err := store.SetMeta(tx, boardTargets[wasOn].cleanup, "1"); err != nil {
					return err
				}
			}
			if v == "off" {
				return store.SetMeta(tx, store.BoardMeta, "off")
			}
			if err := store.SetMeta(tx, store.BoardTargetMeta, target); err != nil {
				return err
			}
			// The Herdr board is its own setting, which a supervisor from
			// before it reads as off, so it never shows the board in tmux.
			setting := "on"
			if target == "herdr" {
				setting = "herdr"
			}
			return store.SetMeta(tx, store.BoardMeta, setting)
		})
		if err != nil {
			return "", err
		}
	}
	setting, _, err := store.MetaValue(c.S.DB, store.BoardMeta)
	if err != nil {
		return "", err
	}
	target = boardOn(setting)
	var b strings.Builder
	if target == "" {
		b.WriteString("board: off. set_board on shows each live worker read-only: as a window in tmux session " +
			session.BoardSession + " on the user's own tmux server, or with target herdr as a terminal in the " +
			"Herdr space " + session.HerdrSpace + " on the user's own hc core.\n")
	} else if target == "herdr" {
		fmt.Fprintf(&b, "board: on, target herdr. Each live worker, review lanes too, shows as a read-only viewer "+
			"terminal in the Herdr space %s on the user's own hc core (hc session %s, unless the supervisor's "+
			"AK_BOARD_HC_SOCKET names another), named ak-<lane>. Taking over a worker still goes through the attach "+
			"command show_lane gives. set_board off removes the viewers. A viewer of a worker on hc scrolls back: it "+
			"starts with the worker's past output, %d lines unless the supervisor's AK_BOARD_HISTORY says otherwise. A "+
			"viewer of a worker on tmux can't scroll, since a read-only tmux client has no copy mode, so for "+
			"scrollable viewers run the supervisor with AK_SESSION_BACKEND=hc. The supervisor line below gives the "+
			"core and scrollback it uses.\n",
			session.HerdrSpace, session.HerdrDefault, session.DefaultHistory)
	} else {
		fmt.Fprintf(&b, "board: on, target tmux. Each live worker shows as a read-only window in tmux session %s on "+
			"the user's own tmux server: tmux attach -t %[1]s, or tmux switch-client -t %[1]s from inside tmux. Taking "+
			"over a worker still goes through the attach command show_lane gives. set_board off removes the windows. "+
			"The windows can't scroll back, since a read-only tmux client has no copy mode. For scrollable viewers, "+
			"use the Herdr board (set_board on, target herdr) with AK_SESSION_BACKEND=hc.\n",
			session.BoardSession)
	}
	running := Leader(c.Home) != nil
	if target != "" {
		status, known, err := store.LeaderBoard(c.S.DB, boardTargets[target].status)
		switch {
		case err != nil:
			return "", err
		case !running:
			b.WriteString("supervisor: not running; the board fills in once one runs.\n")
		case known && (v == "" || target == "herdr" || strings.HasPrefix(status, "on, but workers run on")):
			b.WriteString("supervisor: " + status + "\n")
		case !known:
			b.WriteString("supervisor: an older build that keeps no " + target + " board; restarting it fixes that.\n")
		}
	}
	// A removal still owed, from switching off or to another target.
	for _, name := range []string{"tmux", "herdr"} {
		if name == target {
			continue
		}
		owed, err := store.Meta(c.S.DB, boardTargets[name].cleanup)
		if err != nil {
			return "", err
		}
		if !owed {
			continue
		}
		status, known, err := store.LeaderBoard(c.S.DB, boardTargets[name].status)
		switch {
		case err != nil:
			return "", err
		case !running:
			b.WriteString("supervisor: not running; the " + name + " board's windows are removed once one runs.\n")
		case known && strings.HasPrefix(status, "off, but"):
			b.WriteString("supervisor (" + name + "): " + status + "\n")
		}
	}
	return b.String(), nil
}

// boardOn is the target a board setting shows workers on, or "" when off.
// "on" is the tmux board, kept from before the Herdr board.
func boardOn(setting string) string {
	switch setting {
	case "on":
		return "tmux"
	case "herdr":
		return "herdr"
	}
	return ""
}

// boardTarget is the target the board last had, tmux when never set.
func boardTarget(q store.Q) (string, error) {
	t, _, err := store.MetaValue(q, store.BoardTargetMeta)
	if t == "" {
		t = "tmux"
	}
	return t, err
}
