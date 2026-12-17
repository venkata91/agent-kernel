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
