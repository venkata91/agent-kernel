package supervisor

import (
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
)

func TestOldSupervisorRefusesRotationDefaults(t *testing.T) {
	e := newEnv(t, hooked, nil)
	if err := store.ClearMeta(e.sv.S.DB, store.RotationMeta); err != nil {
		t.Fatal(err)
	}
	e.repoChecks(devlane.RepoConfig{ReviewModels: []store.ReviewModel{{Model: "a"}}})
	if _, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "x", Repo: e.repo}); err == nil ||
		!strings.Contains(err.Error(), "ignores review rotation") {
		t.Fatalf("older leader silently accepted a repo rotation: %v", err)
	}
	if err := ReviewRotationReady(e.sv.S); err == nil {
		t.Fatal("repo settings would be silently ignored")
	}
}

func TestOldSupervisorIgnoresFrontendRotation(t *testing.T) {
	e := newEnv(t, hooked, nil)
	if err := store.ClearMeta(e.sv.S.DB, store.RotationMeta); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AK_REVIEW_MODELS", "frontend-reviewer")
	t.Setenv("AK_REVIEW_ROUNDS", "invalid")
	if _, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "task", Repo: e.repo}); err != nil {
		t.Fatalf("frontend rotation changed supervisor compatibility: %v", err)
	}
}
