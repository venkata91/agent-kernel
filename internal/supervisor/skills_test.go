package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/adapter/claude"
	"github.com/venkata91/agent-kernel/internal/adapter/copilot"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/skills"
	"github.com/venkata91/agent-kernel/internal/skills/skillstest"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// good is the version of tag good at sha, enough to name its clone.
func good(sha string) skills.Pin { return skills.Pin{Tag: "good", SHA: sha} }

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
	if l := e.lane(id); l.Skills != "good@"+sha || r1.Spec.Skills != skills.PluginDir(e.cfg.Home, good(sha)) {
		t.Fatalf("lane skills %q, spec %q", l.Skills, r1.Spec.Skills)
	}

	// A new pin from another repo, and the lane's clone gone. It is cloned
	// again from the repo the lane took it from.
	b, _ := json.Marshal(skills.Pin{Repo: "file:///nonexistent", Tag: "good", SHA: strings.Repeat("1", 40)})
	store.SetMeta(e.sv.S.DB, skills.MetaKey, string(b))
	os.RemoveAll(skills.Dir(e.cfg.Home, good(sha)))
	e.declare(r1, worker.Declaration{Kind: worker.Fail, Note: "broke"})
	e.tick()
	e.send(CmdRetry, id, Command{})
	r2 := e.launches(2)
	if l := e.lane(id); l.Skills != p.Version() || l.SkillsRepo != url || r2.Spec.Skills != r1.Spec.Skills {
		t.Fatalf("after a re-pin: lane skills %q, spec %q", l.Skills, r2.Spec.Skills)
	}
	if _, err := os.Stat(skills.PluginDir(e.cfg.Home, good(sha))); err != nil {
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

	// A refused launch recorded no version, so after an unpin a retry runs
	// without the pack.
	if _, ok, err := skills.Unpin(e.sv.S.DB); !ok || err != nil {
		t.Fatalf("unpin %v %v", ok, err)
	}
	e.send(CmdRetry, id, Command{})
	if r := e.launches(2); e.lane(id).Skills != "" || r.Spec.Skills != "" {
		t.Fatalf("after unpin: lane skills %q, spec %q", e.lane(id).Skills, r.Spec.Skills)
	}
}

// A lost clone is cloned again off the tick: its lane stays queued while
// other lanes launch.
func TestSkillsCloneOffTick(t *testing.T) {
	e := newEnv(t, skilled, nil)
	url, sha := skillstest.Repo(t)
	if _, err := skills.PinTag(e.sv.S.DB, e.cfg.Home, url, "good"); err != nil {
		t.Fatal(err)
	}
	pinned := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	skills.Unpin(e.sv.S.DB)
	os.RemoveAll(skills.Dir(e.cfg.Home, good(sha)))
	e.declare(r1, worker.Declaration{Kind: worker.Fail, Note: "broke"})
	e.tick()

	release := make(chan struct{})
	e.sv.beforeClone = func(ctx context.Context) {
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	if _, err := Send(e.sv.S, e.clk.Now(), CmdRetry, pinned, Command{}); err != nil {
		t.Fatal(err)
	}
	plain := e.submit("task")
	e.tickOnce()
	e.tickOnce()
	if r := e.launches(2); r.Spec.LaneID != plain || r.Spec.Skills != "" {
		t.Fatalf("launched %s with %q", r.Spec.LaneID, r.Spec.Skills)
	}
	if l := e.lane(pinned); l.State != "queued" {
		t.Fatalf("pinned lane %s: %q", l.State, l.OutcomeReason)
	}
	close(release)
	e.waitClones()
	e.tick()
	if r := e.launches(3); r.Spec.LaneID != pinned || e.lane(pinned).Skills != "good@"+sha ||
		r.Spec.Skills != skills.PluginDir(e.cfg.Home, good(sha)) {
		t.Fatalf("launched %s with %q", r.Spec.LaneID, r.Spec.Skills)
	}
}

// A clone that fails refuses its lane's launch.
func TestSkillsCloneFails(t *testing.T) {
	e := newEnv(t, skilled, nil)
	url, sha := skillstest.Repo(t)
	if _, err := skills.PinTag(e.sv.S.DB, e.cfg.Home, url, "good"); err != nil {
		t.Fatal(err)
	}
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	os.RemoveAll(skills.Dir(e.cfg.Home, good(sha)))
	os.RemoveAll(strings.TrimPrefix(url, "file://"))
	e.declare(r1, worker.Declaration{Kind: worker.Fail, Note: "broke"})
	e.tick()
	e.send(CmdRetry, id, Command{})
	e.launches(1)
	if l := e.want(id, "failed"); !strings.Contains(l.OutcomeReason, "unavailable") {
		t.Fatalf("reason %q", l.OutcomeReason)
	}
}

// A clone's result counts only for the version the lane needs now, and a
// lane that leaves the queue drops its clone.
func TestSkillsCloneResultStale(t *testing.T) {
	e := newEnv(t, skilled, nil)
	url, sha := skillstest.Repo(t)
	if _, err := skills.PinTag(e.sv.S.DB, e.cfg.Home, url, "good"); err != nil {
		t.Fatal(err)
	}
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	stale := func(p skills.Pin) {
		done := make(chan struct{})
		close(done)
		e.sv.skillsJobs[p] = &skillsJob{pin: p, lanes: map[string]bool{id: true}, cancel: func() {}, done: done,
			err: errors.New("skills other unavailable: old")}
	}
	// A lane that isn't queued loses its job at the next tick.
	stale(skills.Pin{Repo: url, Tag: "good", SHA: sha})
	e.tick()
	if len(e.sv.skillsJobs) != 0 {
		t.Fatal("a running lane kept its clone job")
	}
	e.declare(r1, worker.Declaration{Kind: worker.Fail, Note: "broke"})
	e.tick()
	// A job for another version doesn't refuse the launch.
	stale(skills.Pin{Repo: url, Tag: "other", SHA: strings.Repeat("3", 40)})
	e.send(CmdRetry, id, Command{})
	if r := e.launches(2); r.Spec.Skills != skills.PluginDir(e.cfg.Home, good(sha)) {
		t.Fatalf("lane %q: spec %q", e.lane(id).OutcomeReason, r.Spec.Skills)
	}
}

// A worker-only pin leaves review and report lanes unchanged.
func TestSkillsWorkerOnlyPin(t *testing.T) {
	e := newEnv(t, skilled, nil)
	url, sha := skillstest.Repo(t)
	if _, err := skills.PinTag(e.sv.S.DB, e.cfg.Home, url, "good"); err != nil {
		t.Fatal(err)
	}
	id := e.submitReviewed("add a greeting")
	e.tick()
	r1 := e.launches(1)
	if e.lane(id).Skills != "good@"+sha || r1.Spec.Skills == "" {
		t.Fatalf("dev lane: %q, spec %q", e.lane(id).Skills, r1.Spec.Skills)
	}
	e.ad.SkillsLogin = &adapter.Login{State: adapter.LoginMissing, Detail: "no login in the pack's config dir"}
	rv, rr := e.finish(id, r1, "a.txt")
	if e.lane(rv.ID).Skills != "" || rr.Spec.Skills != "" {
		t.Fatalf("review lane: %q, spec %q", e.lane(rv.ID).Skills, rr.Spec.Skills)
	}
	rep, _, err := Submit(e.sv.S, e.clk.Now(), Command{Task: "why", Repo: e.repo, Kind: lane.KindReport})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	if r := e.launches(3); e.lane(rep).Skills != "" || r.Spec.Skills != "" {
		t.Fatalf("report lane %s: %q, spec %q", e.lane(rep).State, e.lane(rep).Skills, r.Spec.Skills)
	}
}

func TestWorkerOnlyPinDoesNotNeedCloneForReports(t *testing.T) {
	for _, damage := range []string{"missing", "dirty"} {
		t.Run(damage, func(t *testing.T) {
			e := newEnv(t, skilled, nil)
			url, _ := skillstest.Repo(t)
			p, err := skills.PinTag(e.sv.S.DB, e.cfg.Home, url, "good")
			if err != nil {
				t.Fatal(err)
			}
			id := e.submitReviewed("change")
			e.tick()
			dev := e.launches(1)
			switch damage {
			case "missing":
				if err := os.RemoveAll(skills.Dir(e.cfg.Home, p)); err != nil {
					t.Fatal(err)
				}
				if err := os.RemoveAll(strings.TrimPrefix(url, "file://")); err != nil {
					t.Fatal(err)
				}
			case "dirty":
				if err := os.WriteFile(filepath.Join(skills.Dir(e.cfg.Home, p), "stray"), []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			rv, review := e.finish(id, dev, "change.txt")
			if rv.Skills != "" || review.Spec.Skills != "" {
				t.Fatalf("review loaded %q", review.Spec.Skills)
			}
			report := e.submitReport("investigate")
			e.tick()
			if r := e.launches(3); r.Spec.Skills != "" || e.lane(report).Skills != "" {
				t.Fatalf("report loaded %q", r.Spec.Skills)
			}
			if len(e.sv.skillsJobs) != 0 {
				t.Fatal("no-pack lanes started a clone")
			}
		})
	}
}

func TestLegacyDevPinIgnoresInvalidReviewer(t *testing.T) {
	e := newEnv(t, skilled, nil)
	url, _ := skillstest.ReviewerRepo(t)
	repo := strings.TrimPrefix(url, "file://")
	path := filepath.Join(repo, "plugins", "factory-reviewer", "skills", "review", "SKILL.md")
	if err := os.WriteFile(path, []byte("---\nname: review\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "unfinished reviewer")
	git(t, repo, "tag", "wip")
	p := skills.Pin{Repo: url, Tag: "wip", SHA: git(t, repo, "rev-parse", "HEAD")}
	// A previous kernel accepted this commit because it checked only the worker.
	if err := skills.Save(e.sv.S.DB, p); err != nil {
		t.Fatal(err)
	}
	id := e.submit("change")
	e.tick()
	r := e.launches(1)
	if e.lane(id).Skills != p.Version() || r.Spec.Skills != skills.PluginDir(e.cfg.Home, p) {
		t.Fatalf("dev version %q, dir %q", e.lane(id).Skills, r.Spec.Skills)
	}
	e.declare(r, worker.Declaration{Kind: worker.Fail, Note: "retry"})
	e.tick()
	e.send(CmdRetry, id, Command{})
	e.launches(2)
	if _, err := skills.Fetch(e.cfg.Home, url, "wip"); err == nil || !strings.Contains(err.Error(), "factory-reviewer") {
		t.Fatalf("new pin accepted an invalid reviewer: %v", err)
	}
	report := e.submitReport("investigate")
	e.tick()
	if l := e.want(report, "failed"); !strings.Contains(l.OutcomeReason, "factory-reviewer") {
		t.Fatalf("report refusal: %q", l.OutcomeReason)
	}
	e.launches(2)
}

func TestReportSkillsAdapters(t *testing.T) {
	for _, harness := range []string{"claude", "copilot"} {
		for _, tag := range []string{"good", "reviewer"} {
			t.Run(harness+"/"+tag, func(t *testing.T) {
				e := newEnv(t, skilled, nil)
				url, _ := skillstest.ReviewerRepo(t)
				p, err := skills.PinTag(e.sv.S.DB, e.cfg.Home, url, tag)
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
				t.Setenv("COPILOT_HOME", t.TempDir())
				var real adapter.Adapter
				switch harness {
				case "claude":
					real = &claude.Adapter{Bin: "/bin/true"}
				case "copilot":
					real = &copilot.Adapter{Bin: "/bin/true"}
				}
				e.ad.OnPrepare = func(s adapter.LaunchSpec) {
					if err := real.Prepare(s); err != nil {
						t.Fatal(err)
					}
				}
				head := git(t, e.repo, "rev-parse", "HEAD")
				git(t, e.repo, "push", "-q", "origin", "HEAD:refs/pull/7/head")
				id, _, err := Submit(e.sv.S, e.clk.Now(), Command{Task: "Review it", Repo: e.repo, Kind: lane.KindReport, PR: 7})
				if err != nil {
					t.Fatal(err)
				}
				e.tick()
				r := e.launches(1)
				wantVersion, wantDir := "", ""
				if tag == "reviewer" {
					wantVersion = p.Version()
					wantDir = filepath.Join(skills.Dir(e.cfg.Home, p), "plugins", "factory-reviewer")
				}
				if l := e.want(id, "running"); l.Skills != wantVersion || r.Spec.Skills != wantDir ||
					git(t, l.Worktree, "rev-parse", "HEAD") != head || !strings.Contains(r.Spec.Prompt, "at the head of PR #7") {
					t.Fatalf("lane %+v, skills %q", l, r.Spec.Skills)
				}
				script, err := os.ReadFile(filepath.Join(r.Spec.RunDir, "launch.sh"))
				if err != nil {
					t.Fatal(err)
				}
				env, workerHome := "CLAUDE_CONFIG_DIR", claude.WorkerHome(e.cfg.Home)
				if harness == "copilot" {
					env, workerHome = "COPILOT_HOME", copilot.WorkerHome(e.cfg.Home)
				}
				isolated := tag == "reviewer"
				if strings.Contains(string(script), "export "+env+"=") != isolated {
					t.Fatalf("isolation:\n%s", script)
				}
				if isolated {
					if !strings.Contains(string(script), wantDir) {
						t.Fatalf("missing plugin:\n%s", script)
					}
					settings, err := os.ReadFile(filepath.Join(workerHome, "settings.json"))
					if err != nil {
						t.Fatal(err)
					}
					for _, key := range map[string][]string{
						"claude":  {"disableBundledSkills"},
						"copilot": {"disabledSkills", "ignoredSkillsLocations"},
					}[harness] {
						if !strings.Contains(string(settings), `"`+key+`"`) {
							t.Fatalf("missing %s: %s", key, settings)
						}
					}
					if harness == "claude" && !strings.Contains(string(script), "--setting-sources user") {
						t.Fatalf("missing setting sources:\n%s", script)
					}
				}
				// Replacing the pin cannot change either a loaded version or none.
				if tag == "good" {
					_, err = skills.PinTag(e.sv.S.DB, e.cfg.Home, url, "reviewer")
				} else {
					_, _, err = skills.Unpin(e.sv.S.DB)
					if err == nil {
						err = os.RemoveAll(skills.Dir(e.cfg.Home, p))
					}
				}
				if err != nil {
					t.Fatal(err)
				}
				e.declare(r, worker.Declaration{Kind: worker.Fail, Note: "retry"})
				e.tick()
				e.send(CmdRetry, id, Command{})
				if r := e.launches(2); e.lane(id).Skills != wantVersion || r.Spec.Skills != wantDir {
					t.Fatalf("retry version %q, dir %q", e.lane(id).Skills, r.Spec.Skills)
				}
			})
		}
	}
}

func TestReviewerSkillsLogin(t *testing.T) {
	for _, kind := range []string{lane.KindReport, lane.KindReview} {
		for _, missing := range []bool{false, true} {
			name := kind + "/logged-in"
			if missing {
				name = kind + "/stored-only"
			}
			t.Run(name, func(t *testing.T) {
				e := newEnv(t, skilled, nil)
				url, _ := skillstest.ReviewerRepo(t)
				p, err := skills.PinTag(e.sv.S.DB, e.cfg.Home, url, "reviewer")
				if err != nil {
					t.Fatal(err)
				}
				id, launches := "", 1
				if kind == lane.KindReview {
					id = e.submitReviewed("change")
					e.tick()
					r := e.launches(1)
					e.commit(r, "change.txt")
					e.declare(r, worker.Declaration{Kind: worker.Complete, Note: "changed"})
					launches = 2
				} else {
					id = e.submitReport("investigate")
				}
				if missing {
					e.ad.SkillsLogin = &adapter.Login{State: adapter.LoginMissing, Detail: "stored-only login"}
				}
				e.tick()
				if kind == lane.KindReview {
					id = e.lane(id).ReviewLane
				}
				l := e.lane(id)
				if missing {
					e.launches(launches - 1)
					if l.State != "failed" || l.Skills != "" || !strings.Contains(l.OutcomeReason, "worker not logged in: stored-only login") {
						t.Fatalf("lane %+v", l)
					}
				} else if r := e.launches(launches); l.Skills != p.Version() ||
					r.Spec.Skills != filepath.Join(skills.Dir(e.cfg.Home, p), "plugins", "factory-reviewer") {
					t.Fatalf("lane skills %q, dir %q", l.Skills, r.Spec.Skills)
				}
			})
		}
	}
}

// waitClones waits for every clone job the supervisor holds to end.
func (e *env) waitClones() {
	e.t.Helper()
	for _, j := range e.sv.skillsJobs {
		<-j.done
	}
}

// release is a channel a blocked clone hook waits on, closed when the test
// ends so a failing test doesn't hang in the supervisor's Close.
func (e *env) release() chan struct{} {
	c := make(chan struct{})
	e.t.Cleanup(func() { e.unblock(c) })
	return c
}

func (e *env) unblock(c chan struct{}) {
	select {
	case <-c:
	default:
		close(c)
	}
}

// lostClone pins a pack, launches n lanes with it, removes its clone and
// fails them, so their retries need the clone again.
func (e *env) lostClone(n int) (ids []string, sha string) {
	e.t.Helper()
	url, sha := skillstest.Repo(e.t)
	if _, err := skills.PinTag(e.sv.S.DB, e.cfg.Home, url, "good"); err != nil {
		e.t.Fatal(err)
	}
	for range n {
		ids = append(ids, e.submit("task"))
	}
	e.tick()
	e.launches(n)
	os.RemoveAll(skills.Dir(e.cfg.Home, good(sha)))
	for _, r := range e.ad.Launches() {
		e.declare(r, worker.Declaration{Kind: worker.Fail, Note: "broke"})
	}
	e.tick()
	return ids, sha
}

// A lane paused while its clone runs, and resumed before the clone ends,
// doesn't take the stopped clone's error.
func TestSkillsClonePauseResume(t *testing.T) {
	e := newEnv(t, skilled, nil)
	ids, sha := e.lostClone(1)
	id := ids[0]
	release := e.release()
	var calls atomic.Int32
	e.sv.beforeClone = func(ctx context.Context) {
		if calls.Add(1) == 1 {
			<-ctx.Done()
			<-release
		}
	}
	for _, kind := range []string{CmdRetry, CmdPause, CmdResume} {
		if _, err := Send(e.sv.S, e.clk.Now(), kind, id, Command{}); err != nil {
			t.Fatal(err)
		}
		e.tickOnce()
	}
	e.unblock(release)
	e.waitClones()
	e.tick()
	if r := e.launches(2); e.lane(id).Skills != "good@"+sha || r.Spec.Skills == "" {
		t.Fatalf("lane %s %q: spec %q", e.lane(id).State, e.lane(id).OutcomeReason, r.Spec.Skills)
	}
}

// Lanes waiting on the same version share one clone.
func TestSkillsCloneShared(t *testing.T) {
	e := newEnv(t, skilled, nil)
	ids, sha := e.lostClone(2)
	a, b := ids[0], ids[1]
	release := e.release()
	e.sv.beforeClone = func(ctx context.Context) { <-release }
	for _, id := range []string{a, b} {
		if _, err := Send(e.sv.S, e.clk.Now(), CmdRetry, id, Command{}); err != nil {
			t.Fatal(err)
		}
	}
	e.tickOnce()
	if n := len(e.sv.skillsJobs); n != 1 {
		t.Fatalf("%d clone jobs for one version", n)
	}
	e.unblock(release)
	e.waitClones()
	e.tick()
	e.launches(4)
	for _, id := range []string{a, b} {
		if l := e.lane(id); l.Skills != "good@"+sha || l.State != "running" {
			t.Fatalf("lane %s %s %q", id, l.State, l.Skills)
		}
	}
}

// A pin that changes while a first launch prepares abandons that launch: the
// lane stays queued and the next launch takes the pin as it is then.
func TestSkillsPinChangesDuringPrepare(t *testing.T) {
	e := newEnv(t, skilled, nil)
	url, sha := skillstest.Repo(t)
	if _, err := skills.PinTag(e.sv.S.DB, e.cfg.Home, url, "good"); err != nil {
		t.Fatal(err)
	}
	once := true
	e.ad.OnPrepare = func(adapter.LaunchSpec) {
		if once {
			once = false
			skills.Unpin(e.sv.S.DB)
		}
	}
	id := e.submit("task")
	e.tickOnce()
	e.launches(0)
	if l := e.lane(id); l.State != "queued" || l.Skills != "" {
		t.Fatalf("lane %s %q %q", l.State, l.Skills, l.OutcomeReason)
	}
	e.tick()
	if r := e.launches(1); e.lane(id).Skills != "" || r.Spec.Skills != "" {
		t.Fatalf("after unpin: lane %q, spec %q", e.lane(id).Skills, r.Spec.Skills)
	}

	// And the other way: a pin made during the prepare of an unpinned launch.
	once = true
	e.ad.OnPrepare = func(adapter.LaunchSpec) {
		if once {
			once = false
			skills.PinTag(e.sv.S.DB, e.cfg.Home, url, "good")
		}
	}
	id = e.submit("task")
	e.tickOnce()
	e.launches(1)
	e.tick()
	if r := e.launches(2); e.lane(id).Skills != "good@"+sha || r.Spec.Skills == "" {
		t.Fatalf("after pin: lane %q, spec %q", e.lane(id).Skills, r.Spec.Skills)
	}
}

// A clone the supervisor's shutdown stops has no result: a tick that runs
// after it leaves the waiting lane queued for the next supervisor.
func TestSkillsCloneStoppedByShutdown(t *testing.T) {
	e := newEnv(t, skilled, nil)
	ids, _ := e.lostClone(1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.sv.ctx = ctx
	started := make(chan struct{})
	e.sv.beforeClone = func(ctx context.Context) {
		close(started)
		<-ctx.Done()
	}
	if _, err := Send(e.sv.S, e.clk.Now(), CmdRetry, ids[0], Command{}); err != nil {
		t.Fatal(err)
	}
	e.tickOnce()
	<-started
	cancel()
	e.waitClones()
	e.tickOnce()
	if l := e.lane(ids[0]); l.State != "queued" {
		t.Fatalf("lane %s: %q", l.State, l.OutcomeReason)
	}
	e.launches(1)
}
