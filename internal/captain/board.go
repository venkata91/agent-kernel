package captain

import (
	"database/sql"
	"fmt"
	"strings"

	"github.com/venkata91/agent-kernel/internal/session"
	"github.com/venkata91/agent-kernel/internal/store"
)

// SetBoard turns the board on or off, or with no value reports it. The
// setting lives in the store, so it survives supervisor restarts; the
// supervisor picks a change up on its next tick.
func (c *Service) SetBoard(v string) (string, error) {
	switch v = strings.ToLower(strings.TrimSpace(v)); v {
	case "":
	case "on", "off":
		err := c.S.Tx(func(tx *sql.Tx) error {
			was, _, err := store.MetaValue(tx, store.BoardMeta)
			if err != nil {
				return err
			}
			// Switching off owes removing the board's windows, which the
			// next supervisor takes up should none run now or this one
			// stop before its next tick.
			if v == "off" && was == "on" {
				if err := store.SetMeta(tx, store.BoardCleanupMeta, "1"); err != nil {
					return err
				}
			}
			return store.SetMeta(tx, store.BoardMeta, v)
		})
		if err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("unknown board setting %q; use on or off", v)
	}
	setting, _, err := store.MetaValue(c.S.DB, store.BoardMeta)
	if err != nil {
		return "", err
	}
	if setting != "on" {
		out := "board: off. set_board on shows each live worker as a read-only window in tmux session " +
			session.BoardSession + " on the user's own tmux server.\n"
		owed, err := store.Meta(c.S.DB, store.BoardCleanupMeta)
		if err != nil || !owed {
			return out, err
		}
		status, known, err := store.LeaderBoard(c.S.DB)
		switch {
		case err != nil:
			return "", err
		case Leader(c.Home) == nil:
			out += "supervisor: not running; the board's windows are removed once one runs.\n"
		case known && strings.HasPrefix(status, "off, but"):
			out += "supervisor: " + status + "\n"
		}
		return out, nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "board: on. Each live worker shows as a read-only window in tmux session %s on the user's own "+
		"tmux server: tmux attach -t %[1]s, or tmux switch-client -t %[1]s from inside tmux. Taking over a worker still "+
		"goes through the attach command show_lane gives. set_board off removes the windows.\n", session.BoardSession)
	status, known, err := store.LeaderBoard(c.S.DB)
	switch {
	case err != nil:
		return "", err
	case Leader(c.Home) == nil:
		b.WriteString("supervisor: not running; the board fills in once one runs.\n")
	case known && (v == "" || strings.HasPrefix(status, "on, but workers run on")):
		b.WriteString("supervisor: " + status + "\n")
	case !known && v == "":
		b.WriteString("supervisor: an older build that keeps no board; restarting it fixes that.\n")
	}
	return b.String(), nil
}
