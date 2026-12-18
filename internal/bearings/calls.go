package bearings

import (
	"fmt"
	"sort"

	"github.com/venkata91/agent-kernel/internal/memory"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/supervisor"
)

func projectCalls(q store.Q, b *Report, lanes map[string]*store.Lane, repo string) error {
	ds, err := store.Decisions(q, "", true)
	if err != nil {
		return err
	}
	for _, d := range ds {
		l := lanes[d.LaneID]
		if l == nil || l.State == "closed" || l.ReviewOf != "" || l.JudgeOf != "" {
			continue
		}
		it := baseItem(l)
		if d.HeldUntil > b.Now {
			it.Kind, it.Blocker, it.At = "queued", "judge", d.CreatedAt
			it.Text = fmt.Sprintf("waiting for the kernel's judge until %d", d.HeldUntil)
			b.Next = append(b.Next, it)
			continue
		}
		it.Kind, it.Text, it.At, it.Decision = "question", d.Question, d.CreatedAt, d.ID
		it.Options, it.Recommendation = d.Options, d.Recommendation
		it.WorkerWords, it.WorkerAdvice = true, true
		b.YourCall = append(b.YourCall, it)
	}
	events, err := store.ListEvents(q, "dead", "", -1)
	if err != nil {
		return err
	}
	for _, e := range events {
		l := lanes[e.LaneID]
		if l == nil || l.State == "closed" {
			continue
		}
		it := baseItem(l)
		it.Kind, it.Text, it.Event = "dead", supervisor.DeadText(&e), e.ID
		it.WorkerWords = true
		it.Options = []string{"redrive_event", "leave dead"}
		it.Recommendation = "Fix the event's cause before redriving it."
		b.YourCall = append(b.YourCall, it)
	}
	notes, err := store.ListMemory(q, store.MemoryFilter{Statuses: []string{memory.Active, memory.Unreviewed}})
	if err != nil {
		return err
	}
	// Use the memory subsystem's exact normalization, not model guesses about
	// similar meanings. Active notes participate in duplicate detection too.
	type key struct{ scope, repo, norm string }
	duplicates := map[key][]int64{}
	noteRepos := map[string]bool{repo: true}
	for _, l := range lanes {
		noteRepos[repoKey(l)] = true
	}
	for _, m := range notes {
		k := key{m.Scope, m.Repo, memory.Normalize(m.Text)}
		duplicates[k] = append(duplicates[k], m.ID)
	}
	for _, m := range notes {
		if m.Status != memory.Unreviewed || repo != "" && !noteRepos[m.Repo] {
			continue
		}
		it := Item{Lane: m.LaneID, Repo: m.Repo, Title: "Unreviewed memory note",
			RepoURL: repoURL(m.Repo), Kind: "memory", Text: m.Text, Note: m.ID, At: m.CreatedAt, WorkerWords: true}
		if l := lanes[m.LaneID]; l != nil {
			it = baseItem(l)
			it.Repo = m.Repo
			it.Kind, it.Text, it.Note, it.At, it.WorkerWords = "memory", m.Text, m.ID, m.CreatedAt, true
		}
		for _, id := range duplicates[key{m.Scope, m.Repo, memory.Normalize(m.Text)}] {
			if id != m.ID {
				it.DuplicateOf = append(it.DuplicateOf, id)
			}
		}
		it.Options = []string{"confirm_memory", "forget_memory", "leave unreviewed"}
		it.Recommendation = "Review this note before keeping it for future workers."
		if len(it.DuplicateOf) > 0 {
			it.Recommendation = "Compare with the matching notes and keep only one."
		}
		b.YourCall = append(b.YourCall, it)
	}
	return nil
}

func projectLanded(q store.Q, b *Report, lanes map[string]*store.Lane) error {
	rows, err := q.Query(`SELECT lane_id, at, action FROM audit
		WHERE at >= ? AND at <= ? AND before != after
		AND (after = 'done' OR (after = 'closed' AND action = 'cleanup'))
		ORDER BY at DESC, id DESC`, b.Since, b.Now)
	if err != nil {
		return err
	}
	type landing struct {
		at     int64
		action string
	}
	landed := map[string]landing{}
	for rows.Next() {
		var id, action string
		var at int64
		if err := rows.Scan(&id, &at, &action); err != nil {
			rows.Close()
			return err
		}
		if _, ok := landed[id]; !ok {
			landed[id] = landing{at, action}
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(landed))
	for id := range landed {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		l := lanes[id]
		if l == nil || l.ReviewOf != "" || l.JudgeOf != "" {
			continue
		}
		it := baseItem(l)
		it.Kind, it.At = "landed", landed[id].at
		it.Text = fmt.Sprintf("finished (%s)", landed[id].action)
		if it.PR, _, err = prRead(q, l, b.Now); err != nil {
			return err
		}
		b.RecentlyLanded = append(b.RecentlyLanded, it)
	}
	return nil
}
