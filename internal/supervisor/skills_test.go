package supervisor

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/skills"
	"github.com/venkata91/agent-kernel/internal/skills/skillstest"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

var skilled = adapter.Caps{HookLiveness: true, CanResume: true, LoadSkills: true}

// A lane takes the pin at its first launch and keeps it: a later pin changes
// only new lanes, and a missing clone is cloned again.
func TestLaneKeepsItsSkills(t *testing.T) {
	e := newEnv(t, skilled, nil)
	url, sha := skillstest.Repo(t)
	p, err := skills.PinTag(e.sv.S.DB, e.cfg.Home, url, "good")
	if err != nil {
		t.Fatal(err)
	}
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	if l := e.lane(id); l.Skills != "good@"+sha || r1.Spec.Skills != skills.PluginDir(e.cfg.Home, "good") {
		t.Fatalf("lane skills %q, spec %q", l.Skills, r1.Spec.Skills)
	}

	// A new pin, and the lane's clone gone.
	b, _ := json.Marshal(skills.Pin{Repo: url, Tag: "later", SHA: strings.Repeat("1", 40)})
	store.SetMeta(e.sv.S.DB, skills.MetaKey, string(b))
	os.RemoveAll(skills.Dir(e.cfg.Home, "good"))
	e.declare(r1, worker.Declaration{Kind: worker.Fail, Note: "broke"})
	e.tick()
	e.send(CmdRetry, id, Command{})
	r2 := e.launches(2)
	if l := e.lane(id); l.Skills != p.Version() || r2.Spec.Skills != r1.Spec.Skills {
		t.Fatalf("after a re-pin: lane skills %q, spec %q", l.Skills, r2.Spec.Skills)
	}
	if _, err := os.Stat(skills.PluginDir(e.cfg.Home, "good")); err != nil {
		t.Fatalf("not cloned again: %v", err)
	}
}

// After an unpin a launched lane keeps its version and a new lane gets none.
func TestUnpinKeepsLaunchedLanes(t *testing.T) {
	e := newEnv(t, skilled, nil)
	url, sha := skillstest.Repo(t)
	if _, err := skills.PinTag(e.sv.S.DB, e.cfg.Home, url, "good"); err != nil {
		t.Fatal(err)
	}
	old := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	if _, ok, err := skills.Unpin(e.sv.S.DB); !ok || err != nil {
		t.Fatalf("unpin %v %v", ok, err)
	}
	e.declare(r1, worker.Declaration{Kind: worker.Fail, Note: "broke"})
	e.tick()
	e.send(CmdRetry, old, Command{})
	if r := e.launches(2); e.lane(old).Skills != "good@"+sha || r.Spec.Skills != r1.Spec.Skills {
		t.Fatalf("launched lane after unpin: %q, spec %q", e.lane(old).Skills, r.Spec.Skills)
	}
	id := e.submit("task")
	e.tick()
	if r := e.launches(3); e.lane(id).Skills != "" || r.Spec.Skills != "" {
		t.Fatalf("new lane after unpin: %q, spec %q", e.lane(id).Skills, r.Spec.Skills)
	}
}

func TestNoPinNoSkills(t *testing.T) {
	e := newEnv(t, skilled, nil)
	id := e.submit("task")
	e.tick()
	if r := e.launches(1); e.lane(id).Skills != "" || r.Spec.Skills != "" {
		t.Fatalf("lane skills %q, spec %q", e.lane(id).Skills, r.Spec.Skills)
	}
	// A lane that launched with no pin stays without one.
	url, _ := skillstest.Repo(t)
	if _, err := skills.PinTag(e.sv.S.DB, e.cfg.Home, url, "good"); err != nil {
		t.Fatal(err)
	}
	e.declare(e.launches(1), worker.Declaration{Kind: worker.Fail, Note: "broke"})
	e.tick()
	e.send(CmdRetry, id, Command{})
	if r := e.launches(2); e.lane(id).Skills != "" || r.Spec.Skills != "" {
		t.Fatalf("after a pin: lane skills %q, spec %q", e.lane(id).Skills, r.Spec.Skills)
	}
}

// A harness that can't load a pack runs its lanes without one.
func TestHarnessWithoutSkills(t *testing.T) {
	e := newEnv(t, hooked, nil)
	url, _ := skillstest.Repo(t)
	if _, err := skills.PinTag(e.sv.S.DB, e.cfg.Home, url, "good"); err != nil {
		t.Fatal(err)
	}
	id := e.submit("task")
	e.tick()
	if r := e.launches(1); e.lane(id).Skills != "" || r.Spec.Skills != "" {
		t.Fatalf("lane skills %q, spec %q", e.lane(id).Skills, r.Spec.Skills)
	}
}

func TestSkillsUnavailableRefusesLaunch(t *testing.T) {
	e := newEnv(t, skilled, nil)
	b, _ := json.Marshal(skills.Pin{Repo: "file:///nonexistent", Tag: "gone", SHA: strings.Repeat("2", 40)})
	store.SetMeta(e.sv.S.DB, skills.MetaKey, string(b))
	id := e.submit("task")
	e.tick()
	e.launches(0)
	if l := e.lane(id); !strings.Contains(l.OutcomeReason, "skills gone@2222222 unavailable") {
		t.Fatalf("lane %s: %q", l.State, l.OutcomeReason)
	}
}

// A pinned lane whose login doesn't reach the worker's own config dir is
// refused as not logged in. A lane without the pack never asks.
func TestSkillsLoginRefusesLaunch(t *testing.T) {
	e := newEnv(t, skilled, nil)
	e.ad.SkillsLogin = &adapter.Login{State: adapter.LoginMissing, Detail: "no login in the pack's config dir"}
	plain := e.submit("task")
	e.tick()
	e.launches(1)
	if e.lane(plain).Skills != "" {
		t.Fatal("pinned before the pin")
	}
	url, _ := skillstest.Repo(t)
	if _, err := skills.PinTag(e.sv.S.DB, e.cfg.Home, url, "good"); err != nil {
		t.Fatal(err)
	}
	id := e.submit("task")
	e.tick()
	if l := e.want(id, "failed"); l.OutcomeReason != "worker not logged in: no login in the pack's config dir" {
		t.Fatalf("reason %q", l.OutcomeReason)
	}
	e.launches(1)
}
