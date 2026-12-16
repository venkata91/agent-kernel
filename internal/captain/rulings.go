package captain

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/venkata91/agent-kernel/internal/store"
)

// laneRulings lists the rulings a lane's workers made, for show_lane.
func (c *Service) laneRulings(b *strings.Builder, laneID string) error {
	rs, err := store.LaneRulings(c.S.DB, laneID)
	if err != nil || len(rs) == 0 {
		return err
	}
	fmt.Fprintf(b, "\nrulings its workers made (%s undoes one):\n", c.tool("undo_ruling"))
	for _, r := range rs {
		state := "open"
		if r.UndoneAt != 0 {
			state = "undone " + time.Unix(r.UndoneAt, 0).Format("2006-01-02 15:04")
		}
		fmt.Fprintf(b, "  #%d (%s) %s\n", r.ID, state, quoted(rulingText(r), "    "))
	}
	return nil
}

func rulingText(r store.Ruling) string {
	return r.What + "\nwhy: " + r.Why + "\ncost if wrong: " + r.Cost
}

// LaneRulings is the rulings a lane's workers made, for ak show, or "".
func (c *Service) LaneRulings(laneID string) (string, error) {
	var b strings.Builder
	err := c.laneRulings(&b, laneID)
	return b.String(), err
}

// UndoRuling marks ruling id undone. It changes no code: the worker's change
// still holds the call until the user has it redone.
func (c *Service) UndoRuling(id int64) (string, error) {
	r, err := store.UndoRuling(c.S.DB, c.now(), id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return "", fmt.Errorf("no ruling #%d; show_lane lists a lane's rulings with their ids", id)
	case errors.Is(err, store.ErrUndone):
		return "", fmt.Errorf("ruling #%d was already undone at %s", id, time.Unix(r.UndoneAt, 0).Format("2006-01-02 15:04"))
	case err != nil:
		return "", err
	}
	return fmt.Sprintf("ruling #%d on lane %s undone. The lane's change still holds the call: to change it, "+
		"tell the worker with %s, or %s the lane.\n", r.ID, r.LaneID, c.tool("steer_lane"), c.tool("retry_lane")), nil
}
