package supervisor

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/venkata91/agent-kernel/internal/memory"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// repoKey is the memory key of l's repo, or "" when it has none; the worker
// then gets the user's notes only.
func (sv *Supervisor) repoKey(l *store.Lane) string {
	key, err := memory.RepoKey(l.Repo)
	if err != nil {
		sv.logf("lane %s: no memory key for %s: %v", l.ID, l.Repo, err)
	}
	return key
}

// memoryFor curates memory, then returns the brief's memory section for l
// and the ids of the notes it carries.
func (sv *Supervisor) memoryFor(l *store.Lane) (string, []int64, error) {
	key := sv.repoKey(l)
	var set memory.Set
	err := sv.S.Tx(func(tx *sql.Tx) error {
		if _, err := memory.Curate(tx, sv.now()); err != nil {
			return err
		}
		var err error
		set, err = memory.Load(tx, key)
		return err
	})
	if err != nil {
		return "", nil, err
	}
	var ids []int64
	for _, ms := range [][]store.Memory{set.User, set.Approved, set.Unreviewed} {
		for _, m := range ms {
			ids = append(ids, m.ID)
		}
	}
	return set.Section(sv.now()), ids, nil
}

func noteIDs(ids []int64) string {
	s := make([]string, len(ids))
	for i, id := range ids {
		s[i] = fmt.Sprintf("#%d", id)
	}
	return strings.Join(s, " ")
}

// handleRemember adds a worker's learning to its repo's memory, unreviewed.
func (sv *Supervisor) handleRemember(ev *store.Event, l *store.Lane, r *store.Run) (outcome, error) {
	var n worker.Learning
	if err := json.Unmarshal(ev.Payload, &n); err != nil {
		return outcome{}, reject("bad payload: %v", err)
	}
	if _, err := memory.CheckText(n.Note); err != nil {
		return outcome{}, reject("%v", err)
	}
	key, err := memory.RepoKey(l.Repo)
	if err != nil {
		return outcome{}, reject("the repo has no memory key: %v", err)
	}
	return outcome{"noted", func(tx *sql.Tx) error {
		// A refusal still commits the audit row, so the savepoint undoes
		// whatever Add wrote before it refused.
		if _, err := tx.Exec("SAVEPOINT remember"); err != nil {
			return err
		}
		res, err := memory.Add(tx, sv.now(), memory.Note{Scope: memory.Repo, Repo: key, Text: n.Note, Until: n.Until,
			Source: memory.FromWorker, LaneID: l.ID, Corrects: n.Corrects})
		if memory.IsRefused(err) {
			if _, rerr := tx.Exec("ROLLBACK TO remember"); rerr != nil {
				return rerr
			}
			return sv.audit(tx, l, r.ID, ev.ID, "memory_refused", err.Error())
		}
		if err != nil {
			return err
		}
		// Only the id: show_lane prints recent audit rows unquoted, and the
		// text is the worker's.
		detail := fmt.Sprintf("#%d", res.Note.ID)
		if res.Existing {
			detail = fmt.Sprintf("#%d restated, reinforced", res.Note.ID)
		}
		if len(res.Archived) > 0 {
			ids := make([]int64, len(res.Archived))
			for i, m := range res.Archived {
				ids[i] = m.ID
			}
			detail = fmt.Sprintf("archived %s over budget, %s", noteIDs(ids), detail)
		}
		return sv.audit(tx, l, r.ID, ev.ID, "memory_noted", detail)
	}}, nil
}

// reinforce counts the notes a completing worker relied on.
func (sv *Supervisor) reinforce(tx *sql.Tx, l *store.Lane, runID, eventID int64, key string, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	done, err := memory.Reinforce(tx, sv.now(), ids, key)
	if err != nil || len(done) == 0 {
		return err
	}
	return sv.audit(tx, l, runID, eventID, "memory_used", noteIDs(done))
}
