package supervisor

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

func TestSubmitUsesSupervisorDefaults(t *testing.T) {
	t.Setenv("AK_MODEL", "supervisor-worker")
	t.Setenv("AK_REASONING_EFFORT", "low")
	t.Setenv("AK_REVIEW_HARNESS", "screeny")
	t.Setenv("AK_REVIEW_MODEL", "supervisor-review")
	t.Setenv("AK_REVIEW_REASONING_EFFORT", "high")
	e, sc := newScreenEnv(t, nil)
	e.ad.Capability.PickModel, e.ad.Capability.PickReasoningEffort = true, true
	sc.Capability = e.ad.Capability
	t.Setenv("AK_HARNESS", "agy")
	t.Setenv("AK_MODEL", "frontend-worker")
	t.Setenv("AK_REASONING_EFFORT", "frontend-effort")
	t.Setenv("AK_REVIEW_HARNESS", "frontend-unknown")
	t.Setenv("AK_REVIEW_MODEL", "frontend-review")
	t.Setenv("AK_REVIEW_REASONING_EFFORT", "frontend-review-effort")
	id, ev, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "task", Repo: e.repo, Review: ReviewOn, NoChecks: true})
	if err != nil {
		t.Fatal(err)
	}
	queued, err := store.GetEvent(e.sv.S.DB, ev)
	if err != nil {
		t.Fatal(err)
	}
	var cmd Command
	if err := json.Unmarshal(queued.Payload, &cmd); err != nil {
		t.Fatal(err)
	}
	if cmd.Harness != "" || cmd.Model != "" || cmd.ReasoningEffort != "" ||
		cmd.ReviewHarness != "" || cmd.ReviewModel != "" || cmd.ReviewReasoningEffort != "" {
		t.Fatalf("submit queued environment defaults: %+v", cmd)
	}
	e.tick()
	r := e.launches(1)
	if r.Spec.Model != "supervisor-worker" || r.Spec.ReasoningEffort != "low" ||
		e.lane(id).Harness != e.ad.Name() {
		t.Fatalf("worker used frontend defaults: %+v", r.Spec)
	}
	e.commit(r, "change.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete, Note: "done"})
	e.tick()
	e.tick()
	reviews := sc.Launches()
	if len(reviews) != 1 || reviews[0].Spec.Model != "supervisor-review" || reviews[0].Spec.ReasoningEffort != "high" {
		t.Fatalf("review used frontend defaults: %+v", reviews)
	}
}

func TestSubmitRejectsResolvedReviewHarness(t *testing.T) {
	for _, source := range []string{"repo", "environment"} {
		t.Run(source, func(t *testing.T) {
			if source == "environment" {
				t.Setenv("AK_REVIEW_HARNESS", "unconfigured")
			}
			e := newEnv(t, hooked, nil)
			if source == "repo" {
				e.repoChecks(devlane.RepoConfig{ReviewHarness: "unconfigured"})
			}
			t.Setenv("AK_REVIEW_HARNESS", e.ad.Name())
			c := Command{Task: "task", Repo: e.repo, Review: ReviewOn}
			if _, _, err := Submit(e.sv.S, e.clk.Now(), "", c); err == nil || !strings.Contains(err.Error(), "unconfigured") {
				t.Errorf("submit accepted %s review harness: %v", source, err)
			}
			if _, err := e.sv.submit(&store.Event{LaneID: "lrejected"}, c); err == nil ||
				!strings.Contains(err.Error(), "unconfigured") {
				t.Errorf("supervisor accepted %s review harness: %v", source, err)
			}
			events, err := store.ListEvents(e.sv.S.DB, "", "", 10)
			if err != nil || len(events) != 0 || len(e.ad.Launches()) != 0 {
				t.Fatalf("invalid review queued work: %+v, %v", events, err)
			}
		})
	}
}

func TestSubmitSkipsUnusedReviewHarness(t *testing.T) {
	for _, source := range []string{"repo", "environment"} {
		for _, tt := range []struct {
			name, kind, review, harness string
			repoReview, refused         bool
		}{
			{name: "default off"},
			{name: "lane off", repoReview: true, review: ReviewOff},
			{name: "report", kind: "report", repoReview: true},
			{name: "lane on", review: ReviewOn, refused: true},
			{name: "repo on", repoReview: true, refused: true},
			{name: "explicit unused", review: ReviewOff, harness: "unconfigured", refused: true},
			{name: "explicit configured", review: ReviewOff, harness: "stub"},
		} {
			t.Run(source+"/"+tt.name, func(t *testing.T) {
				if source == "environment" {
					t.Setenv("AK_REVIEW_HARNESS", "unconfigured")
				}
				e := newEnv(t, hooked, nil)
				rc := devlane.RepoConfig{Review: tt.repoReview}
				if source == "repo" {
					rc.ReviewHarness = "unconfigured"
				}
				e.repoChecks(rc)
				c := Command{Task: "task", Repo: e.repo, Kind: tt.kind, Review: tt.review, ReviewHarness: tt.harness}
				_, _, frontErr := Submit(e.sv.S, e.clk.Now(), "", c)
				_, supervisorErr := e.sv.submit(&store.Event{LaneID: "lprobe"}, c)
				for seam, err := range map[string]error{"submit": frontErr, "supervisor": supervisorErr} {
					if tt.refused {
						if err == nil || !strings.Contains(err.Error(), "unconfigured") {
							t.Errorf("%s accepted missing active or explicit reviewer: %v", seam, err)
						}
					} else if err != nil {
						t.Errorf("%s refused an unused inherited reviewer: %v", seam, err)
					}
				}
			})
		}
	}
}

func TestOldSupervisorAcceptsImplicitHarness(t *testing.T) {
	for _, source := range []string{"implicit", "lane", "repo"} {
		t.Run(source, func(t *testing.T) {
			e := newEnv(t, hooked, nil)
			for _, key := range []string{store.HarnessesMeta, store.LaunchDefaultsMeta, store.ModelsMeta, store.EffortMeta} {
				if err := store.ClearMeta(e.sv.S.DB, key); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("AK_HARNESS", "copilot")
			t.Setenv("AK_MODEL", "frontend-model")
			t.Setenv("AK_REASONING_EFFORT", "high")
			c := Command{Task: "task", Repo: e.repo}
			if source == "lane" {
				c.Harness = e.ad.Name()
			} else if source == "repo" {
				e.repoChecks(devlane.RepoConfig{Harness: e.ad.Name()})
			}
			_, _, err := Submit(e.sv.S, e.clk.Now(), "", c)
			if source == "implicit" {
				if err != nil {
					t.Fatalf("implicit default refused by older supervisor: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "older ak") {
				t.Fatalf("explicit %s harness accepted by older supervisor: %v", source, err)
			}
		})
	}
}

func TestOldSupervisorRefusesRepoReviewerDefaults(t *testing.T) {
	for _, setting := range []string{"harness", "model", "effort"} {
		t.Run(setting, func(t *testing.T) {
			e := newEnv(t, hooked, nil)
			rc := devlane.RepoConfig{}
			key := store.ModelsMeta
			switch setting {
			case "harness":
				rc.ReviewHarness = e.ad.Name()
			case "model":
				rc.ReviewModel = "repo-reviewer"
			case "effort":
				rc.ReviewReasoningEffort, key = "high", store.EffortMeta
			}
			e.repoChecks(rc)
			if err := store.ClearMeta(e.sv.S.DB, key); err != nil {
				t.Fatal(err)
			}
			if _, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "task", Repo: e.repo}); err == nil ||
				!strings.Contains(err.Error(), "older ak") {
				t.Fatalf("older supervisor accepted repo review %s: %v", setting, err)
			}
		})
	}
}

func TestSubmissionDefaultsIgnoreStaleEpoch(t *testing.T) {
	t.Setenv("AK_MODEL", "old-model")
	e := newEnv(t, hooked, nil)
	d := e.sv.defaults
	d.Epoch--
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetMeta(e.sv.S.DB, store.LaunchDefaultsMeta, string(b)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AK_MODEL", "frontend-model")
	got, err := submissionDefaults(e.sv.S.DB)
	if err != nil || got.Harness != e.ad.Name() || got.defaultModel(got.Harness) != "" {
		t.Fatalf("stale epoch imported defaults: %+v, %v", got, err)
	}
	if _, err := e.sv.S.DB.Exec("UPDATE leader SET pid = -1"); err != nil {
		t.Fatal(err)
	}
	got, err = submissionDefaults(e.sv.S.DB)
	if err != nil || got.defaultModel(got.Harness) != "frontend-model" {
		t.Fatalf("dead supervisor retained old defaults: %+v, %v", got, err)
	}
}

func TestLaunchDefaults(t *testing.T) {
	t.Setenv("AK_HARNESS", "copilot")
	t.Setenv("AK_MODEL", "global")
	t.Setenv("AK_CLAUDE_MODEL", "")
	t.Setenv("AK_COPILOT_MODEL", "mai-experimental-internal")
	t.Setenv("AK_REVIEW_HARNESS", "")
	t.Setenv("AK_REVIEW_MODEL", "")
	c := Command{}
	environmentDefaults("").resolveLaunch(&c, devlane.RepoConfig{})
	if c.Harness != "copilot" || c.Model != "mai-experimental-internal" {
		t.Fatalf("global defaults: %+v", c)
	}
	t.Setenv("AK_COPILOT_MODEL", "")
	c = Command{}
	environmentDefaults("").resolveLaunch(&c, devlane.RepoConfig{})
	if c.Model != "global" {
		t.Fatalf("AK_MODEL fallback: %+v", c)
	}
	c = Command{}
	environmentDefaults("claude-code").resolveLaunch(&c, devlane.RepoConfig{})
	if c.Harness != "claude-code" {
		t.Fatalf("supervisor override lost to AK_HARNESS: %+v", c)
	}

	c = Command{}
	environmentDefaults("").resolveLaunch(&c, devlane.RepoConfig{Harness: "claude-code", Model: "repo"})
	if c.Harness != "claude-code" || c.Model != "repo" {
		t.Fatalf("repo defaults: %+v", c)
	}
	c = Command{Harness: "copilot", Model: "lane"}
	environmentDefaults("").resolveLaunch(&c, devlane.RepoConfig{Harness: "claude-code", Model: "repo"})
	if c.Harness != "copilot" || c.Model != "lane" {
		t.Fatalf("lane defaults: %+v", c)
	}
	t.Setenv("AK_HARNESS", "")
	t.Setenv("AK_MODEL", "")
	c = Command{}
	environmentDefaults("").resolveLaunch(&c, devlane.RepoConfig{})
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
			environmentDefaults("").resolveLaunch(&tt.cmd, tt.repo)
			if tt.cmd.ReasoningEffort != tt.want {
				t.Fatalf("effort %q, want %q", tt.cmd.ReasoningEffort, tt.want)
			}
		})
	}
	t.Setenv("AK_COPILOT_REASONING_EFFORT", "")
	c := Command{Harness: "copilot"}
	environmentDefaults("").resolveLaunch(&c, devlane.RepoConfig{})
	if c.ReasoningEffort != "medium" {
		t.Fatalf("global effort %q", c.ReasoningEffort)
	}
	t.Setenv("AK_REASONING_EFFORT", "")
	c = Command{Harness: "copilot"}
	environmentDefaults("").resolveLaunch(&c, devlane.RepoConfig{})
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
		gotH, gotM := environmentDefaults("").resolveReview(h, m, rc, "copilot")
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
	if got := environmentDefaults("").resolveReviewEffort("", devlane.RepoConfig{}, "copilot"); got != "medium" {
		t.Fatalf("harness effort %q", got)
	}
	t.Setenv("AK_COPILOT_REASONING_EFFORT", "")
	if got := environmentDefaults("").resolveReviewEffort("", devlane.RepoConfig{}, "copilot"); got != "low" {
		t.Fatalf("global effort %q", got)
	}
	t.Setenv("AK_REVIEW_REASONING_EFFORT", "high")
	rc := devlane.RepoConfig{}
	if got := environmentDefaults("").resolveReviewEffort("", rc, "copilot"); got != "high" {
		t.Fatalf("review env effort %q", got)
	}
	rc.ReviewReasoningEffort = "xhigh"
	if got := environmentDefaults("").resolveReviewEffort("", rc, "copilot"); got != "xhigh" {
		t.Fatalf("repo effort %q", got)
	}
	if got := environmentDefaults("").resolveReviewEffort("none", rc, "copilot"); got != "none" {
		t.Fatalf("lane effort %q", got)
	}
	if got := environmentDefaults("").resolveReviewEffort("", rc, "agy"); got != "" {
		t.Fatalf("agy inherited effort %q", got)
	}
}

func TestSubmitRejectsAgyReasoningEffort(t *testing.T) {
	t.Setenv("AK_REVIEW_HARNESS", "agy")
	e := newEnv(t, hooked, nil)
	for _, c := range []Command{
		{Harness: "agy", ReasoningEffort: "high"},
		{ReviewHarness: "agy", ReviewReasoningEffort: "high"},
		{ReviewReasoningEffort: "high"},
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
	t.Setenv("AK_REVIEW_HARNESS", "agy")
	e := newEnv(t, hooked, nil)
	for _, c := range []Command{
		{Harness: "agy", Model: "mai-experimental-internal"},
		{ReviewHarness: "agy", ReviewModel: "review-model"},
		{ReviewModel: "review-model"},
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
	caps.PickReasoningEffort = true
	e := newEnv(t, caps, nil)
	e.repoChecks(devlane.RepoConfig{Harness: e.ad.Name(), Model: "repo-model", ReasoningEffort: "high"})
	id := e.submit("task")
	e.tick()
	l := e.lane(id)
	if l.Harness != e.ad.Name() || l.Model != "repo-model" || e.launches(1).Spec.Model != "repo-model" ||
		l.ReasoningEffort != "high" || e.launches(1).Spec.ReasoningEffort != "high" {
		t.Fatalf("lane %+v", l)
	}
	e.repoChecks(devlane.RepoConfig{Model: "changed", ReasoningEffort: "low"})
	e.send(CmdPause, id, Command{})
	e.send(CmdResume, id, Command{})
	if e.launches(2).Spec.Model != "repo-model" || e.launches(2).Spec.ReasoningEffort != "high" {
		t.Fatal("repo change replaced the lane model or reasoning effort")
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
	e.repoChecks(devlane.RepoConfig{ReviewReasoningEffort: "high"})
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

func TestClearReviewerOverrides(t *testing.T) {
	for _, tt := range []struct {
		name, change, harness, model, effort string
	}{
		{"harness", `{"review_harness_set":true}`, "", "lane-reviewer", "high"},
		{"model", `{"review_model_set":true}`, "stub", "", "high"},
		{"effort", `{"review_reasoning_effort_set":true}`, "stub", "lane-reviewer", ""},
		{"all", `{"review_harness_set":true,"review_model_set":true,"review_reasoning_effort_set":true}`, "", "", ""},
		{"omitted", `{"review":"on"}`, "stub", "lane-reviewer", "high"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			caps := hooked
			caps.PickModel, caps.PickReasoningEffort = true, true
			e := newEnv(t, caps, nil)
			e.repoChecks(devlane.RepoConfig{ReviewHarness: "stub", ReviewModel: "repo-reviewer", ReviewReasoningEffort: "low"})
			id, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "task", Repo: e.repo, NoChecks: true, Review: ReviewOn,
				ReviewHarness: "stub", ReviewModel: "lane-reviewer", ReviewReasoningEffort: "high"})
			if err != nil {
				t.Fatal(err)
			}
			e.tick()
			old, _ := e.finish(id, e.launches(1), "change.txt")
			var change Command
			if err := json.Unmarshal([]byte(tt.change), &change); err != nil {
				t.Fatal(err)
			}
			e.send(CmdSetChecks, id, change)
			e.tick()
			l := e.lane(id)
			if l.ReviewHarness != tt.harness || l.ReviewModel != tt.model || l.ReviewReasoningEffort != tt.effort {
				t.Fatalf("review overrides after %s: %+v", tt.change, l)
			}
			if tt.name == "omitted" {
				if l.ReviewLane != old.ID || len(e.ad.Launches()) != 2 {
					t.Fatal("omitted reviewer settings restarted the review")
				}
				return
			}
			e.want(old.ID, "closed")
			r := e.launches(3)
			if l.ReviewLane == old.ID || r.Spec.Model != firstOf(tt.model, "repo-reviewer") ||
				r.Spec.ReasoningEffort != firstOf(tt.effort, "low") {
				t.Fatalf("cleared overrides not replaced by repo defaults: %+v", r.Spec)
			}
		})
	}
}

func TestOldSupervisorRefusesClearingReviewerOverrides(t *testing.T) {
	e := newEnv(t, hooked, nil)
	if err := store.ClearMeta(e.sv.S.DB, store.ReviewOverridesMeta); err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{
		`{"review_harness_set":true}`, `{"review_model_set":true}`, `{"review_reasoning_effort_set":true}`,
	} {
		var cmd Command
		if err := json.Unmarshal([]byte(change), &cmd); err != nil {
			t.Fatal(err)
		}
		if _, err := Send(e.sv.S, e.clk.Now(), CmdSetChecks, "l1", cmd); err == nil ||
			!strings.Contains(err.Error(), "older ak") {
			t.Errorf("older supervisor accepted clearing: %s, %v", change, err)
		}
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
