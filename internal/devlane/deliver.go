package devlane

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/venkata91/agent-kernel/internal/store"
)

// Delivery modes, chosen per lane at submit. The kernel never merges in any
// of them.
const (
	DeliverPR    = "pr"    // push the branch and open a PR
	DeliverPush  = "push"  // push the branch, open no PR
	DeliverLocal = "local" // push nothing; the branch waits in the repo
	DeliverNone  = "none"  // a report lane: nothing is delivered
)

// ParseDelivery checks a delivery mode. Empty means DeliverPR.
func ParseDelivery(s string) (string, error) {
	switch s {
	case "":
		return DeliverPR, nil
	case DeliverPR, DeliverPush, DeliverLocal:
		return s, nil
	}
	return "", fmt.Errorf("unknown delivery %q; use pr, push or local", s)
}

func modeOf(l *store.Lane) string {
	if l.Delivery == "" {
		return DeliverPR
	}
	return l.Delivery
}

// Delivery is the outcome of Deliver. A non-empty Reject means the work
// itself is not ready, and the worker must fix it. Infrastructure failures
// come back as errors instead, so the event store retries them with backoff.
type Delivery struct {
	PRURL  string
	Head   string
	Where  string // where the delivered work is: the PR, the pushed branch, or the local branch
	Reject string
}

// Deliver verifies the lane's worktree and delivers it by the lane's mode:
// for pr and push it pushes the branch, and for pr it finds or creates the
// PR. Each external step is an effect row: intent first, then an external
// lookup, then create only if absent, so a crash or retry never duplicates a
// push or a PR. A local lane has no external step. summary is the worker's
// complete summary, which goes into the PR body.
func Deliver(s *store.Store, now int64, l *store.Lane, forge Forge, summary string) (Delivery, error) {
	wt := l.Worktree
	head, reject, err := Precheck(l)
	if err != nil || reject != "" {
		return Delivery{Reject: reject}, err
	}
	mode := modeOf(l)
	if mode == DeliverLocal {
		return Delivery{Head: head, Where: Ready(l)}, nil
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
	if mode == DeliverPush {
		return Delivery{Head: head, Where: Ready(l)}, nil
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
		if pr, err = forge.CreatePR(wt, l.BaseBranch, l.Branch, l.Title, prBody(l, summary)); err != nil {
			return Delivery{}, err
		}
	}
	if err := store.FinishEffect(s.DB, now, prEff.ID, "done", pr.URL, pr.State); err != nil {
		return Delivery{}, err
	}
	if pr.HeadRefOid != "" && pr.HeadRefOid != head {
		return Delivery{}, fmt.Errorf("PR %s head is %s, worktree HEAD is %s", pr.URL, pr.HeadRefOid, head)
	}
	return Delivery{PRURL: pr.URL, Head: head, Where: pr.URL}, nil
}

// Precheck checks that a lane's worktree is ready to verify and deliver:
// nothing uncommitted, and commits beyond origin/<base>. It returns the HEAD
// commit, or in reject what the worker must fix.
func Precheck(l *store.Lane) (head, reject string, err error) {
	wt := l.Worktree
	dirty, err := Dirty(wt)
	if err != nil {
		return "", "", err
	}
	if dirty != "" {
		return "", "the worktree has uncommitted changes; commit or remove them:\n" + dirty, nil
	}
	// A local lane counts commits against origin/<base> as last fetched, so it
	// needs no network.
	if modeOf(l) != DeliverLocal {
		if _, err := git(wt, "fetch", "origin", l.BaseBranch); err != nil {
			return "", "", err
		}
	}
	ahead, err := Ahead(wt, l.BaseBranch)
	if err != nil {
		return "", "", err
	}
	if ahead == 0 {
		return "", fmt.Sprintf("branch %s has no commits beyond origin/%s; commit your change, "+
			"or if the task needs none, report complete with no_change and say why", l.Branch, l.BaseBranch), nil
	}
	head, err = Head(wt)
	return head, "", err
}

// Changes describes what in worktree wt would be lost if it were removed:
// uncommitted or untracked files, or commits beyond origin/<base> as last
// fetched. It returns "" when there is nothing. It does not fetch, so it
// needs no network.
func Changes(wt, base string) (string, error) {
	dirty, err := Dirty(wt)
	if err != nil {
		return "", err
	}
	if dirty != "" {
		return "uncommitted changes:\n" + dirty, nil
	}
	ahead, err := Ahead(wt, base)
	if err != nil {
		return "", err
	}
	if ahead > 0 {
		return fmt.Sprintf("%d commit(s) beyond origin/%s", ahead, base), nil
	}
	return "", nil
}

// ConfirmNoChange checks a dev lane whose worker reported complete with
// no_change: the worktree must hold no change at all. A non-empty reject goes
// back to the worker, like a delivery reject.
func ConfirmNoChange(l *store.Lane) (reject string, err error) {
	found, err := Changes(l.Worktree, l.BaseBranch)
	if err != nil || found == "" {
		return "", err
	}
	return "you reported that no change is needed, but the worktree has " + found +
		"\nRemove them and report no_change again, or commit your change and report complete without no_change.", nil
}

// Ready says where a delivered lane's work waits: its PR, its pushed branch,
// or its local branch.
func Ready(l *store.Lane) string {
	switch modeOf(l) {
	case DeliverPush:
		return "origin/" + l.Branch
	case DeliverLocal:
		return fmt.Sprintf("branch %s in %s", l.Branch, l.Repo)
	}
	return l.PRURL
}

// LandLocal says how to land a local lane's branch. The kernel never runs it,
// but the captain pastes it into a shell.
func LandLocal(l *store.Lane) string {
	return fmt.Sprintf("with %s checked out in %s, run git -C %s merge %s", l.BaseBranch, l.Repo, ShellQuote(l.Repo), ShellQuote(l.Branch))
}

var shSafe = regexp.MustCompile(`^[A-Za-z0-9._/=:@+-]+$`)

// ShellQuote quotes s for a command the captain may paste into a shell.
func ShellQuote(s string) string {
	if shSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func prBody(l *store.Lane, summary string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Opened by agent-kernel for lane %s.\n", l.ID)
	// GitHub caps a PR body at 65536 characters.
	if summary = strings.TrimSpace(summary); summary != "" {
		fmt.Fprintf(&b, "\n## Summary\n\n%s\n", clipText(summary, 30000))
	}
	fmt.Fprintf(&b, "\n## Task\n\n%s\n", clipText(quote(l.Task), 30000))
	return b.String()
}

func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "\n..."
}

func quote(s string) string {
	return "> " + strings.ReplaceAll(strings.TrimSpace(s), "\n", "\n> ")
}
