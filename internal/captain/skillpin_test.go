package captain

import (
	"os"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/proc"
	"github.com/venkata91/agent-kernel/internal/skills"
	"github.com/venkata91/agent-kernel/internal/skills/skillstest"
	"github.com/venkata91/agent-kernel/internal/store"
)

func TestPinSkills(t *testing.T) {
	home, _, s := kernel(t)
	c := connect(t, &Service{S: s, Home: home})
	c.ok("pin_skills", nil, "skills: none pinned", "workers launch with no skills pack")
	url, sha := skillstest.Repo(t)
	c.ok("pin_skills", map[string]any{"tag": "good", "repo": url}, "skills: pinned good@"+sha[:7], url,
		"Lanes already launched keep the version they started with")
	c.ok("pin_skills", nil, "skills: good@"+sha[:7], url, skills.Dir(home, skills.Pin{Tag: "good", SHA: sha}))
	if out, isErr := c.call("pin_skills", map[string]any{"tag": "bare", "repo": url}); !isErr {
		t.Fatalf("pinned a tag with no pack: %s", out)
	}
	if p, _, _ := skills.Current(s.DB); p.Tag != "good" {
		t.Fatalf("pin %+v after a refused pin", p)
	}

	// A lane shows the version it launched with, not the pin.
	for _, l := range []store.Lane{
		{ID: "l1"},
		{ID: "l2", Pack: "dev", Skills: "good@" + sha},
		{ID: "l3", Pack: "report", Skills: "good@" + sha},
		{ID: "l4", Pack: "review", Skills: "good@" + sha},
	} {
		l.Title, l.State = "t", "running"
		if err := store.InsertLane(s.DB, &l); err != nil {
			t.Fatal(err)
		}
	}
	c.ok("show_lane", map[string]any{"lane": "l1"}, "skills: none\n")
	for _, id := range []string{"l2", "l3", "l4"} {
		c.ok("show_lane", map[string]any{"lane": id}, "skills: good@"+sha[:7]+"\n")
	}

	c.ok("pin_skills", map[string]any{"unpin": true}, "skills: unpinned good@"+sha[:7],
		"Lanes that launch from now on load no skills pack", "Lanes already launched keep the version they started with")
	if _, ok, _ := skills.Current(s.DB); ok {
		t.Fatal("still pinned")
	}
	c.ok("show_lane", map[string]any{"lane": "l2"}, "skills: good@"+sha[:7]+"\n")
	c.ok("pin_skills", map[string]any{"unpin": true}, "skills: none pinned, so there was nothing to unpin")
	if out, isErr := c.call("pin_skills", map[string]any{"unpin": true, "tag": "good"}); !isErr {
		t.Fatalf("unpin with a tag: %s", out)
	}
}

// A pin isn't set while a supervisor too old to load it runs: it would go on
// launching workers without the pack.
func TestPinSkillsOldLeader(t *testing.T) {
	home, _, s := kernel(t)
	c := connect(t, &Service{S: s, Home: home})
	if _, err := store.BumpEpoch(s.DB, store.Leader{PID: os.Getpid(), PIDStart: proc.StartTime(os.Getpid())}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`UPDATE leader SET skills_epoch = 0`); err != nil {
		t.Fatal(err)
	}
	url, sha := skillstest.Repo(t)
	if out, isErr := c.call("pin_skills", map[string]any{"tag": "good", "repo": url}); !isErr ||
		!strings.Contains(out, "older ak") || !strings.Contains(out, "restarting it with this ak") {
		t.Fatalf("%v %s", isErr, out)
	}
	if _, ok, _ := skills.Current(s.DB); ok {
		t.Fatal("pinned against an old supervisor")
	}
	if _, err := s.DB.Exec(`UPDATE leader SET skills_epoch = epoch`); err != nil {
		t.Fatal(err)
	}
	c.ok("pin_skills", map[string]any{"tag": "good", "repo": url}, "skills: pinned good@"+sha[:7])
}

func TestPinReviewerSkillsDevOnlyLeader(t *testing.T) {
	home, _, s := kernel(t)
	c := connect(t, &Service{S: s, Home: home})
	if _, err := store.BumpEpoch(s.DB, store.Leader{PID: os.Getpid(), PIDStart: proc.StartTime(os.Getpid())}); err != nil {
		t.Fatal(err)
	}
	// A dev-only supervisor advances the original capability, but no newer ones.
	if _, err := s.DB.Exec(`UPDATE leader SET epoch = epoch + 1, skills_epoch = epoch + 1`); err != nil {
		t.Fatal(err)
	}
	url, _ := skillstest.ReviewerRepo(t)
	c.ok("pin_skills", map[string]any{"tag": "good", "repo": url}, "skills: pinned good@")
	first, _, err := skills.Current(s.DB)
	if err != nil {
		t.Fatal(err)
	}
	out, isErr := c.call("pin_skills", map[string]any{"tag": "reviewer", "repo": url})
	if !isErr || !strings.Contains(out, "reviewer") || !strings.Contains(out, "restarting") {
		t.Fatalf("dev-only leader accepted reviewer pin: %v %s", isErr, out)
	}
	if got, _, _ := skills.Current(s.DB); got != first {
		t.Fatalf("refused pin changed from %+v to %+v", first, got)
	}
}
