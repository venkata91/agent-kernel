package supervisor

import (
	"testing"

	"github.com/venkata91/agent-kernel/internal/devlane"
)

func TestLaunchDefaults(t *testing.T) {
	t.Setenv("AK_HARNESS", "copilot")
	t.Setenv("AK_MODEL", "global")
	t.Setenv("AK_COPILOT_MODEL", "mai-experimental-internal")
	t.Setenv("AK_REVIEW_HARNESS", "")
	t.Setenv("AK_REVIEW_MODEL", "")
	c := Command{}
	resolveLaunch(&c, devlane.RepoConfig{}, "")
	if c.Harness != "copilot" || c.Model != "mai-experimental-internal" {
		t.Fatalf("global defaults: %+v", c)
	}

	c = Command{}
	resolveLaunch(&c, devlane.RepoConfig{Harness: "claude-code", Model: "repo"}, "")
	if c.Harness != "claude-code" || c.Model != "repo" {
		t.Fatalf("repo defaults: %+v", c)
	}
	c = Command{Harness: "copilot", Model: "lane"}
	resolveLaunch(&c, devlane.RepoConfig{Harness: "claude-code", Model: "repo"}, "")
	if c.Harness != "copilot" || c.Model != "lane" {
		t.Fatalf("lane defaults: %+v", c)
	}
	t.Setenv("AK_HARNESS", "")
	t.Setenv("AK_MODEL", "")
	c = Command{}
	resolveLaunch(&c, devlane.RepoConfig{}, "")
	if c.Harness != "claude-code" || c.Model != "" {
		t.Fatalf("kernel defaults: %+v", c)
	}
}

func TestLaneModelSurvivesRuns(t *testing.T) {
	caps := hooked
	caps.PickModel = true
	e := newEnv(t, caps, nil)
	id, _, err := Submit(e.sv.S, e.clk.Now(), Command{Task: "task", Repo: e.repo, Model: "mai-experimental-internal"})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	if got := e.ad.Launches()[0].Spec.Model; got != "mai-experimental-internal" {
		t.Fatalf("first model %q", got)
	}
	e.send(CmdPause, id, Command{})
	e.send(CmdResume, id, Command{})
	if got := e.ad.Launches()[1].Spec.Model; got != "mai-experimental-internal" {
		t.Fatalf("relaunch model %q", got)
	}
	e.send(CmdCancel, id, Command{})
	e.send(CmdRetry, id, Command{})
	if got := e.ad.Launches()[2].Spec.Model; got != "mai-experimental-internal" {
		t.Fatalf("retry model %q", got)
	}
	if err := ValidateHarnessModel("agy", "model"); err == nil {
		t.Fatal("agy accepted a model")
	}
}

func TestReviewDefaults(t *testing.T) {
	t.Setenv("AK_MODEL", "")
	t.Setenv("AK_COPILOT_MODEL", "copilot-default")
	t.Setenv("AK_REVIEW_HARNESS", "")
	t.Setenv("AK_REVIEW_MODEL", "")
	rc := devlane.RepoConfig{}
	check := func(h, m, wantH, wantM string) {
		t.Helper()
		gotH, gotM := resolveReview(h, m, rc, "copilot")
		if gotH != wantH || gotM != wantM {
			t.Fatalf("review = %q %q, want %q %q", gotH, gotM, wantH, wantM)
		}
	}
	check("", "", "copilot", "copilot-default")
	t.Setenv("AK_REVIEW_HARNESS", "claude-code")
	t.Setenv("AK_REVIEW_MODEL", "global-review")
	check("", "", "claude-code", "global-review")
	rc.ReviewHarness, rc.ReviewModel = "copilot", "repo-review"
	check("", "", "copilot", "repo-review")
	check("claude-code", "lane-review", "claude-code", "lane-review")
}

func TestReviewUsesLaneHarnessAndModel(t *testing.T) {
	caps := hooked
	caps.PickModel = true
	e := newEnv(t, caps, nil)
	id, _, err := Submit(e.sv.S, e.clk.Now(), Command{Task: "task", Repo: e.repo,
		Model: "worker-model", Review: ReviewOn, ReviewModel: "review-model", NoChecks: true})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	rv, rr := e.finish(id, e.launches(1), "a.txt")
	if rv.Harness != e.ad.Name() || rv.Model != "review-model" || rr.Spec.Model != "review-model" {
		t.Fatalf("review settings: %+v, spec model %q", rv, rr.Spec.Model)
	}
}
