package supervisor

import (
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

func TestLaunchDefaults(t *testing.T) {
	t.Setenv("AK_HARNESS", "copilot")
	t.Setenv("AK_MODEL", "global")
	t.Setenv("AK_CLAUDE_MODEL", "")
	t.Setenv("AK_COPILOT_MODEL", "mai-experimental-internal")
	t.Setenv("AK_REVIEW_HARNESS", "")
	t.Setenv("AK_REVIEW_MODEL", "")
	c := Command{}
	resolveLaunch(&c, devlane.RepoConfig{}, "")
	if c.Harness != "copilot" || c.Model != "mai-experimental-internal" {
		t.Fatalf("global defaults: %+v", c)
	}
	t.Setenv("AK_COPILOT_MODEL", "")
	c = Command{}
	resolveLaunch(&c, devlane.RepoConfig{}, "")
	if c.Model != "global" {
		t.Fatalf("AK_MODEL fallback: %+v", c)
	}
	c = Command{}
	resolveLaunch(&c, devlane.RepoConfig{}, "claude-code")
	if c.Harness != "claude-code" {
		t.Fatalf("supervisor override lost to AK_HARNESS: %+v", c)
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

func TestReasoningEffortDefaults(t *testing.T) {
	t.Setenv("AK_REASONING_EFFORT", "medium")
	t.Setenv("AK_COPILOT_REASONING_EFFORT", "high")
	t.Setenv("AK_CLAUDE_REASONING_EFFORT", "low")
	for _, tt := range []struct {
		name string
		cmd  Command
		repo devlane.RepoConfig
		want string
	}{
		{"harness", Command{Harness: "copilot"}, devlane.RepoConfig{}, "high"},
		{"claude", Command{Harness: "claude-code"}, devlane.RepoConfig{}, "low"},
		{"repo", Command{Harness: "copilot"}, devlane.RepoConfig{ReasoningEffort: "xhigh"}, "xhigh"},
		{"lane", Command{Harness: "copilot", ReasoningEffort: "max"}, devlane.RepoConfig{ReasoningEffort: "low"}, "max"},
		{"agy", Command{Harness: "agy"}, devlane.RepoConfig{ReasoningEffort: "high"}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resolveLaunch(&tt.cmd, tt.repo, "")
			if tt.cmd.ReasoningEffort != tt.want {
				t.Fatalf("effort %q, want %q", tt.cmd.ReasoningEffort, tt.want)
			}
		})
	}
	t.Setenv("AK_COPILOT_REASONING_EFFORT", "")
	c := Command{Harness: "copilot"}
	resolveLaunch(&c, devlane.RepoConfig{}, "")
	if c.ReasoningEffort != "medium" {
		t.Fatalf("global effort %q", c.ReasoningEffort)
	}
	t.Setenv("AK_REASONING_EFFORT", "")
	c = Command{Harness: "copilot"}
	resolveLaunch(&c, devlane.RepoConfig{}, "")
	if c.ReasoningEffort != "" {
		t.Fatalf("kernel effort %q", c.ReasoningEffort)
	}
}

func TestLaneModelSurvivesRuns(t *testing.T) {
	caps := hooked
	caps.PickModel = true
	caps.PickReasoningEffort = true
	e := newEnv(t, caps, nil)
	id, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "task", Repo: e.repo, Model: "mai-experimental-internal", ReasoningEffort: "high"})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	if got := e.ad.Launches()[0].Spec.Model; got != "mai-experimental-internal" {
		t.Fatalf("first model %q", got)
	}
	e.send(CmdPause, id, Command{})
	e.reopen()
	t.Setenv("AK_REASONING_EFFORT", "low")
	e.send(CmdResume, id, Command{})
	if got := e.ad.Launches()[1].Spec.Model; got != "mai-experimental-internal" {
		t.Fatalf("relaunch model %q", got)
	}
	e.send(CmdCancel, id, Command{})
	e.send(CmdRetry, id, Command{})
	if got := e.ad.Launches()[2].Spec.Model; got != "mai-experimental-internal" {
		t.Fatalf("retry model %q", got)
	}
	for _, r := range e.ad.Launches() {
		if r.Spec.ReasoningEffort != "high" {
			t.Fatalf("lost effort: %+v", r.Spec)
		}
	}
	if e.lane(id).ReasoningEffort != "high" {
		t.Fatal("effort not stored on lane")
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
	t.Setenv("AK_REVIEW_HARNESS", "")
	t.Setenv("AK_REVIEW_MODEL", "")
	t.Setenv("AK_COPILOT_MODEL", "")
	t.Setenv("AK_MODEL", "global-model")
	rc = devlane.RepoConfig{}
	check("", "", "copilot", "global-model")
	t.Setenv("AK_MODEL", "")
	check("", "", "copilot", "")
}

func TestReviewUsesLaneHarnessAndModel(t *testing.T) {
	caps := hooked
	caps.PickModel = true
	caps.PickReasoningEffort = true
	e := newEnv(t, caps, nil)
	id, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "task", Repo: e.repo,
		Model: "worker-model", ReasoningEffort: "low", Review: ReviewOn, ReviewModel: "review-model",
		ReviewReasoningEffort: "max", NoChecks: true})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	rv, rr := e.finish(id, e.launches(1), "a.txt")
	if rv.Harness != e.ad.Name() || rv.Model != "review-model" || rr.Spec.Model != "review-model" {
		t.Fatalf("review settings: %+v, spec model %q", rv, rr.Spec.Model)
	}
	if rv.ReasoningEffort != "max" || rr.Spec.ReasoningEffort != "max" {
		t.Fatalf("review effort: lane %q, spec %q", rv.ReasoningEffort, rr.Spec.ReasoningEffort)
	}
}

func TestReviewReasoningEffortDefaults(t *testing.T) {
	t.Setenv("AK_REASONING_EFFORT", "low")
	t.Setenv("AK_COPILOT_REASONING_EFFORT", "medium")
	t.Setenv("AK_REVIEW_REASONING_EFFORT", "")
	if got := resolveReviewEffort("", devlane.RepoConfig{}, "copilot"); got != "medium" {
		t.Fatalf("harness effort %q", got)
	}
	t.Setenv("AK_COPILOT_REASONING_EFFORT", "")
	if got := resolveReviewEffort("", devlane.RepoConfig{}, "copilot"); got != "low" {
		t.Fatalf("global effort %q", got)
	}
	t.Setenv("AK_REVIEW_REASONING_EFFORT", "high")
	rc := devlane.RepoConfig{}
	if got := resolveReviewEffort("", rc, "copilot"); got != "high" {
		t.Fatalf("review env effort %q", got)
	}
	rc.ReviewReasoningEffort = "xhigh"
	if got := resolveReviewEffort("", rc, "copilot"); got != "xhigh" {
		t.Fatalf("repo effort %q", got)
	}
	if got := resolveReviewEffort("none", rc, "copilot"); got != "none" {
		t.Fatalf("lane effort %q", got)
	}
	if got := resolveReviewEffort("", rc, "agy"); got != "" {
		t.Fatalf("agy inherited effort %q", got)
	}
}

func TestSubmitRejectsAgyReasoningEffort(t *testing.T) {
	e := newEnv(t, hooked, nil)
	for _, c := range []Command{
		{Harness: "agy", ReasoningEffort: "high"},
		{ReviewHarness: "agy", ReviewReasoningEffort: "high"},
	} {
		c.Repo, c.Task = e.repo, "task"
		if _, _, err := Submit(e.sv.S, e.clk.Now(), "", c); err == nil || !strings.Contains(err.Error(), "can't pick reasoning effort") {
			t.Fatalf("explicit agy effort: %+v, err %v", c, err)
		}
	}
}

func TestSubmitRejectsAgyModel(t *testing.T) {
	t.Setenv("AK_MODEL", "global-model")
	t.Setenv("AK_REVIEW_MODEL", "global-review-model")
	e := newEnv(t, hooked, nil)
	for _, c := range []Command{
		{Harness: "agy", Model: "mai-experimental-internal"},
		{ReviewHarness: "agy", ReviewModel: "review-model"},
	} {
		c.Repo, c.Task = e.repo, "task"
		if _, _, err := Submit(e.sv.S, e.clk.Now(), "", c); err == nil || !strings.Contains(err.Error(), "can't pick a model") {
			t.Fatalf("expected explicit agy model refusal for %+v, got %v", c, err)
		}
	}
	events, err := store.ListEvents(e.sv.S.DB, "", "", 10)
	if err != nil || len(events) != 0 {
		t.Fatalf("refusal queued work: %+v %v", events, err)
	}
}

func TestRepoLaunchDefaultsPersist(t *testing.T) {
	caps := hooked
	caps.PickModel = true
	e := newEnv(t, caps, nil)
	e.repoChecks(devlane.RepoConfig{Harness: e.ad.Name(), Model: "repo-model"})
	id := e.submit("task")
	e.tick()
	l := e.lane(id)
	if l.Harness != e.ad.Name() || l.Model != "repo-model" || e.launches(1).Spec.Model != "repo-model" {
		t.Fatalf("lane %+v", l)
	}
	e.repoChecks(devlane.RepoConfig{Model: "changed"})
	e.send(CmdPause, id, Command{})
	e.send(CmdResume, id, Command{})
	if e.launches(2).Spec.Model != "repo-model" {
		t.Fatal("repo change replaced the lane model")
	}
}

func TestReviewDifferentHarness(t *testing.T) {
	e, sc := newScreenEnv(t, nil)
	sc.Capability = hooked
	sc.Capability.PickModel = true
	id, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "task", Repo: e.repo,
		NoChecks: true, Review: ReviewOn, ReviewHarness: "screeny", ReviewModel: "different-model"})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	r := e.launches(1)
	e.commit(r, "change.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete, Note: "private worker reasoning"})
	e.tick()
	e.tick()
	reviews := sc.Launches()
	if len(reviews) != 1 || reviews[0].Spec.Model != "different-model" {
		t.Fatalf("review launches %+v", reviews)
	}
	if e.lane(id).ReviewLane != reviews[0].Spec.LaneID {
		t.Fatal("review lane was not recorded on its worker lane")
	}
	if len(e.ad.Launches()) != 1 || strings.Contains(reviews[0].Spec.Prompt, "private worker reasoning") {
		t.Fatal("review used the worker harness or leaked its report")
	}
}

func TestOldSupervisorRefusesModels(t *testing.T) {
	e := newEnv(t, hooked, nil)
	if err := store.ClearMeta(e.sv.S.DB, store.ModelsMeta); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "task", Repo: e.repo, Model: "model"}); err == nil ||
		!strings.Contains(err.Error(), "older ak") {
		t.Fatalf("old supervisor accepted model: %v", err)
	}
}

func TestOldSupervisorRefusesReasoningEffort(t *testing.T) {
	e := newEnv(t, hooked, nil)
	if err := store.ClearMeta(e.sv.S.DB, store.EffortMeta); err != nil {
		t.Fatal(err)
	}
	for _, c := range []Command{
		{ReasoningEffort: "high"},
		{ReviewReasoningEffort: "max"},
	} {
		c.Repo, c.Task = e.repo, "task"
		if _, _, err := Submit(e.sv.S, e.clk.Now(), "", c); err == nil || !strings.Contains(err.Error(), "older ak") {
			t.Fatalf("older supervisor accepted effort: %v", err)
		}
	}
	t.Setenv("AK_REVIEW_REASONING_EFFORT", "high")
	if _, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Repo: e.repo, Task: "task"}); err == nil ||
		!strings.Contains(err.Error(), "older ak") {
		t.Fatalf("older supervisor accepted default reviewer effort: %v", err)
	}
	if _, err := Send(e.sv.S, e.clk.Now(), CmdSetChecks, "l1", Command{ReviewReasoningEffort: "high"}); err == nil ||
		!strings.Contains(err.Error(), "older ak") {
		t.Fatalf("older supervisor accepted changed reviewer effort: %v", err)
	}
}

func TestLeaderHarnessIgnoresDeadSupervisor(t *testing.T) {
	e := newEnv(t, hooked, nil)
	if h, err := LeaderHarness(e.sv.S.DB); err != nil || h != e.ad.Name() {
		t.Fatalf("live default %q %v", h, err)
	}
	if _, err := e.sv.S.DB.Exec("UPDATE leader SET pid = -1"); err != nil {
		t.Fatal(err)
	}
	if h, err := LeaderHarness(e.sv.S.DB); err != nil || h != "" {
		t.Fatalf("dead supervisor's default retained: %q %v", h, err)
	}
}

func TestSetReviewerModelRestartsReview(t *testing.T) {
	caps := hooked
	caps.PickModel = true
	caps.PickReasoningEffort = true
	e := newEnv(t, caps, nil)
	id := e.submitReviewed("task")
	e.tick()
	old, _ := e.finish(id, e.launches(1), "change.txt")
	e.send(CmdSetChecks, id, Command{ReviewModel: "new-reviewer", ReviewReasoningEffort: "high"})
	e.tick()
	e.want(old.ID, "closed")
	r := e.launches(3)
	l := e.lane(id)
	if l.ReviewLane == old.ID || l.ReviewModel != "new-reviewer" ||
		r.Spec.LaneID != l.ReviewLane || r.Spec.Model != "new-reviewer" ||
		l.ReviewReasoningEffort != "high" || r.Spec.ReasoningEffort != "high" {
		t.Fatalf("review setting was not applied: lane %+v, spec %+v", l, r.Spec)
	}
}

func TestSetReviewerEffortRestartsReview(t *testing.T) {
	caps := hooked
	caps.PickReasoningEffort = true
	e := newEnv(t, caps, nil)
	id := e.submitReviewed("task")
	e.tick()
	old, _ := e.finish(id, e.launches(1), "change.txt")
	e.send(CmdSetChecks, id, Command{ReviewReasoningEffort: "xhigh"})
	e.tick()
	e.want(old.ID, "closed")
	r := e.launches(3)
	if e.lane(id).ReviewReasoningEffort != "xhigh" || r.Spec.ReasoningEffort != "xhigh" {
		t.Fatal("reviewer effort-only change was lost")
	}
}

func TestAgyIgnoresModelDefaults(t *testing.T) {
	for _, tt := range []struct {
		name        string
		model       string
		reviewModel string
		repo        devlane.RepoConfig
		cmd         Command
		workerModel string
	}{
		{name: "worker global review off", model: "gpt-x", reviewModel: "global-review",
			cmd: Command{Harness: "agy", Review: ReviewOff}},
		{name: "worker repo", repo: devlane.RepoConfig{Harness: "stub", Model: "repo-worker", ReviewModel: "repo-review"},
			cmd: Command{Harness: "agy", Review: ReviewOn}},
		{name: "review global", model: "global-worker", reviewModel: "global-review",
			cmd: Command{ReviewHarness: "agy", Review: ReviewOn}, workerModel: "global-worker"},
		{name: "review repo", repo: devlane.RepoConfig{Model: "repo-worker", ReviewHarness: "agy", ReviewModel: "repo-review"},
			cmd: Command{Review: ReviewOn}, workerModel: "repo-worker"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AK_MODEL", tt.model)
			t.Setenv("AK_REVIEW_MODEL", tt.reviewModel)
			t.Setenv("AK_REASONING_EFFORT", "high")
			t.Setenv("AK_REVIEW_REASONING_EFFORT", "max")
			t.Setenv("AK_REVIEW_HARNESS", "")
			e, agy := newScreenEnv(t, func(c *Config) {
				c.Harnesses[0].(*screenStub).name = "agy"
			})
			e.ad.Capability.PickModel = true
			e.ad.Capability.PickReasoningEffort = true
			agy.Capability = hooked
			tt.repo.ReasoningEffort, tt.repo.ReviewReasoningEffort = "medium", "xhigh"
			e.repoChecks(tt.repo)
			c := tt.cmd
			c.Task, c.Repo, c.NoChecks = "task", e.repo, true
			id, _, err := Submit(e.sv.S, e.clk.Now(), "", c)
			if err != nil {
				t.Fatal(err)
			}
			e.tick()
			workerRuns := e.ad.Launches()
			if c.Harness == "agy" {
				workerRuns = agy.Launches()
			}
			if len(workerRuns) != 1 {
				t.Fatalf("worker launches %+v", workerRuns)
			}
			r := workerRuns[0]
			if r.Spec.Model != tt.workerModel || e.lane(id).Model != tt.workerModel {
				t.Fatalf("worker model: lane %q, spec %q, want %q", e.lane(id).Model, r.Spec.Model, tt.workerModel)
			}
			if c.Harness == "agy" && (r.Spec.ReasoningEffort != "" || e.lane(id).ReasoningEffort != "") {
				t.Fatal("agy worker inherited reasoning effort")
			}
			if c.Review == ReviewOff {
				return
			}
			e.commit(r, "change.txt")
			e.declare(r, worker.Declaration{Kind: worker.Complete, Note: "done"})
			e.tick()
			e.tick()
			reviews := agy.Launches()
			want := 1
			if c.Harness == "agy" {
				want++
			}
			if len(reviews) != want {
				t.Fatalf("agy launches %+v", reviews)
			}
			rv := e.lane(e.lane(id).ReviewLane)
			if rv.Harness != "agy" || rv.Model != "" || reviews[want-1].Spec.Model != "" ||
				rv.ReasoningEffort != "" || reviews[want-1].Spec.ReasoningEffort != "" {
				t.Fatalf("agy review inherited a model: lane %+v, spec model %q", rv, reviews[want-1].Spec.Model)
			}
		})
	}
}
