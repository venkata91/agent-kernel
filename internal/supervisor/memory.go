package supervisor

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/venkata91/agent-kernel/internal/memory"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// laneRepoKey is the memory key of l's repo, from origin as it was at submit.
func laneRepoKey(l *store.Lane) (string, error) {
	if l.OriginURL != "" {
		return memory.OriginKey(l.OriginURL, l.Repo), nil
	}
	return memory.RepoKey(l.Repo)
}

// repoKey is laneRepoKey, or "" when it has none; the worker then gets the
// user's notes only.
func (sv *Supervisor) repoKey(l *store.Lane) string {
	key, err := laneRepoKey(l)
	if err != nil {
		sv.logf("lane %s: no memory key for %s: %v", l.ID, l.Repo, err)
	}
	return key
}

// memoryFor curates memory, then returns the brief's memory section for l,
// the ids of the notes it shows and of those that did not fit.
func (sv *Supervisor) memoryFor(l *store.Lane) (string, []int64, []int64, error) {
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
		return "", nil, nil, err
	}
	text, shown, dropped := set.Section(sv.now())
	return text, shown, dropped, nil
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
	key, err := laneRepoKey(l)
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
			detail = fmt.Sprintf("#%d restated, left as it was", res.Note.ID)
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

// reinforce counts the notes a completing worker relied on. Only notes its
// brief showed count: a worker can't keep alive a note it never saw.
func (sv *Supervisor) reinforce(tx *sql.Tx, l *store.Lane, r *store.Run, eventID int64, key string, ids []int64) error {
	var shown, ignored []int64
	for _, id := range ids {
		if slices.Contains(r.MemoryIDs, id) {
			shown = append(shown, id)
		} else if !slices.Contains(ignored, id) {
			ignored = append(ignored, id)
		}
	}
	done, err := memory.Reinforce(tx, sv.now(), shown, key)
	if err != nil {
		return err
	}
	var skipped []int64
	for _, id := range shown {
		if !slices.Contains(done, id) && !slices.Contains(skipped, id) {
			skipped = append(skipped, id)
		}
	}
	var detail []string
	if len(done) > 0 {
		detail = append(detail, noteIDs(done))
	}
	// Kept visible: a later worker relying on an unreviewed note is worth
	// knowing when the user reviews it.
	if len(skipped) > 0 {
		detail = append(detail, "not counted "+noteIDs(skipped)+": unreviewed or no longer live")
	}
	if len(ignored) > 0 {
		detail = append(detail, "ignored "+noteIDs(ignored)+": not in its brief")
	}
	if len(detail) == 0 {
		return nil
	}
	return sv.audit(tx, l, r.ID, eventID, "memory_used", strings.Join(detail, "; "))
}
