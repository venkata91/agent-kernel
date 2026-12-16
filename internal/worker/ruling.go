package worker

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
)

const RulingTool = "ruling"

// The bounds on a ruling, in characters, and on the rulings in one run.
const (
	MaxRulingWhat = 300
	MaxRulingWhy  = 500
	MaxRulingCost = 300
	MaxRulings    = 20
)

// Ruling is a call a worker made on its own when its task was unclear, so
// the user can see it and undo it.
type Ruling struct {
	What string `json:"what"`
	Why  string `json:"why"`
	Cost string `json:"cost"` // what it costs if the call is wrong
}

// Check trims r and refuses a field that is empty or too long. The
// supervisor checks again when it saves the ruling.
func (r *Ruling) Check() error {
	for _, f := range []struct {
		name string
		s    *string
		max  int
	}{{"what", &r.What, MaxRulingWhat}, {"why", &r.Why, MaxRulingWhy}, {"cost", &r.Cost, MaxRulingCost}} {
		*f.s = strings.TrimSpace(*f.s)
		switch n := utf8.RuneCountInString(*f.s); {
		case n == 0:
			return fmt.Errorf("a ruling needs %s", f.name)
		case n > f.max:
			return fmt.Errorf("the ruling's %s is %d characters; shorten it to %d", f.name, n, f.max)
		}
	}
	return nil
}

// Rule records a ruling for the supervisor to save on the worker's lane.
// The same ruling again in one run is a no-op.
func Rule(s *store.Store, now int64, token string, r Ruling) (int64, error) {
	if err := r.Check(); err != nil {
		return 0, err
	}
	run, err := CurrentRun(s.DB, token)
	if err != nil {
		return 0, err
	}
	l, err := store.GetLane(s.DB, run.LaneID)
	if err != nil {
		return 0, err
	}
	switch l.Pack {
	case lane.KindDev:
	case lane.KindReview:
		return 0, errors.New("you are reviewing, and a reviewer makes no rulings: put what you found in your verdict")
	case lane.KindJudge:
		return 0, errors.New("you are judging, and a judge makes no rulings")
	default:
		return 0, errors.New("only a worker changing code makes rulings: put your calls in your findings")
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%s", r.What, r.Why, r.Cost))
	key := fmt.Sprintf("worker:%d:ruling:%x", run.ID, sum[:8])
	var id int64
	// One transaction, so rulings made at once can't pass the cap.
	err = s.Tx(func(tx *sql.Tx) error {
		var made int
		if err := tx.QueryRow(`SELECT count(*) FROM events WHERE run_id = ? AND type = ? AND dedup_key != ?`,
			run.ID, "worker."+RulingTool, key).Scan(&made); err != nil {
			return err
		}
		if made >= MaxRulings {
			return fmt.Errorf("you made %d rulings in this run, the most there can be. If the task is this unclear, "+
				"ask with needs_decision", made)
		}
		var err error
		id, _, err = store.InsertEvent(tx, now, store.NewEvent{Source: "worker", Type: "worker." + RulingTool,
			LaneID: run.LaneID, RunID: run.ID, Token: token, DedupKey: key, Payload: r})
		return err
	})
	return id, err
}
