package devlane

import (
	"context"
	"crypto/sha256"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/venkata91/agent-kernel/internal/app"
	"github.com/venkata91/agent-kernel/internal/store"
)

// Delivery modes, chosen per lane at submit. The kernel never merges in any
// of them.
const (
	DeliverPR    = "pr"    // push the branch and open a PR
	DeliverPush  = "push"  // push the branch, open no PR
	DeliverLocal = "local" // push nothing; the branch waits in the repo
	DeliverNone  = "none"  // a report lane: nothing is delivered
	// DeliverNoMistakes pushes the branch to the repo's no-mistakes gate,
	// whose own pipeline reviews and tests it, pushes it and opens the PR.
	DeliverNoMistakes = "no-mistakes"
)

// NoMistakesRemote is the git remote `no-mistakes init` adds for its gate.
const NoMistakesRemote = "no-mistakes"

// NoMistakesReady says why repo cannot hand lanes to no-mistakes, or "".
func NoMistakesReady(repo string) string {
	if _, err := lookPath("no-mistakes"); err != nil {
		return "the no-mistakes command is not on PATH"
	}
	if _, err := git(repo, "remote", "get-url", NoMistakesRemote); err != nil {
		return fmt.Sprintf("%s has no %q remote; run no-mistakes init there first", repo, NoMistakesRemote)
	}
	return ""
}

// ParseDelivery checks a delivery mode. Empty means DeliverPR.
func ParseDelivery(s string) (string, error) {
	switch s {
	case "":
		return DeliverPR, nil
	case DeliverPR, DeliverPush, DeliverLocal, DeliverNoMistakes:
		return s, nil
	}
	return "", fmt.Errorf("unknown delivery %q; use pr, push, local or no-mistakes", s)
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
	Reject Reject
}

// A Reject is what a worker must fix before its lane can deliver. Feedback,
// for the worker, may list files the worker made; Reason, which the captain
// reads as the kernel's own words, only counts them.
type Reject struct{ Feedback, Reason string }

func plainReject(s string) Reject { return Reject{s, s} }

// Deliver verifies the lane's worktree and delivers it by the lane's mode:
// for pr and push it pushes the branch, and for pr it finds or creates the
// PR. Each external step is an effect row: intent first, then an external
// lookup, then create only if absent, so a crash or retry never duplicates a
// push or a PR. A local lane has no external step, and a no-mistakes lane's
// only one is the push to its gate. PR metadata comes from the completion
// stored on the lane, separately from the worker's status summary.
func Deliver(ctx context.Context, s *store.Store, now int64, l *store.Lane, forge Forge, summary string) (Delivery, error) {
	head, reject, err := Precheck(ctx, l)
	if err != nil || reject.Feedback != "" {
		return Delivery{Reject: reject}, err
	}
	return DeliverHead(ctx, s, now, l, forge, summary, head)
}

// DeliverHead is Deliver for the head a Precheck just returned, so it does
// not fetch again. It refuses if HEAD has moved since: that commit was not
// the one checked.
func DeliverHead(ctx context.Context, s *store.Store, now int64, l *store.Lane, forge Forge, summary, head string) (Delivery, error) {
	w := LaneWorktree(l)
	wt := w.Dir
	if got, err := Head(w); err != nil {
		return Delivery{}, err
	} else if got != head {
		return Delivery{}, fmt.Errorf("HEAD moved from %s to %s during delivery", head, got)
	}
	if reject := DescriptionReject(l); reject.Feedback != "" {
		return Delivery{Reject: reject}, nil
	}
	mode := modeOf(l)
	switch mode {
	case DeliverLocal:
		return Delivery{Head: head, Where: Ready(l)}, nil
	case DeliverNoMistakes:
		if why := NoMistakesReady(l.Repo); why != "" {
			return Delivery{}, fmt.Errorf("cannot hand off to no-mistakes: %s", why)
		}
		to := NoMistakesRemote
		if l.HandoffURL != "" {
			to = l.HandoffURL
		}
		if err := pushOnce(ctx, s, now, l, "handoff", to, head); err != nil {
			return Delivery{}, err
		}
		return Delivery{Head: head, Where: Ready(l)}, nil
	}
	fetchURL, pushURL := remotes(l)
	if err := pushOnce(ctx, s, now, l, "push", pushURL, head); err != nil {
		return Delivery{}, err
	}
	if mode == DeliverPush {
		return Delivery{Head: head, Where: Ready(l)}, nil
	}

	// The PR is looked for even once its effect is done: it may have merged
	// or closed since, and a closed one is opened again.
	var pr *PR
	_, err := app.RunEffect(ctx, s.DB, now, l.ID, app.Effect{Kind: "pr", Key: "pr:" + l.ID, Refind: true,
		Find: func(ctx context.Context) (app.Result, bool, error) {
			found, err := forge.FindPR(ctx, wt, l.Branch)
			if err != nil {
				return app.Result{}, false, err
			}
			// A merged PR at another commit is an earlier delivery (a retried
			// lane's, or an old lane's that had this branch name), not this one.
			if found != nil && found.State == "MERGED" && found.HeadRefOid != head {
				found = nil
			}
			// A lane that already has a PR (a follow-up round, or a retry of
			// a lane that followed one) delivers to it, never to a new one:
			// that PR merged or closed since the kernel last read it.
			if l.PRURL != "" && (found == nil || found.URL != l.PRURL) {
				same := false
				if found != nil {
					same, err = ReconcilePR(ctx, s, now, l, forge, found.URL)
				}
				if !same {
					why := fmt.Sprintf("%s is no longer open at %s; a lane with a PR never opens a new one", l.PRURL, l.Branch)
					if err != nil {
						return app.Result{}, false, fmt.Errorf("%s: %w", why, err)
					}
					return app.Result{}, false, fmt.Errorf("%s", why)
				}
			}
			if found == nil {
				return app.Result{}, false, nil
			}
			pr = found
			return app.Result{ExternalID: pr.URL, Detail: pr.State}, true, nil
		},
		Do: func(ctx context.Context) (app.Result, error) {
			// A PR opens at origin's branch head, so that must be HEAD. A done
			// push effect skips the push, and the branch may have moved since
			// (a reviewer's commit on a since-merged PR, say).
			got, err := remoteSHA(ctx, w, fetchURL, l.Branch)
			if err != nil {
				return app.Result{}, err
			}
			if got != head {
				return app.Result{}, fmt.Errorf("origin has %s at %q, not HEAD %s; not opening a PR for it", l.Branch, got, head)
			}
			if pr, err = forge.CreatePR(ctx, wt, l.BaseBranch, l.Branch, *l.PRTitle, prBody(l, *l.PRBody)); err != nil {
				// A gh pr create that a killed supervisor left running may have
				// opened the PR since FindPR looked, and this one failed on it.
				// A cancelled or timed-out delivery stops here instead.
				if ctx.Err() != nil {
					return app.Result{}, err
				}
				found, ferr := forge.FindPR(ctx, wt, l.Branch)
				if ferr != nil || found == nil || found.State != "OPEN" {
					return app.Result{}, err
				}
				pr = found
			}
			return app.Result{ExternalID: pr.URL, Detail: pr.State}, nil
		}})
	if err != nil {
		return Delivery{}, err
	}
	if pr.HeadRefOid != "" && pr.HeadRefOid != head {
		return Delivery{}, fmt.Errorf("PR %s head is %s, worktree HEAD is %s", pr.URL, pr.HeadRefOid, head)
	}
	if l.PRURL != "" && l.PRTitle != nil && l.PRBody != nil {
		if pr.State != "OPEN" {
			return Delivery{}, fmt.Errorf("PR %s is %s; not editing it", pr.URL, pr.State)
		}
		title, body := *l.PRTitle, prBody(l, *l.PRBody)
		digest := sha256.Sum256([]byte(title + "\x00" + body))
		_, err := app.RunEffect(ctx, s.DB, now, l.ID, app.Effect{Kind: "pr_edit",
			Key: fmt.Sprintf("pr_edit:%s:%s:%x", l.ID, head, digest),
			Find: func(ctx context.Context) (app.Result, bool, error) {
				found, err := forge.FindPR(ctx, wt, l.Branch)
				if err != nil {
					return app.Result{}, false, err
				}
				if found == nil || found.URL != l.PRURL || found.State != "OPEN" || (found.HeadRefOid != "" && found.HeadRefOid != head) {
					return app.Result{}, false, fmt.Errorf("PR changed before its description could be edited")
				}
				return app.Result{ExternalID: found.URL}, found.Title == title && found.Body == body, nil
			},
			Do: func(ctx context.Context) (app.Result, error) {
				err := forge.EditPR(ctx, wt, l.PRURL, title, body)
				return app.Result{ExternalID: l.PRURL}, err
			}})
		if err != nil {
			return Delivery{}, err
		}
	}
	return Delivery{PRURL: pr.URL, Head: head, Where: pr.URL}, nil
}

// pushOnce pushes head to the lane's branch on remote, recorded as an effect
// so a retry pushes only what is not there yet.
func pushOnce(ctx context.Context, s *store.Store, now int64, l *store.Lane, kind, remote, head string) error {
	w := LaneWorktree(l)
	var got string
	_, err := app.RunEffect(ctx, s.DB, now, l.ID, app.Effect{Kind: kind, Key: pushKey(kind, l.ID, head),
		Find: func(ctx context.Context) (app.Result, bool, error) {
			var err error
			got, err = remoteSHA(ctx, w, remote, l.Branch)
			return app.Result{ExternalID: head}, err == nil && got == head, err
		},
		Do: func(ctx context.Context) (app.Result, error) {
			lease := ""
			if got != "" && !w.gitOK("merge-base", "--is-ancestor", got, head) {
				// HEAD rewrote what is there (an amend or a rebase). Replace it
				// only if it is one of the kernel's own pushes to the lane's own
				// branch.
				if l.Branch != "ak/"+l.ID {
					return app.Result{}, fmt.Errorf("%s has %s at %s, which HEAD does not contain; the kernel replaces a "+
						"rewritten branch only on the lane's own ak/%s", remote, l.Branch, got, l.ID)
				}
				ours, err := kernelPushed(s, l.ID, kind, got)
				if err != nil {
					return app.Result{}, err
				}
				if !ours {
					return app.Result{}, fmt.Errorf("%s has %s at %s, which the kernel did not push; it will not overwrite it. "+
						"Delete or reset the remote branch, or have the worker rebase onto it",
						remote, l.Branch, got)
				}
				lease = got
			}
			if err := push(ctx, w, remote, l.Branch, head, lease); err != nil {
				return app.Result{}, err
			}
			got, err := remoteSHA(ctx, w, remote, l.Branch)
			if err != nil {
				return app.Result{}, err
			}
			if got != head {
				return app.Result{}, fmt.Errorf("%s has %s at %q after push, want %s", remote, l.Branch, got, head)
			}
			return app.Result{ExternalID: head}, nil
		}})
	return err
}

func pushKey(kind, laneID, sha string) string { return fmt.Sprintf("%s:%s:%s", kind, laneID, sha) }

// kernelPushed reports whether the lane ever set out to push sha. A pending
// effect counts, since its push may have landed unrecorded. Any push counts,
// not only the newest done one, because a worker can go back to an earlier
// commit whose retried push then lands last.
func kernelPushed(s *store.Store, laneID, kind, sha string) (bool, error) {
	effs, err := store.LaneEffects(s.DB, laneID)
	if err != nil {
		return false, err
	}
	key := pushKey(kind, laneID, sha)
	for _, e := range effs {
		if e.IdemKey == key {
			return true, nil
		}
	}
	return false, nil
}

// Precheck checks that a lane's worktree is ready to verify and deliver:
// nothing uncommitted, and commits beyond origin/<base>. It returns the HEAD
// commit, or in reject what the worker must fix.
func Precheck(ctx context.Context, l *store.Lane) (head string, reject Reject, err error) {
	w := LaneWorktree(l)
	dirty, err := Dirty(w)
	if err != nil {
		return "", Reject{}, err
	}
	if dirty != "" {
		lead := "the worktree has uncommitted changes; commit or remove them"
		return "", Reject{lead + ":\n" + dirty, lead + " (" + dirtyCount(dirty) + ")"}, nil
	}
	// A local lane counts commits against origin/<base> as last fetched, so it
	// needs no network.
	if modeOf(l) != DeliverLocal {
		fetchURL, _ := remotes(l)
		ref := "refs/heads/" + l.BaseBranch
		if err := fetching(ctx, w.Repo, func() error {
			_, err := w.gitCtx(ctx, "fetch", fetchURL, "+"+ref+":refs/remotes/origin/"+l.BaseBranch)
			return err
		}); err != nil {
			return "", Reject{}, err
		}
	}
	ahead, err := Ahead(w, l.BaseBranch)
	if err != nil {
		return "", Reject{}, err
	}
	if ahead == 0 {
		return "", plainReject(fmt.Sprintf("branch %s has no commits beyond origin/%s; commit your change, "+
			"or if the task needs none, report complete with no_change and say why", l.Branch, l.BaseBranch)), nil
	}
	head, err = Head(w)
	return head, Reject{}, err
}

// Changes describes what in worktree w would be lost if it were removed:
// uncommitted or untracked files, or commits beyond origin/<base> as last
// fetched. It returns "" when there is nothing. It counts files rather than
// naming them, since the worker chose the names. It does not fetch, so it
// needs no network.
func Changes(w Worktree, base string) (string, error) {
	return ChangesSince(w, "origin/"+base, "origin/"+base)
}

// ChangesSince is Changes counting commits beyond from, which what names.
func ChangesSince(w Worktree, from, what string) (string, error) {
	dirty, err := Dirty(w)
	if err != nil {
		return "", err
	}
	if dirty != "" {
		return "uncommitted changes (" + dirtyCount(dirty) + ")", nil
	}
	out, err := w.git("rev-list", "--count", from+"..HEAD")
	if err != nil {
		return "", err
	}
	if ahead, err := strconv.Atoi(out); err != nil {
		return "", err
	} else if ahead > 0 {
		return fmt.Sprintf("%d commit(s) beyond %s", ahead, what), nil
	}
	return "", nil
}

// ConfirmNoChange checks a dev lane whose worker reported complete with
// no_change: the worktree must hold no change at all. A non-empty reject goes
// back to the worker, like a delivery reject.
func ConfirmNoChange(l *store.Lane) (Reject, error) {
	found, err := Changes(LaneWorktree(l), l.BaseBranch)
	if err != nil || found == "" {
		return Reject{}, err
	}
	lead := "you reported that no change is needed, but the worktree has " + found
	feedback := lead
	if dirty, err := Dirty(LaneWorktree(l)); err == nil && dirty != "" {
		feedback += ":\n" + dirty
	}
	return Reject{feedback + "\nRemove them and report no_change again, or commit your change and report complete without no_change.",
		lead}, nil
}

// Ready says where a delivered lane's work waits: its PR, its pushed branch,
// or its local branch.
func Ready(l *store.Lane) string {
	switch modeOf(l) {
	case DeliverPush:
		return "origin/" + l.Branch
	case DeliverLocal:
		return fmt.Sprintf("branch %s in %s", l.Branch, l.Repo)
	case DeliverNoMistakes:
		return fmt.Sprintf("branch %s, handed to no-mistakes", l.Branch)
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

func prBody(l *store.Lane, text string) string {
	footer := prFooter(l)
	body := []rune(text)
	if max := PRBodyCap - len([]rune(footer)); len(body) > max {
		body = append(body[:max-4], []rune("\n...")...)
	}
	return string(body) + footer
}

func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "\n..."
}

// quote treats a bare \r as a line end too, as Markdown does, so no line
// of s shows outside the quote.
func quote(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	return "> " + strings.ReplaceAll(strings.TrimSpace(s), "\n", "\n> ")
}
