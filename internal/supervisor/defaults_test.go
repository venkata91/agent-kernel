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
