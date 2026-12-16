package captain

import (
	"testing"

	"github.com/venkata91/agent-kernel/internal/skills"
	"github.com/venkata91/agent-kernel/internal/skills/skillstest"
)

func TestPinSkills(t *testing.T) {
	home, _, s := kernel(t)
	c := connect(t, &Service{S: s, Home: home})
	c.ok("pin_skills", nil, "skills: none pinned", "workers launch with no skills pack")
	url, sha := skillstest.Repo(t)
	c.ok("pin_skills", map[string]any{"tag": "good", "repo": url}, "skills: pinned good@"+sha[:7], url,
		"Lanes already launched keep the version they started with")
	c.ok("pin_skills", nil, "skills: good@"+sha[:7], url, skills.Dir(home, "good"))
	if out, isErr := c.call("pin_skills", map[string]any{"tag": "bare", "repo": url}); !isErr {
		t.Fatalf("pinned a tag with no pack: %s", out)
	}
	if p, _, _ := skills.Current(s.DB); p.Tag != "good" {
		t.Fatalf("pin %+v after a refused pin", p)
	}
}
