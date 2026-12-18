package supervisor

import (
	"testing"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

func TestRotationClean(t *testing.T) {
	models := []store.ReviewModel{{Model: "a"}, {Model: "b"}, {Model: "a"}}
	c := store.ReviewCycle{}
	if rotationClean(c, models, "head") {
		t.Fatal("unreviewed head is clean")
	}

	c.History = append(c.History, store.ReviewRound{Model: "a", Head: "head", Verdict: "approve"})
	if rotationClean(c, models, "head") {
		t.Fatal("one of two models is insufficient")
	}
	c.History = append(c.History, store.ReviewRound{Model: "b", Head: "head", Verdict: "changes", Blocking: 1})
	if rotationClean(c, models, "head") {
		t.Fatal("blocking review is clean")
	}
	c.History = append(c.History, store.ReviewRound{Model: "b", Head: "head", Verdict: "approve"})
	if !rotationClean(c, models, "head") || rotationClean(c, models, "new-head") {
		t.Fatal("latest reviews must approve the same head")
	}
}

func TestRotationSettings(t *testing.T) {
	t.Setenv("AK_REVIEW_MODELS", "a:high,b")
	t.Setenv("AK_REVIEW_ROUNDS", "6")
	l := &store.Lane{}
	models, cap, enabled, err := reviewRotation(l, devlane.RepoConfig{}, "copilot")
	if err != nil || !enabled || cap != 6 || len(models) != 2 || models[0].Effort != "high" {
		t.Fatalf("models=%+v cap=%d enabled=%v err=%v", models, cap, enabled, err)
	}

	l.ReviewCycle.Models = []store.ReviewModel{{Model: "lane"}}
	l.ReviewCycle.Rounds = 3
	models, cap, _, err = reviewRotation(l, devlane.RepoConfig{ReviewRounds: 8}, "copilot")
	if err != nil || models[0].Model != "lane" || cap != 3 {
		t.Fatalf("lane precedence: %+v %d %v", models, cap, err)
	}
	t.Setenv("AK_REVIEW_ROUNDS", "nonsense")
	if _, _, _, err := reviewRotation(&store.Lane{}, devlane.RepoConfig{}, "copilot"); err == nil {
		t.Fatal("invalid environment cap accepted")
	}
}

func TestRotationReviewsTwoModels(t *testing.T) {
	e := newEnv(t, hooked, nil)
	caps := e.ad.Caps()
	caps.PickModel = true
	caps.PickReasoningEffort = true
	e.ad.Capability = caps
	e.repoChecks(devlane.RepoConfig{NoChecks: true, Review: true, ReviewReasoningEffort: "medium",
		ReviewModels: []store.ReviewModel{{Model: "a", Harness: "stub", Effort: "high"}, {Model: "b"}}})
	id := e.submit("x")
	e.tick()
	rv, rr := e.finish(id, e.launches(1), "a.txt")
	if rr.Spec.Model != "a" || rr.Spec.ReasoningEffort != "high" || !rv.Severities {
		t.Fatalf("first reviewer %+v", rv)
	}
	e.declare(rr, worker.Declaration{Kind: worker.Complete, Verdict: worker.VerdictApprove})
	e.tick()
	e.tick()
	l := e.want(id, "verifying")
	if l.ReviewedHead != "" || e.fg.creates != 0 {
		t.Fatal("delivered after only one model")
	}
	r2 := e.launches(3)
	if r2.Spec.Model != "b" || r2.Spec.LaneID != id+"-r2" || r2.Spec.ReasoningEffort != "medium" {
		t.Fatalf("second reviewer %+v", r2.Spec)
	}
	e.declare(r2, worker.Declaration{Kind: worker.Complete, Verdict: worker.VerdictApprove})
	e.tick()
	e.tick()
	l = e.want(id, "done")
	if len(l.ReviewCycle.History) != 2 || l.ReviewedHead != rv.StartAt {
		t.Fatalf("completed cycle %+v", l.ReviewCycle)
	}
	if l.ReviewCycle.History[0].Effort != "high" || l.ReviewCycle.History[1].Effort != "medium" {
		t.Fatalf("reviewer efforts not recorded: %+v", l.ReviewCycle.History)
	}
}
