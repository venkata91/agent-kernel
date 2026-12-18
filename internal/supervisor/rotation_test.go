package supervisor

import (
	"testing"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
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
