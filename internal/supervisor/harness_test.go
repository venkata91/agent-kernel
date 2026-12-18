package supervisor

import (
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/adapter/stub"
	"github.com/venkata91/agent-kernel/internal/store"
)

// screenStub is a harness with no hooks whose status shows on screen, as agy's
// does: "BUSY" or "IDLE" on the last line.
type screenStub struct {
	*stub.Adapter
	name string
}

func (a *screenStub) Name() string { return a.name }

func (a *screenStub) ScreenState(screen string) string {
	lines := strings.Split(strings.TrimSpace(screen), "\n")
	switch lines[len(lines)-1] {
	case "BUSY":
		return adapter.HookBusy
	case "IDLE":
		return adapter.HookIdle
	}
	return ""
}

// ScreenContent drops the status line and "spin" lines.
func (a *screenStub) ScreenContent(screen string) string {
	var keep []string
	for _, line := range strings.Split(strings.TrimSpace(screen), "\n") {
		if line != "BUSY" && line != "IDLE" && !strings.HasPrefix(line, "spin") {
			keep = append(keep, line)
		}
	}
	return strings.Join(keep, "\n")
}

func (a *screenStub) show(s string) {
	a.Adapter.Screen = s
}

// newScreenEnv is a supervisor whose default harness has hooks, plus "screeny",
// which has none.
func newScreenEnv(t *testing.T, tweak func(*Config)) (*env, *screenStub) {
	sc := &screenStub{Adapter: &stub.Adapter{Capability: adapter.Caps{CanResume: false, NeedsTrustPrep: true}}, name: "screeny"}
	e := newEnv(t, hooked, func(c *Config) {
		c.Harnesses = []adapter.Adapter{sc}
		if tweak != nil {
			tweak(c)
		}
	})
	t.Cleanup(func() {
		for _, r := range sc.Launches() {
			r.Crash()
		}
	})
	return e, sc
}

func (e *env) submitHarness(task, harness string) string {
	e.t.Helper()
	id, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: task, Repo: e.repo, Harness: harness})
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

// look lets screenEvery pass and ticks twice: one tick reads the screen, the
// next handles the hook it recorded.
func (e *env) look() {
	e.t.Helper()
	e.clk.Add(screenEvery)
	e.tick()
	e.tick()
}

// A harness without hooks gets busy and idle from its screen, so an idle
// worker is nudged and then parked as stale, as a hooked one would be.
func TestScreenLivenessNudgesThenParks(t *testing.T) {
	e, sc := newScreenEnv(t, nil)
	id := e.submitHarness("task", "screeny")
	sc.show("BUSY")
	e.tick()
	if len(e.ad.Launches()) != 0 {
		t.Fatal("the default harness ran a screeny lane")
	}
	r1 := sc.Launches()[0]
	run := e.run(e.lane(id).CurrentRunID)
	if run.Adapter != "screeny" {
		t.Fatalf("run adapter %q", run.Adapter)
	}
	e.look()
	if run = e.run(run.ID); run.Busy != adapter.HookBusy || run.LastHookAt == 0 {
		t.Fatalf("busy screen recorded %q at %d", run.Busy, run.LastHookAt)
	}

	sc.show("worker output\nIDLE")
	e.look()
	if run = e.run(run.ID); run.Busy != adapter.HookIdle {
		t.Fatalf("idle screen recorded %q", run.Busy)
	}
	e.clk.Add(61)
	e.tick()
	if s := r1.Sent(); len(s) != 1 || s[0] != NudgeText {
		t.Fatalf("sent %q", s)
	}
	// The nudge starts a turn; the next idle arms its own check.
	sc.show("BUSY")
	e.look()
	sc.show("IDLE")
	e.look()
	e.clk.Add(61)
	e.tick()
	if s := r1.Sent(); len(s) != 2 {
		t.Fatalf("sent %q", s)
	}
	e.want(id, "running")
	e.clk.Add(61)
	e.tick()
	l := e.want(id, "parked/stale")
	if alive(r1) || !strings.Contains(l.OutcomeReason, "after 2 nudges") {
		t.Fatalf("lane %+v alive=%v", l, alive(r1))
	}
	if b, _ := os.ReadFile(filepath.Join(e.cfg.Home, "runs", id, "1", ExitCapture)); string(b) != "IDLE" {
		t.Fatalf("stale park saved %q", b)
	}
	if ex := sc.Exits(); len(ex) != 1 || len(e.ad.Exits()) != 0 {
		t.Fatalf("exits: screeny %d, default %d", len(ex), len(e.ad.Exits()))
	}
	// No resume: the relaunch starts fresh on the same harness.
	e.send(CmdResume, id, Command{})
	if l := sc.Launches(); len(l) != 2 || l[1].Spec.Resume {
		t.Fatalf("relaunch %d resume=%v", len(l), len(l) == 2 && l[1].Spec.Resume)
	}
}

// A run that never shows its status row (a dialog, an auth prompt) is ended by
// launch grace with its screen saved, and a busy screen that keeps changing
// records activity.
func TestScreenLivenessLaunchGraceAndActivity(t *testing.T) {
	e, sc := newScreenEnv(t, func(c *Config) { c.LaunchGrace = 120 })
	id := e.submitHarness("task", "screeny")
	sc.show("Do you trust this folder?")
	e.tick()
	r1 := sc.Launches()[0]
	e.clk.Add(121)
	e.tick()
	l := e.want(id, "queued")
	if b, _ := os.ReadFile(filepath.Join(e.cfg.Home, "runs", id, "1", GraceCapture)); string(b) != "Do you trust this folder?" ||
		alive(r1) || l.Relaunches != 1 {
		t.Fatalf("capture %q alive=%v lane %+v", b, alive(r1), l)
	}

	sc.show("step 1\nBUSY")
	for i := 0; len(sc.Launches()) < 2; i++ { // past the relaunch backoff
		if i == 100 {
			t.Fatal("no relaunch")
		}
		e.clk.Add(10)
		e.tick()
	}
	run := e.run(e.lane(id).CurrentRunID)
	e.look()
	first := e.run(run.ID).LastActivityAt
	if first == 0 {
		t.Fatal("no busy hook")
	}
	e.clk.Add(121)
	e.tick()
	e.want(id, "running")
	sc.show("step 2\nBUSY")
	e.clk.Add(screenActivityEvery)
	e.tick()
	e.tick()
	got := e.run(run.ID).LastActivityAt
	if got <= first {
		t.Fatalf("a changing busy screen recorded no activity (%d, was %d)", got, first)
	}
	// An unchanged screen is not activity, nor is a spinner turning on an
	// otherwise unchanged one: a hung turn must still go busy-stale.
	for _, spin := range []string{"", "spin |\n", "spin /\n"} {
		sc.show(spin + "step 2\nBUSY")
		e.clk.Add(screenActivityEvery)
		e.tick()
		e.tick()
		if again := e.run(run.ID).LastActivityAt; again != got {
			t.Fatalf("screen %q recorded activity at %d", spin, again)
		}
	}
}

// A steer waits for the first status row, as it waits for the first hook, so
// the doorbell's Enter cannot answer a startup dialog.
func TestScreenLivenessSteerWaitsForStatus(t *testing.T) {
	e, sc := newScreenEnv(t, nil)
	id := e.submitHarness("task", "screeny")
	sc.show("Do you trust this folder?")
	e.tick()
	r1 := sc.Launches()[0]
	e.send(CmdSteer, id, Command{Text: "use v2"})
	e.tick()
	if len(r1.Sent()) != 0 {
		t.Fatalf("rang at a dialog: %q", r1.Sent())
	}
	sc.show("BUSY")
	e.look()
	e.tick()
	if s := r1.Sent(); len(s) != 1 {
		t.Fatalf("sent %q", s)
	}
}

// A harness the supervisor lacks is refused at submit, and a lane left from a
// supervisor that had it is refused at launch.
func TestUnknownHarness(t *testing.T) {
	e, sc := newScreenEnv(t, func(c *Config) { c.MaxLive = 1 })
	for _, h := range []string{"nope", "Bad Name"} {
		if _, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "x", Repo: e.repo, Harness: h}); err == nil {
			t.Errorf("submit with harness %q accepted", h)
		}
	}
	// A live leader that never said what it runs is an older ak, which would
	// run the lane on its default harness.
	store.SetMeta(e.sv.S.DB, store.HarnessesMeta, "0:stub,screeny")
	if _, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "x", Repo: e.repo, Harness: "screeny"}); err == nil ||
		!strings.Contains(err.Error(), "older ak") {
		t.Fatalf("submit to an older leader: %v", err)
	}
	e.reopen()
	// The default's own name picks the default.
	first := e.submitHarness("x", "stub")
	e.tick()
	id := e.submitHarness("y", "screeny")
	e.tick()
	e.want(id, "queued")
	if l := e.lane(id); l.Harness != "screeny" {
		t.Fatalf("lane harness %q", l.Harness)
	}
	e.cfg.Harnesses = nil
	e.reopen()
	if _, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "z", Repo: e.repo, Harness: "screeny"}); err == nil ||
		!strings.Contains(err.Error(), "screeny") {
		t.Fatalf("submit to a supervisor without screeny: %v", err)
	}
	e.send(CmdCancel, first, Command{})
	e.tick()
	if len(sc.Launches()) != 0 {
		t.Fatal("launched on a harness this supervisor lacks")
	}
	l := e.want(id, "failed")
	if !strings.Contains(l.OutcomeReason, "harness screeny is not configured on this supervisor (have stub)") {
		t.Fatalf("reason %q", l.OutcomeReason)
	}
	if len(e.ad.Launches()) != 1 {
		t.Fatalf("default launches %d", len(e.ad.Launches()))
	}
}

// A submit event that skipped the client's check (written while no leader
// ran, say) is still rejected by the supervisor.
func TestSupervisorRejectsUnknownHarness(t *testing.T) {
	e, _ := newScreenEnv(t, nil)
	ev, _, err := store.InsertEvent(e.sv.S.DB, e.clk.Now(), store.NewEvent{Source: "captain",
		Type: "captain." + CmdSubmit, LaneID: "lnope", DedupKey: "submit:lnope",
		Payload: Command{Task: "x", Repo: e.repo, Harness: "nope"}})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	got, err := store.GetEvent(e.sv.S.DB, ev)
	if err != nil || !strings.Contains(got.Result, "harness nope is not configured on this supervisor (have stub, screeny)") {
		t.Fatalf("event %+v %v", got, err)
	}
	if _, err := store.GetLane(e.sv.S.DB, "lnope"); err == nil {
		t.Fatal("lane created")
	}
}

// A run whose harness this supervisor lacks is handled by the default
// adapter, and the log says so once.
func TestRunOutlivesItsHarness(t *testing.T) {
	e, sc := newScreenEnv(t, nil)
	e.submitHarness("task", "screeny")
	sc.show("BUSY")
	e.tick()
	if len(sc.Launches()) != 1 {
		t.Fatal("no screeny launch")
	}
	var logged strings.Builder
	e.cfg.Harnesses, e.cfg.Log = nil, log.New(&logged, "", 0)
	e.reopen()
	for range 3 {
		e.clk.Add(screenEvery)
		e.tick()
	}
	if n := strings.Count(logged.String(), "harness screeny is not configured on this supervisor; stub handles"); n != 1 {
		t.Fatalf("logged %d times:\n%s", n, logged.String())
	}
}

func TestDuplicateHarnessName(t *testing.T) {
	e, _ := newScreenEnv(t, nil)
	cfg := e.cfg
	cfg.Harnesses = []adapter.Adapter{&screenStub{Adapter: &stub.Adapter{}, name: "stub"}}
	e.sv.Close()
	if _, err := Open(cfg); err == nil || !strings.Contains(err.Error(), "two adapters named stub") {
		t.Fatalf("open: %v", err)
	}
	e.open()
}
