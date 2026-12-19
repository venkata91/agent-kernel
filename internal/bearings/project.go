package bearings

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/venkata91/agent-kernel/internal/adapter/agy"
	"github.com/venkata91/agent-kernel/internal/adapter/claude"
	"github.com/venkata91/agent-kernel/internal/adapter/copilot"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/memory"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/supervisor"
	"github.com/venkata91/agent-kernel/internal/worker"
)

func reviewJudge(l *store.Lane, views []supervisor.LaneView) (string, error) {
	for _, v := range views {
		j := &v.Lane
		if j.JudgeOf != l.ID {
			continue
		}
		switch lane.State(j.State) {
		case lane.Done, lane.Failed, lane.Parked, lane.Cancelled, lane.Closed:
			continue
		}
		spec, err := worker.ParseJudgeSpec(j)
		if err != nil {
			return "", err
		}
		if spec.Class == supervisor.ClassReviewDone && spec.Subject.Lane == l.ID &&
			spec.Subject.Occurrence == l.ReviewLane && spec.Run == l.CurrentRunID {
			return j.ID, nil
		}
	}
	return "", nil
}

func repoKey(l *store.Lane) string {
	if l.OriginURL == "" {
		return l.Repo
	}
	return memory.OriginKey(l.OriginURL, l.Repo)
}

func baseItem(l *store.Lane) Item {
	it := Item{Lane: l.ID, Repo: repoKey(l), Title: l.Title, PRURL: l.PRURL, State: l.State}
	it.RepoURL = repoURL(it.Repo)
	if it.PRURL == "" && it.RepoURL != "" && l.PR > 0 {
		it.PRURL = fmt.Sprintf("%s/pull/%d", it.RepoURL, l.PR)
	}
	return it
}

func repoURL(key string) string {
	if key != "" && !filepath.IsAbs(key) {
		return "https://" + key
	}
	return ""
}

func prRead(q store.Q, l *store.Lane, now int64) (*PRRead, bool, error) {
	if l.PRURL == "" {
		return nil, false, nil
	}
	p := &PRRead{State: "unknown", CI: "unknown", Review: "unknown"}
	f, err := store.GetForgePR(q, l.ID)
	if errors.Is(err, store.ErrNotFound) {
		return p, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if f.PRURL != l.PRURL {
		return p, false, nil
	}
	p.ReadAt, p.LastError = f.ReadAt, f.LastError
	if f.ReadAt > 0 {
		age := max(int64(0), now-f.ReadAt)
		p.AgeSeconds = &age
	}
	if f.Status == "" {
		return p, false, nil
	}
	var st devlane.PRStatus
	if err := json.Unmarshal([]byte(f.Status), &st); err != nil {
		return nil, false, fmt.Errorf("lane %s: invalid stored PR read: %w", l.ID, err)
	}
	head, err := supervisor.DeliveredHead(q, l.ID)
	if err != nil {
		return nil, false, err
	}
	p.State, p.Head = st.State, st.Head
	rc, err := devlane.LoadRepoConfig(q, l.Repo)
	if err != nil {
		return nil, false, err
	}
	var ready bool
	p.CI, p.Review, ready = supervisor.CachedPRSummary(l, &st, head,
		devlane.ReviewEnabled(rc, devlane.LaneChecks{Review: l.Review}))
	return p, ready && f.ReadAt > 0, nil
}

func harnessWarning(r *store.Run) string {
	if r == nil || r.AdapterVersion == "" {
		return ""
	}
	verified := true
	switch r.Adapter {
	case "claude-code":
		verified = (&claude.Adapter{}).Verified(r.AdapterVersion)
	case "copilot":
		verified = (&copilot.Adapter{}).Verified(r.AdapterVersion)
	case "agy":
		verified = (&agy.Adapter{}).Verified(r.AdapterVersion)
	}
	if verified {
		return ""
	}
	return fmt.Sprintf("%s %s is outside this build's verified versions", r.Adapter, r.AdapterVersion)
}

func queuedBlocker(q store.Q, l *store.Lane, now int64) (kind, text string, err error) {
	rows, err := store.SinceMove(q, l.ID, supervisor.ActionRelaunchWait, supervisor.ActionRelaunchWaitOver)
	if err != nil {
		return "", "", err
	}
	if len(rows) > 0 && rows[len(rows)-1].Action == supervisor.ActionRelaunchWait {
		return "process", rows[len(rows)-1].Detail, nil
	}
	if l.NotBefore > now {
		return "backoff", fmt.Sprintf("retry in %s", age(l.NotBefore-now)), nil
	}
	return "slot", "waiting for a worker slot", nil
}
