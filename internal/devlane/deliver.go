package devlane

import (
	"fmt"
	"strings"

	"github.com/venkata91/agent-kernel/internal/store"
)

// Delivery is the outcome of Deliver. A non-empty Reject means the work
// itself is not ready, and the worker must fix it. Infrastructure failures
// come back as errors instead, so the event store retries them with backoff.
type Delivery struct {
	PRURL  string
	Head   string
	Reject string
}

// Deliver verifies the lane's worktree, pushes the branch and finds or creates
// its PR. Each external step is an effect row: intent first, then an external
// lookup, then create only if absent, so a crash or retry never duplicates a
// push or a PR.
func Deliver(s *store.Store, now int64, l *store.Lane, forge Forge) (Delivery, error) {
	wt := l.Worktree
	dirty, err := Dirty(wt)
	if err != nil {
		return Delivery{}, err
	}
	if dirty != "" {
		return Delivery{Reject: "the worktree has uncommitted changes; commit or remove them:\n" + dirty}, nil
	}
	if _, err := git(wt, "fetch", "origin", l.BaseBranch); err != nil {
		return Delivery{}, err
	}
	ahead, err := Ahead(wt, l.BaseBranch)
	if err != nil {
		return Delivery{}, err
	}
	if ahead == 0 {
		return Delivery{Reject: fmt.Sprintf("branch %s has no commits beyond origin/%s; commit your change", l.Branch, l.BaseBranch)}, nil
	}
	head, err := Head(wt)
	if err != nil {
		return Delivery{}, err
	}

	push, err := store.EnsureEffect(s.DB, now, l.ID, "push", fmt.Sprintf("push:%s:%s", l.ID, head))
	if err != nil {
		return Delivery{}, err
	}
	if push.Status != "done" {
		remote, err := RemoteSHA(wt, l.Branch)
		if err != nil {
			return Delivery{}, err
		}
		if remote != head {
			if err := Push(wt, l.Branch); err != nil {
				return Delivery{}, err
			}
			if remote, err = RemoteSHA(wt, l.Branch); err != nil {
				return Delivery{}, err
			}
		}
		if remote != head {
			return Delivery{}, fmt.Errorf("origin has %s at %q after push, want %s", l.Branch, remote, head)
		}
		if err := store.FinishEffect(s.DB, now, push.ID, "done", head, ""); err != nil {
			return Delivery{}, err
		}
	}

	prEff, err := store.EnsureEffect(s.DB, now, l.ID, "pr", "pr:"+l.ID)
	if err != nil {
		return Delivery{}, err
	}
	pr, err := forge.FindPR(wt, l.Branch)
	if err != nil {
		return Delivery{}, err
	}
	if pr == nil {
		if pr, err = forge.CreatePR(wt, l.BaseBranch, l.Branch, l.Title, prBody(l)); err != nil {
			return Delivery{}, err
		}
	}
	if err := store.FinishEffect(s.DB, now, prEff.ID, "done", pr.URL, pr.State); err != nil {
		return Delivery{}, err
	}
	if pr.HeadRefOid != "" && pr.HeadRefOid != head {
		return Delivery{}, fmt.Errorf("PR %s head is %s, worktree HEAD is %s", pr.URL, pr.HeadRefOid, head)
	}
	return Delivery{PRURL: pr.URL, Head: head}, nil
}

func prBody(l *store.Lane) string {
	task := l.Task
	if len(task) > 4000 {
		task = task[:4000] + "\n..."
	}
	return fmt.Sprintf("Opened by agent-kernel for lane %s.\n\nTask:\n\n%s\n", l.ID, quote(task))
}

func quote(s string) string {
	return "> " + strings.ReplaceAll(strings.TrimSpace(s), "\n", "\n> ")
}
