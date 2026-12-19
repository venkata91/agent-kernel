package supervisor

import (
	"testing"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

func TestRotationRunningReviewUsesCurrentCap(t *testing.T) {
	t.Parallel()
	for _, scope := range []string{"lane", "repo"} {
		t.Run(scope, func(t *testing.T) {
			e := newEnv(t, hooked, nil)
			e.ad.Capability.PickModel = true
			rc := devlane.RepoConfig{NoChecks: true, Review: true, ReviewRounds: 1,
				ReviewModels: []store.ReviewModel{{Model: "a"}, {Model: "b"}}}
			e.repoChecks(rc)
			id := e.submit("task")
			e.tick()
			rv, rr := e.finish(id, e.launches(1), "change.txt")
			if scope == "lane" {
				e.send(CmdSetChecks, id, Command{ReviewRounds: 4})
			} else {
				rc.ReviewRounds = 4
				e.repoChecks(rc)
			}
			if l := e.lane(id); l.ReviewLane != rv.ID || l.VerifyStep != StepReview {
				t.Fatalf("budget update replaced the running reviewer: %+v", l)
			}
			e.declare(rr, worker.Declaration{Kind: worker.Complete, Verdict: worker.VerdictChanges,
				Findings: []store.Finding{{Text: "must fix", Severity: worker.SevBlocking}}})
			e.tick()
			e.tick()
			l := e.want(id, "running")
			if l.ReviewCycle.Pending || len(l.ReviewCycle.History) != 1 || l.ReviewCycle.History[0].Model != "a" {
				t.Fatalf("raised cap or reviewer identity lost: %+v", l.ReviewCycle)
			}
			_, next := e.finish(id, e.launches(3), "fixed.txt")
			if next.Spec.Model != "b" {
				t.Fatalf("rotation did not continue: %+v", next.Spec)
			}
		})
	}
}

func TestRotationSubmitAndSetChecks(t *testing.T) {
	t.Parallel()
	e := newEnv(t, hooked, nil)
	models := []store.ReviewModel{{Model: "a"}, {Model: "b"}}
	id, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "x", Repo: e.repo,
		NoChecks: true, Review: ReviewOn, ReviewModels: models, ReviewRounds: 7})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	l := e.lane(id)
	if len(l.ReviewCycle.Models) != 2 || l.ReviewCycle.Rounds != 7 {
		t.Fatalf("submit lost settings: %+v", l.ReviewCycle)
	}
	e.send(CmdSetChecks, id, Command{ReviewRounds: 9})
	if l = e.lane(id); l.ReviewCycle.Rounds != 9 || len(l.ReviewCycle.Models) != 2 {
		t.Fatalf("set checks lost settings: %+v", l.ReviewCycle)
	}
	for _, c := range []Command{
		{ReviewRounds: -1}, {ReviewModels: []store.ReviewModel{{Model: ""}}},
		{ReviewModels: []store.ReviewModel{{Model: "a", Harness: "agy"}}},
		{ReviewModels: []store.ReviewModel{{Model: "a", Effort: "bogus"}}},
	} {
		c.Task, c.Repo = "bad", e.repo
		if _, _, err := Submit(e.sv.S, e.clk.Now(), "", c); err == nil {
			t.Fatalf("invalid configuration accepted: %+v", c)
		}
	}

}

func TestRotationResetInheritsDefaults(t *testing.T) {
	t.Setenv("AK_REVIEW_MODELS", "environment")
	t.Setenv("AK_REVIEW_ROUNDS", "8")
	e := newEnv(t, hooked, nil)
	e.ad.Capability.PickModel = true
	rc := devlane.RepoConfig{ReviewModels: []store.ReviewModel{{Model: "repo"}}, ReviewRounds: 6}
	e.repoChecks(rc)
	id, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "task", Repo: e.repo,
		ReviewModels: []store.ReviewModel{{Model: "lane"}}, ReviewRounds: 3})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	e.send(CmdSetChecks, id, Command{ReviewModelsSet: true})
	l := e.lane(id)
	if len(l.ReviewCycle.Models) != 0 || l.ReviewCycle.Rounds != 3 {
		t.Fatalf("models reset altered the cap: %+v", l.ReviewCycle)
	}
	e.send(CmdSetChecks, id, Command{NoChecks: true})
	if e.lane(id).ReviewCycle.Rounds != 3 {
		t.Fatal("omitted cap cleared the override")
	}
	e.send(CmdSetChecks, id, Command{ReviewRoundsSet: true})
	e.reopen()
	l = e.lane(id)
	if len(l.ReviewCycle.Models) != 0 || l.ReviewCycle.Rounds != 0 {
		t.Fatalf("reset did not survive restart: %+v", l.ReviewCycle)
	}
	rc.ReviewModels, rc.ReviewRounds = []store.ReviewModel{{Model: "new-repo"}}, 5
	e.repoChecks(rc)
	models, cap, _, err := e.sv.defaults.reviewRotation(l, rc, "stub")
	if err != nil || len(models) != 1 || models[0].Model != "new-repo" || cap != 5 {
		t.Fatalf("did not inherit later repo defaults: %+v, %d, %v", models, cap, err)
	}
	rc.ReviewModels, rc.ReviewRounds = nil, 0
	e.repoChecks(rc)
	models, cap, _, err = e.sv.defaults.reviewRotation(l, rc, "stub")
	if err != nil || len(models) != 1 || models[0].Model != "environment" || cap != 8 {
		t.Fatalf("did not inherit environment defaults: %+v, %d, %v", models, cap, err)
	}
}

func TestRotationResetReturnsToLegacy(t *testing.T) {
	t.Parallel()
	e := newEnv(t, hooked, nil)
	e.ad.Capability.PickModel = true
	id, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "task", Repo: e.repo, NoChecks: true, Review: ReviewOn,
		ReviewModels: []store.ReviewModel{{Model: "a"}, {Model: "b"}}, ReviewRounds: 3})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	e.send(CmdSetChecks, id, Command{ReviewModelsSet: true, ReviewRoundsSet: true})
	rv, rr := e.finish(id, e.launches(1), "change.txt")
	if rv.Severities || len(rv.ReviewCycle.Models) != 0 {
		t.Fatalf("cleared overrides still enabled rotation: %+v", rv)
	}
	e.declare(rr, worker.Declaration{Kind: worker.Complete, Verdict: worker.VerdictApprove})
	e.tick()
	e.tick()
	e.want(id, "done")
}

func TestOldSupervisorRefusesRotationResets(t *testing.T) {
	t.Parallel()
	e := newEnv(t, hooked, nil)
	if err := store.ClearMeta(e.sv.S.DB, store.RotationOverridesMeta); err != nil {
		t.Fatal(err)
	}
	for _, c := range []Command{{ReviewModelsSet: true}, {ReviewRoundsSet: true}} {
		if _, err := Send(e.sv.S, e.clk.Now(), CmdSetChecks, "lane", c); err == nil {
			t.Fatalf("sent a reset to an older supervisor: %+v", c)
		}
	}
	if _, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "task", Repo: e.repo,
		ReviewModels: []store.ReviewModel{}}); err != nil {
		t.Fatalf("an empty initial list is inheritance, not a reset: %v", err)
	}
}
