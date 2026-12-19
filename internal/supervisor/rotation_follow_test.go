package supervisor

import (
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

func TestRotationFollowPushReviewsFullDiffAndDelta(t *testing.T) {
	t.Parallel()
	e, ff := newFollowEnv(t)
	l, oldHead, _ := e.following(ff)
	e.repoChecks(devlane.RepoConfig{NoChecks: true, Review: true, ReviewRounds: 1})
	// A steer on the open PR is another delivery, not a bypass of review.
	e.send(CmdSteer, l.ID, Command{Text: "add a follow-up"})
	r := e.launches(2)
	l = e.lane(l.ID)
	l.ReviewCycle.History = []store.ReviewRound{{Lane: l.ID + "-r1", Model: "old", Head: oldHead, Verdict: "approve"}}
	l.ReviewCycle.Started, l.ReviewCycle.Since = 1, 1
	if err := store.SaveLane(e.sv.S.DB, l, e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	rv, rr := e.finish(l.ID, r, "follow.txt")
	if !strings.Contains(rr.Spec.Prompt, "git diff origin/main...HEAD") ||
		!strings.Contains(rr.Spec.Prompt, "git log "+oldHead+"..HEAD") ||
		!strings.Contains(rr.Spec.Prompt, "full PR diff") {
		t.Fatalf("follow review lacks full diff/delta:\n%s", rr.Spec.Prompt)
	}
	if remote := git(t, e.repo, "ls-remote", "origin", l.Branch); !strings.Contains(remote, oldHead) {
		t.Fatalf("follow-up pushed before review: %s", remote)
	}
	ff.set(l.PRURL, green(l, rv.StartAt))
	e.declare(rr, worker.Declaration{Kind: worker.Complete, Verdict: worker.VerdictApprove})
	e.tick()
	e.tick()
	l = e.want(l.ID, "following")
	if len(l.ReviewCycle.History) != 2 || l.ReviewCycle.Since != 2 {
		t.Fatalf("follow budget not reset: %+v", l.ReviewCycle)
	}
	e.send(CmdSteer, l.ID, Command{Text: "nothing else is needed"})
	r = e.launches(4)
	e.declare(r, worker.Declaration{Kind: worker.Complete, NoChange: true, Note: "already done"})
	e.tick()
	e.want(l.ID, "following")
	if len(e.ad.Launches()) != 4 {
		t.Fatal("no-change follow round started a review")
	}
}
