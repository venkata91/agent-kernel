// Package bearings projects the kernel's stored state for chat, the CLI and
// dashboards. A snapshot never probes processes, runs commands or reads a forge.
package bearings

import (
	"errors"
	"fmt"
	"sort"

	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/supervisor"
)

const Lookback = 24 * 60 * 60

type Options struct {
	Now   int64
	Since *int64 // nil selects the last 24 hours
	Repo  string
}

type Report struct {
	Now            int64  `json:"now"`
	Since          int64  `json:"since"`
	YourCall       []Item `json:"your_call"`
	RecentlyLanded []Item `json:"recently_landed"`
	Underway       []Item `json:"underway"`
	Next           []Item `json:"next"`
}

type Item struct {
	Lane           string   `json:"lane"`
	Repo           string   `json:"repo"`
	Title          string   `json:"title"`
	PRURL          string   `json:"pr_url,omitempty"`
	RepoURL        string   `json:"repo_url,omitempty"`
	Kind           string   `json:"kind"`
	State          string   `json:"state,omitempty"`
	Text           string   `json:"text"`
	At             int64    `json:"at,omitempty"`
	RunAgeSeconds  *int64   `json:"run_age_seconds,omitempty"`
	PR             *PRRead  `json:"pr,omitempty"`
	Options        []string `json:"options,omitempty"`
	Recommendation string   `json:"recommendation,omitempty"`
	WorkerWords    bool     `json:"worker_words,omitempty"`
	WorkerAdvice   bool     `json:"worker_advice,omitempty"`
	Decision       int64    `json:"decision,omitempty"`
	Event          int64    `json:"event,omitempty"`
	Note           int64    `json:"note,omitempty"`
	DuplicateOf    []int64  `json:"duplicate_of,omitempty"`
	Blocker        string   `json:"blocker,omitempty"`
	BlockerLane    string   `json:"blocker_lane,omitempty"`
}

type PRRead struct {
	State      string `json:"state"`
	Head       string `json:"head,omitempty"`
	CI         string `json:"ci"`
	Review     string `json:"review"`
	ReadAt     int64  `json:"read_at"`
	AgeSeconds *int64 `json:"age_seconds,omitempty"`
	LastError  string `json:"last_error,omitempty"`
}

// Snapshot captures all four sections in one short read transaction. Options
// carry the clock, so the same stored state and options give identical JSON.
// It deliberately keeps no last-seen mark and is reusable by ak dash.
func Snapshot(s *store.Store, o Options) (*Report, error) {
	since := o.Now - Lookback
	if o.Since != nil {
		since = *o.Since
	}
	if since > o.Now {
		return nil, fmt.Errorf("bearings: since is in the future")
	}
	b := &Report{Now: o.Now, Since: since, YourCall: []Item{}, RecentlyLanded: []Item{},
		Underway: []Item{}, Next: []Item{}}
	err := s.Read(func(q store.Q) error {
		repoPaths := map[string]bool{}
		if o.Repo != "" {
			repos, err := store.ListRepos(q)
			if err != nil {
				return err
			}
			for _, r := range repos {
				if o.Repo == r.Name || o.Repo == r.Path {
					o.Repo = repoKey(&store.Lane{Repo: r.Path, OriginURL: r.Origin})
					break
				}
			}
			for _, r := range repos {
				if repoKey(&store.Lane{Repo: r.Path, OriginURL: r.Origin}) == o.Repo {
					repoPaths[r.Path] = true
				}
			}
		}
		views, err := supervisor.ReadStatus(q, o.Now, supervisor.DefaultBusyStale)
		if err != nil {
			return err
		}
		byID := map[string]*store.Lane{}
		selected := make([]supervisor.LaneView, 0, len(views))
		ready := map[string]bool{}
		for i := range views {
			v := &views[i]
			l := &v.Lane
			if o.Repo != "" && o.Repo != l.Repo && o.Repo != repoKey(l) && !repoPaths[l.Repo] {
				continue
			}
			byID[l.ID] = l
			selected = append(selected, *v)
			if ready[l.ID], err = projectLane(q, b, v, views); err != nil {
				return err
			}
		}
		if err := projectCalls(q, b, selected, ready); err != nil {
			return err
		}
		if err := projectMemory(q, b, byID, o.Repo); err != nil {
			return err
		}
		if err := projectLanded(q, b, byID); err != nil {
			return err
		}
		leader, err := store.CurrentLeader(q)
		switch {
		case errors.Is(err, store.ErrNotFound):
			return nil
		case err != nil:
			return err
		case !leader.Kinds || !leader.Verify || !leader.Judge || !leader.Follow || !leader.Accounts || !leader.Skills:
			b.Next = append(b.Next, Item{Kind: "warning", Title: "Older supervisor build",
				Text: "The recorded supervisor predates current kernel features; restart it to use this build."})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("bearings: %w", err)
	}
	sort.SliceStable(b.YourCall, func(i, j int) bool {
		a, z := b.YourCall[i], b.YourCall[j]
		if callOrder(a.Kind) != callOrder(z.Kind) {
			return callOrder(a.Kind) < callOrder(z.Kind)
		}
		if a.Kind == "memory" && a.Repo != z.Repo {
			return a.Repo < z.Repo
		}
		if a.Lane != z.Lane {
			return a.Lane < z.Lane
		}
		return a.At < z.At
	})
	sort.Slice(b.RecentlyLanded, func(i, j int) bool {
		a, z := b.RecentlyLanded[i], b.RecentlyLanded[j]
		if a.At != z.At {
			return a.At > z.At
		}
		return a.Lane < z.Lane
	})
	return b, nil
}

func callOrder(kind string) int {
	for i, k := range []string{"question", "failed", "blocked", "stale", "dead", "merge_ready", "memory", "report"} {
		if kind == k {
			return i
		}
	}
	return 8
}

func projectLane(q store.Q, b *Report, v *supervisor.LaneView, views []supervisor.LaneView) (bool, error) {
	l := &v.Lane
	it := baseItem(l)
	var ready bool
	var err error
	if it.PR, ready, err = prRead(q, l, b.Now); err != nil {
		return false, err
	}
	r := v.Run
	if r != nil {
		age := max(int64(0), b.Now-r.StartedAt)
		it.RunAgeSeconds = &age
	}
	it.At, it.Text = l.UpdatedAt, l.State
	switch lane.State(l.State) {
	case lane.Running:
		it.Text = v.Activity
		if it.Text == "" {
			it.Text = "running; no current activity recorded"
		}
		it.WorkerWords = r != nil && r.WaitReason != "" && r.WaitUntil > b.Now
	case lane.Verifying:
		it.Text = v.Activity
		n := it
		n.Kind = "queued"
		switch l.VerifyStep {
		case supervisor.StepReview:
			if l.ReviewLane != "" {
				n.Blocker, n.BlockerLane = "lane", l.ReviewLane
				b.Next = append(b.Next, n)
			}
		case supervisor.StepJudge:
			n.Blocker = "judge"
			if n.BlockerLane, err = reviewJudge(l, views); err != nil {
				return false, err
			}
			if n.BlockerLane != "" {
				n.Blocker = "lane"
				n.Text = "waiting on judge lane " + n.BlockerLane + " about lane " + l.ReviewLane + "'s review"
			}
			b.Next = append(b.Next, n)
		}
	case lane.Queued:
		it.Blocker, it.Text, err = queuedBlocker(q, l, b.Now)
		if err != nil {
			return false, err
		}
		it.WorkerWords = it.Blocker == "process"
		n := it
		n.Kind = "queued"
		b.Next = append(b.Next, n)
	case lane.Following:
		it.Text = "following the PR for reviews, CI and merge"
	}
	if l.State == "running" || l.State == "verifying" || l.State == "queued" || l.State == "following" {
		it.Kind = "underway"
		b.Underway = append(b.Underway, it)
		if warning := harnessWarning(r); warning != "" {
			n := baseItem(l)
			n.Kind, n.Text = "warning", warning
			b.Next = append(b.Next, n)
		}
	}
	if l.ReviewOf != "" || l.JudgeOf != "" {
		return false, nil
	}
	if ready {
		n := it
		n.Kind, n.Text = "merge_ready", "PR ready to merge at the last forge read"
		n.Options = []string{"merge", "wait"}
		n.Recommendation = "Review the cached read's age and confirm the exact head before deciding to merge."
		b.YourCall = append(b.YourCall, n)
	}
	// Cancellation is the user's own action, so it is not an attention-feed
	// notification. The full snapshot still includes work they can restart.
	if lane.State(l.State) == lane.Cancelled {
		it.Kind, it.Text = "cancelled", "cancelled; the work was kept"
		it.Options = []string{"retry_lane", "leave cancelled"}
		it.Recommendation = "Retry only if you want to restart this cancelled work."
		b.YourCall = append(b.YourCall, it)
	}
	return ready, nil
}
