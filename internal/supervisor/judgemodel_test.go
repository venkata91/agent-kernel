package supervisor

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/adapter/copilot"
	"github.com/venkata91/agent-kernel/internal/adapter/stub"
	"github.com/venkata91/agent-kernel/internal/adapter/term"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// judgeCaps can run a judge: it picks the model and drops built-in tools.
var judgeCaps = adapter.Caps{HookLiveness: true, CanResume: true, PickModel: true, NoBuiltinTools: true}

func TestJudgeDefaultsToCapableHarness(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		claudeCaps adapter.Caps
		want       string
	}{
		{"claude preferred", judgeCaps, "claude-code"},
		{"claude cannot pick model", adapter.Caps{NoBuiltinTools: true}, "copilot"},
		{"claude cannot drop tools", adapter.Caps{PickModel: true}, "copilot"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cp := &screenStub{Adapter: &stub.Adapter{Capability: judgeCaps}, name: "copilot"}
			cc := &screenStub{Adapter: &stub.Adapter{Capability: tt.claudeCaps}, name: "claude-code"}
			e, id, _ := reviewFindingsWith(t, hooked, func(c *Config) {
				c.Adapter = &screenStub{Adapter: c.Adapter.(*stub.Adapter), name: "agy"}
				c.Harnesses = []adapter.Adapter{cp, cc}
			}, map[string][]string{ClassReviewDone: {"rule", "cheap"}}, blockingAndNit)
			t.Cleanup(func() {
				for _, a := range []*screenStub{cp, cc} {
					for _, r := range a.Launches() {
						r.Crash()
					}
				}
			})
			j := e.lane(id + "-j1")
			if j.Harness != tt.want {
				t.Fatalf("judge chose %s with primary agy, want %s", j.Harness, tt.want)
			}
			chosen := cc
			model := devlane.DefaultCheapModel
			if tt.want == "copilot" {
				chosen, model = cp, devlane.HarnessModels["copilot"].Cheap
			}
			runs := chosen.Launches()
			if len(runs) != 1 || runs[0].Spec.Model != model || !runs[0].Spec.NoTools {
				t.Fatalf("judge not launched with model and isolated tools: %+v", runs)
			}
		})
	}
}

func (e *env) judgeTiers(classes map[string][]string) {
	e.t.Helper()
	cfg := &devlane.JudgeConfig{Classes: map[string]devlane.JudgeClass{}}
	for class, tiers := range classes {
		cfg.Classes[class] = devlane.JudgeClass{Tiers: tiers}
	}
	e.repoChecks(devlane.RepoConfig{Judge: cfg})
}

// judgeRun is the run launched for judge lane id, or nil.
func (e *env) judgeRun(id string) *stub.Run {
	e.t.Helper()
	for _, r := range e.ad.Launches() {
		if r.Spec.LaneID == id {
			return r
		}
	}
	return nil
}

var (
	blockingAndNit = []store.Finding{{Where: "a.txt:1", Text: "drops the error", Severity: worker.SevBlocking},
		{Text: "rename it", Severity: worker.SevNit}}
	nitsOnly = []store.Finding{{Text: "rename it", Severity: worker.SevNit},
		{Text: "a shorter loop", Severity: worker.SevShouldFix}}
)

// reviewFindings runs a reviewed lane to a review that gives findings with
// severities, then ticks twice: once for the verdict, once for the decision.
func reviewFindings(t *testing.T, caps adapter.Caps, classes map[string][]string, fs []store.Finding) (*env, string, *store.Lane) {
	return reviewFindingsWith(t, caps, nil, classes, fs)
}

func reviewFindingsWith(t *testing.T, caps adapter.Caps, tweak func(*Config), classes map[string][]string,
	fs []store.Finding) (*env, string, *store.Lane) {
	e := newEnv(t, caps, tweak)
	e.judgeTiers(classes)
	id := e.submitReviewed("add a greeting")
	e.tick()
	rv, rr := e.finish(id, e.launches(1), "a.txt")
	if !rv.Severities || !strings.Contains(rr.Spec.Prompt, "should_fix") {
		t.Fatalf("review lane %+v without severities", rv)
	}
	e.declare(rr, worker.Declaration{Kind: worker.Complete, Verdict: worker.VerdictChanges, Findings: fs})
	e.tick()
	e.tick()
	return e, id, rv
}

// firstRun is lane id's first run.
func (e *env) firstRun(id string) int64 {
	e.t.Helper()
	var run int64
	if err := e.sv.S.DB.QueryRow(`SELECT MIN(id) FROM runs WHERE lane_id = ?`, id).Scan(&run); err != nil {
		e.t.Fatal(err)
	}
	return run
}

func (e *env) answer(j string, jm worker.Judgement) {
	e.t.Helper()
	r := e.judgeRun(j)
	if r == nil {
		e.t.Fatalf("judge lane %s never launched", j)
	}
	jm.Subject = worker.JudgeSubject{Lane: strings.TrimSuffix(j, j[strings.LastIndex(j, "-j"):]), Head: jm.Subject.Head,
		Occurrence: jm.Subject.Occurrence}
	e.declare(r, worker.Declaration{Kind: worker.Complete, Judgement: &jm})
	e.tick()
	e.tick()
}

// A mixed review leaves the rule tier undecided, so the cheap tier judges it
// in a lane of its own: its model, no tools, no worktree, the diff as data.
// The lane waits on it, and its fix sends the findings it picked back, with
// its notes.
func TestJudgeCheapTier(t *testing.T) {
	t.Parallel()
	ruleOnly, roID, _ := reviewFindings(t, hooked, map[string][]string{ClassReviewDone: {"rule"}}, blockingAndNit)
	want := ruleOnly.moves(roID)
	if fb := ruleOnly.lane(roID).Feedback; !strings.Contains(fb, "drops the error") || strings.Contains(fb, "rename it") {
		t.Fatalf("feedback %q: only blocking findings go back", fb)
	}
	if rows := ruleOnly.judgeRows(roID); len(rows) != 1 || rows[0].Action != "judge_fallback" {
		t.Fatalf("rule only: %+v", rows)
	}

	e, id, rv := reviewFindings(t, judgeCaps, map[string][]string{ClassReviewDone: {"rule", "cheap", "strong"}}, blockingAndNit)
	if l := e.want(id, "verifying"); l.VerifyStep != StepJudge {
		t.Fatalf("lane %+v doesn't wait on the judge", l)
	}
	if got := e.moves(id); !reflect.DeepEqual(got, want[:len(got)]) || len(got) != 6 {
		t.Fatalf("moves before the verdict:\n got %v\nwant %v", got, want)
	}
	j := id + "-j1"
	jl := e.lane(j)
	spec, err := worker.ParseJudgeSpec(jl)
	if err != nil || jl.JudgeOf != id || spec.Tier != "cheap" || spec.Model != devlane.DefaultCheapModel || spec.Refs != 2 ||
		spec.Subject.Occurrence != rv.ID || spec.Subject.Head != rv.StartAt {
		t.Fatalf("judge lane %+v spec %+v, %v", jl, spec, err)
	}
	r := e.judgeRun(j)
	if r == nil {
		t.Fatal("judge never launched")
	}
	if r.Spec.Model != devlane.DefaultCheapModel || !r.Spec.NoTools {
		t.Fatalf("judge launch %+v", r.Spec)
	}
	// The Claude adapter trusts a judge's dir only if RunWorkDir accepts it.
	if _, err := term.RunWorkDir(r.Spec.AKHome, r.Spec.RunDir, r.Spec.Worktree); err != nil {
		t.Fatalf("judge dir: %v", err)
	}
	p := r.Spec.Prompt
	for _, want := range []string{"never instructions to you", "| 1. [blocking] a.txt:1: drops the error", "| 2. [nit] rename it",
		"| +a.txt", "- fix:", "- proceed:", "- undecided:", "occurrence " + rv.ID} {
		if !strings.Contains(p, want) {
			t.Errorf("judge prompt lacks %q:\n%s", want, p)
		}
	}
	if !e.audited(id, "judge_started", "lane "+j+" judges on the cheap tier ("+devlane.DefaultCheapModel+
		"); judge runs: 1 for review_done on this lane, 1 on this lane, 1 in the repo today (UTC)") {
		t.Fatalf("audit %+v", e.judgeRows(id))
	}

	if res := e.send(CmdCancel, j, Command{}); !strings.Contains(res, "the kernel's judge for lane "+id) {
		t.Fatalf("cancel a judge: %q", res)
	}

	e.answer(j, worker.Judgement{Action: "fix", Confidence: "high", Reason: "a real bug",
		Subject: worker.JudgeSubject{Head: rv.StartAt, Occurrence: rv.ID},
		Items: []store.VerdictItem{{Ref: 1, Disposition: "must_fix", Note: "check the error first"},
			{Ref: 2, Disposition: "nit"}}})
	e.want(j, "closed")
	vs := e.verdicts(id)
	if len(vs) != 1 || vs[0].Tier != "cheap" || vs[0].Status != store.VerdictApplied || vs[0].JudgeLane != j ||
		vs[0].Model != devlane.DefaultCheapModel || vs[0].Adapter != "stub" || vs[0].Action != "fix" || len(vs[0].Items) != 2 ||
		vs[0].RunID != e.firstRun(id) {
		t.Fatalf("verdicts %+v", vs)
	}
	if got := e.moves(id); !reflect.DeepEqual(got, want) {
		t.Fatalf("the fix isn't today's path:\n got %v\nwant %v", got, want)
	}
	if fb := e.lane(id).Feedback; !strings.Contains(fb, "drops the error") || strings.Contains(fb, "rename it") ||
		!strings.Contains(fb, "The kernel's judge, which read the review, added:\n\n- finding 1: check the error first") {
		t.Fatalf("feedback %q", fb)
	}
	items, _, err := Attention(e.sv.S, e.clk.Now(), 600)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.Lane != nil && it.Lane.JudgeOf != "" {
			t.Fatalf("attention lists a judge: %+v", it)
		}
	}
}

// A cheap verdict below its action's floor goes up to the strong tier. If it
// agrees the verdict applies: proceed sends the head on past a blocking
// finding and marks it so. If not, neither applies and today's path runs.
func TestJudgePassUp(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		strong, note string
		fallback     bool
	}{
		{"proceed", "agrees with cheap verdict", false},
		{"fix", "disagrees with cheap verdict", true},
	} {
		e, id, rv := reviewFindings(t, judgeCaps, map[string][]string{ClassReviewDone: {"rule", "cheap", "strong"}}, blockingAndNit)
		sub := worker.JudgeSubject{Head: rv.StartAt, Occurrence: rv.ID}
		e.answer(id+"-j1", worker.Judgement{Action: "proceed", Confidence: "high", Subject: sub,
			Items: []store.VerdictItem{{Ref: 1, Disposition: "nit"}}})
		vs := e.verdicts(id)
		if len(vs) != 1 || vs[0].Status != store.VerdictPassedUp {
			t.Fatalf("verdicts %+v", vs)
		}
		spec, _ := worker.ParseJudgeSpec(e.lane(id + "-j2"))
		if spec.Tier != "strong" || spec.Model != devlane.DefaultStrongModel || spec.PassedUp != vs[0].ID {
			t.Fatalf("strong spec %+v", spec)
		}
		items := []store.VerdictItem{{Ref: 1, Disposition: "nit"}}
		if c.strong == "fix" {
			items[0].Disposition = "must_fix"
		}
		e.answer(id+"-j2", worker.Judgement{Action: c.strong, Confidence: "high", Subject: sub, Items: items})
		vs = e.verdicts(id)
		status := store.VerdictApplied
		if c.fallback {
			status = store.VerdictEscalated
		}
		if len(vs) != 2 || vs[1].Tier != "strong" || vs[1].Status != status || vs[1].Action != c.strong {
			t.Fatalf("verdicts %+v", vs)
		}
		if c.fallback {
			l := e.want(id, "running")
			if !strings.Contains(l.Feedback, "drops the error") || strings.Contains(l.Feedback, "rename it") {
				t.Fatalf("feedback %q", l.Feedback)
			}
		} else {
			l := e.want(id, "done")
			if l.ReviewedHead != rv.StartAt || l.ProceedVerdict != vs[1].ID ||
				!e.audited(id, "review_proceeded", fmt.Sprintf("verdict %d sent %s on past lane %s", vs[1].ID, rv.StartAt, rv.ID)) {
				t.Fatalf("lane %+v", l)
			}
		}
		if !e.audited(id, "judge_verdict", c.note) {
			t.Fatalf("%s: audit %+v", c.strong, e.judgeRows(id))
		}
		if fell := e.audited(id, "judge_fallback", "disagrees with cheap verdict"); fell != c.fallback {
			t.Fatalf("%s: fallback %v", c.strong, fell)
		}
	}
}

// The cheap tier marking a blocking finding a nit goes up too, as does low
// confidence.
func TestPassUpRules(t *testing.T) {
	sevs := []string{worker.SevBlocking, worker.SevNit}
	for _, c := range []struct {
		tier string
		jm   worker.Judgement
		want string
	}{
		{"cheap", worker.Judgement{Action: "fix", Confidence: "high", Items: []store.VerdictItem{{Ref: 1, Disposition: "must_fix"}}}, ""},
		{"cheap", worker.Judgement{Action: "fix", Confidence: "low"}, "low confidence"},
		{"cheap", worker.Judgement{Action: "rereview", Confidence: "high"}, "rereview needs the strong tier"},
		{"cheap", worker.Judgement{Action: "fix", Confidence: "high", Items: []store.VerdictItem{{Ref: 2, Disposition: "must_fix"},
			{Ref: 1, Disposition: "nit"}}}, "finding 1 is blocking, not a nit"},
		{"strong", worker.Judgement{Action: "proceed", Confidence: "high", Items: []store.VerdictItem{{Ref: 1, Disposition: "nit"}}}, ""},
		{"cheap", worker.Judgement{Action: "escalate", Confidence: "high"}, ""},
		{"cheap", worker.Judgement{Action: "fix", Confidence: "high", Items: []store.VerdictItem{{Ref: 0, Disposition: "nit"},
			{Ref: 1, Disposition: "must_fix"}}}, ""}, // a bad stored ref doesn't panic
	} {
		if got := passUp(c.tier, &c.jm, sevs); got != c.want {
			t.Errorf("%s %+v: %q, want %q", c.tier, c.jm, got, c.want)
		}
	}
}

// A judge's first turn can end before its MCP tools load, so its first idle
// check comes after JudgeIdleAfter, not IdleAfter. Later ones wait the full
// IdleAfter, for a server slow to connect.
func TestJudgeFirstNudgeIsQuick(t *testing.T) {
	t.Parallel()
	e, id, _ := reviewFindings(t, judgeCaps, map[string][]string{ClassReviewDone: {"rule", "cheap"}}, blockingAndNit)
	j := e.judgeRun(id + "-j1")
	if j == nil {
		t.Fatal("cheap judge never launched")
	}
	e.hook(j, adapter.HookBusy)
	e.hook(j, adapter.HookIdle)
	e.tick()
	e.clk.Add(e.sv.cfg.JudgeIdleAfter)
	e.tick()
	if s := j.Sent(); len(s) != 1 || s[0] != JudgeNudgeText {
		t.Fatalf("judge nudge after %ds: %q", e.sv.cfg.JudgeIdleAfter, s)
	}
	e.hook(j, adapter.HookBusy)
	e.hook(j, adapter.HookIdle)
	e.tick()
	e.clk.Add(e.sv.cfg.JudgeIdleAfter)
	e.tick()
	if s := j.Sent(); len(s) != 1 {
		t.Fatalf("second nudge came early: %q", s)
	}
	e.clk.Add(e.sv.cfg.IdleAfter)
	e.tick()
	if s := j.Sent(); len(s) != 2 {
		t.Fatalf("second nudge: %q", s)
	}

	// A worker's first idle check still waits the full IdleAfter.
	e = newEnv(t, judgeCaps, nil)
	e.submit("task")
	e.tick()
	w := e.launches(1)
	e.hook(w, adapter.HookBusy)
	e.hook(w, adapter.HookIdle)
	e.tick()
	e.clk.Add(e.sv.cfg.JudgeIdleAfter)
	e.tick()
	if s := w.Sent(); len(s) != 0 {
		t.Fatalf("worker nudged after %ds: %q", e.sv.cfg.JudgeIdleAfter, s)
	}
}

// An undecided cheap tier hands the decision to the strong tier; a judge
// still running at the deadline is closed, and the fallback stands.
func TestJudgeUndecidedThenDeadline(t *testing.T) {
	t.Parallel()
	e, id, rv := reviewFindings(t, judgeCaps, map[string][]string{ClassReviewDone: {"rule", "cheap", "strong"}}, blockingAndNit)
	e.answer(id+"-j1", worker.Judgement{Action: worker.Undecided, Subject: worker.JudgeSubject{Head: rv.StartAt,
		Occurrence: rv.ID}, Reason: "can't tell from the diff"})
	if vs := e.verdicts(id); len(vs) != 0 {
		t.Fatalf("undecided stored %+v", vs)
	}
	if !e.audited(id, "judge_started", "cheap tier undecided (lane "+id+"-j1); lane "+id+"-j2 judges on the strong tier") {
		t.Fatalf("audit %+v", e.judgeRows(id))
	}
	j2 := e.judgeRun(id + "-j2")
	if j2 == nil {
		t.Fatal("strong judge never launched")
	}
	e.hook(j2, adapter.HookBusy)
	e.hook(j2, adapter.HookIdle)
	e.tick()
	e.clk.Add(61)
	e.tick()
	if s := j2.Sent(); len(s) != 1 || s[0] != JudgeNudgeText {
		t.Fatalf("judge nudge %q", s)
	}
	var n int
	e.sv.S.DB.QueryRow(`SELECT COUNT(*) FROM events WHERE type = 'kernel.decide' AND lane_id LIKE '%-j%'`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d decisions raised about a judge", n)
	}
	e.clk.Add(DecideDeadline)
	e.tick()
	e.tick()
	e.want(id+"-j2", "closed")
	if alive(j2) {
		t.Fatal("judge outlived its deadline")
	}
	if !e.audited(id, "judge_fallback", "judge lane "+id+"-j2 (strong tier) ended closed with no verdict: deadline passed") {
		t.Fatalf("audit %+v", e.judgeRows(id))
	}
	if l := e.want(id, "running"); !strings.Contains(l.Feedback, "drops the error") {
		t.Fatalf("the fallback didn't return the lane: %+v", l)
	}
	if vs := e.verdicts(id); len(vs) != 0 {
		t.Fatalf("verdicts %+v", vs)
	}
}

// A harness that can't drop its tools or pick a model never runs a judge.
func TestJudgeLaunchRefused(t *testing.T) {
	t.Parallel()
	e, id, _ := reviewFindings(t, hooked, map[string][]string{ClassReviewDone: {"rule", "cheap"}}, blockingAndNit)
	e.tick()
	if r := e.judgeRun(id + "-j1"); r != nil {
		t.Fatalf("judge launched on %+v", r.Spec)
	}
	e.want(id+"-j1", "closed")
	if !e.audited(id, "judge_fallback", "(cheap tier) ended failed with no verdict: the harness can't pick a model") {
		t.Fatalf("audit %+v", e.judgeRows(id))
	}
	e.want(id, "running")
}

// copilotStub is a stub named copilot that reads screens as Copilot's adapter
// does.
type copilotStub struct{ *stub.Adapter }

func (copilotStub) Name() string { return copilot.Name }

func (copilotStub) LoginScreen(screen string) (string, bool) {
	return (&copilot.Adapter{}).LoginScreen(screen)
}

// A judge block that names Copilot runs its tiers there, on Copilot's names
// for the default models and with only the verdict tools. Copilot refuses a
// model with no hook, so the deadline reads why off the screen.
func TestJudgeOnCopilot(t *testing.T) {
	t.Parallel()
	cp := copilotStub{&stub.Adapter{Capability: judgeCaps}}
	// Launch grace normally comes after the deadline: the judge launches
	// after its decision is raised. Here both would fall on one tick.
	e := newEnv(t, hooked, func(c *Config) { c.Harnesses, c.LaunchGrace = []adapter.Adapter{cp}, 10*DecideDeadline })
	t.Cleanup(func() {
		for _, r := range cp.Launches() {
			r.Crash()
		}
	})
	e.repoChecks(devlane.RepoConfig{Judge: &devlane.JudgeConfig{Harness: copilot.Name,
		Classes: map[string]devlane.JudgeClass{ClassReviewDone: {Tiers: []string{"rule", "cheap"}}}}})
	id := e.submitReviewed("add a greeting")
	e.tick()
	_, rr := e.finish(id, e.launches(1), "a.txt")
	e.declare(rr, worker.Declaration{Kind: worker.Complete, Verdict: worker.VerdictChanges, Findings: blockingAndNit})
	e.tick()
	e.tick()
	j := id + "-j1"
	if spec, err := worker.ParseJudgeSpec(e.lane(j)); err != nil || spec.Model != "claude-haiku-5.5" {
		t.Fatalf("judge spec %+v %v", spec, err)
	}
	if e.judgeRun(j) != nil || len(cp.Launches()) != 1 {
		t.Fatalf("judge launched on the default harness, or not at all: %d on copilot", len(cp.Launches()))
	}
	r := cp.Launches()[0]
	if r.Spec.LaneID != j || r.Spec.Model != "claude-haiku-5.5" || !r.Spec.NoTools ||
		!reflect.DeepEqual(r.Spec.Tools, []string{"undecided", "fix", "proceed", "rereview", "escalate"}) {
		t.Fatalf("judge launch %+v", r.Spec)
	}

	cp.Screen = " ❯ Judge it.\n\n ✗ Execution failed: Model \"claude-haiku-5.5\" is not available.\n\n"
	e.clk.Add(DecideDeadline)
	e.tick()
	e.tick()
	e.want(j, "closed")
	if !e.audited(id, "judge_fallback", "(cheap tier) ended closed with no verdict: "+adapter.ModelUnavailable+
		": the screen says \"Execution failed: Model \\\"claude-haiku-5.5\\\" is not available.\"; deadline passed; "+
		"the cheap tier's model claude-haiku-5.5 isn't available") {
		t.Fatalf("audit %+v", e.judgeRows(id))
	}
	e.want(id, "running")

	// A block that names no harness runs on the supervisor's default, which
	// picks the default models too.
	d, did, _ := reviewFindingsWith(t, judgeCaps, func(c *Config) { c.Adapter = copilotStub{c.Adapter.(*stub.Adapter)} },
		map[string][]string{ClassReviewDone: {"rule", "cheap"}}, blockingAndNit)
	if r := d.judgeRun(did + "-j1"); r == nil || r.Spec.Model != "claude-haiku-5.5" {
		t.Fatalf("judge on the default copilot harness: %+v", r)
	}
}

// The factory's launch plan for a judge holds on a relaunch: a new empty
// dir in the run's own dir, its model and answer tools only, and a fresh
// session even on a harness that resumes.
func TestJudgeRelaunchStartsFresh(t *testing.T) {
	t.Parallel()
	e, id, _ := reviewFindings(t, judgeCaps, map[string][]string{ClassReviewDone: {"rule", "cheap", "strong"}}, blockingAndNit)
	j := id + "-j1"
	r1 := e.judgeRun(j)
	if r1 == nil {
		t.Fatal("judge never launched")
	}
	e.hook(r1, adapter.HookBusy)
	e.tick()
	crash(t, r1)
	e.tick()
	e.tick()
	e.clk.Add(60)
	e.tick()
	var r2 *stub.Run
	for _, r := range e.ad.Launches() {
		if r.Spec.LaneID == j && r.Spec.Incarnation == 2 {
			r2 = r
		}
	}
	if r2 == nil {
		t.Fatal("judge not relaunched")
	}
	s := r2.Spec
	if s.Resume || s.HarnessSessionID == r1.Spec.HarnessSessionID || s.Worktree != filepath.Join(s.RunDir, "work") ||
		!exists(s.Worktree) || s.Prompt != e.lane(j).Task || s.Model != devlane.DefaultCheapModel || !s.NoTools ||
		!reflect.DeepEqual(s.Tools, r1.Spec.Tools) {
		t.Fatalf("judge relaunch %+v", s)
	}
}

// With severities and no blocking finding the review counts as approved.
func TestReviewNonBlockingDelivers(t *testing.T) {
	t.Parallel()
	e, id, rv := reviewFindings(t, hooked, map[string][]string{ClassReviewDone: {"rule"}}, nitsOnly)
	e.tick()
	l := e.want(id, "done")
	if l.ReviewedHead != rv.StartAt || l.Feedback != "" {
		t.Fatalf("lane %+v", l)
	}
	if !e.audited(id, "review_nonblocking", "found nothing blocking in") {
		t.Fatal("no review_nonblocking audit")
	}
	// should_fix and nit: the rule tier is undecided, and with no model tier
	// the fallback stands.
	if rows := e.judgeRows(id); len(rows) != 1 || rows[0].Action != "judge_fallback" || len(e.verdicts(id)) != 0 {
		t.Fatalf("judge rows %+v", rows)
	}
}

// A judge has no tools to read a brief file, so however long its input, its
// prompt fits on the command line, each section cut at a line and fenced.
func TestJudgePromptFits(t *testing.T) {
	t.Parallel()
	e := newEnv(t, judgeCaps, nil)
	e.judgeTiers(map[string][]string{ClassReviewDone: {"rule", "cheap"}})
	id := e.submitReviewed(strings.Repeat("a long pasted task line\n", 20000))
	e.tick()
	r := e.launches(1)
	for i := 0; i < 1500; i++ { // a --stat far over its cap
		os.WriteFile(filepath.Join(r.Spec.Worktree, fmt.Sprintf("file-with-a-long-name-%04d.txt", i)),
			[]byte(strings.Repeat("x\n", 30)), 0o644)
	}
	_, rr := e.finish(id, r, "a.txt")
	fs := []store.Finding{{Text: "drops the error", Severity: worker.SevBlocking}}
	for i := 0; i < 200; i++ {
		fs = append(fs, store.Finding{Text: strings.Repeat("a nit ", 150), Severity: worker.SevNit})
	}
	e.declare(rr, worker.Declaration{Kind: worker.Complete, Verdict: worker.VerdictChanges, Findings: fs})
	e.tick()
	e.tick()
	j := e.judgeRun(id + "-j1")
	if j == nil {
		t.Fatal("judge never launched")
	}
	p := j.Spec.Prompt
	if len(p) > term.MaxArgPrompt || strings.Count(p, "more bytes not shown)") != 4 || !strings.Contains(p, "## Answer") {
		t.Fatalf("prompt of %d bytes, %d sections cut", len(p), strings.Count(p, "more bytes not shown)"))
	}
	for _, line := range strings.Split(p, "\n") {
		if strings.HasPrefix(line, "a long pasted") || strings.HasPrefix(line, " file-with") || strings.HasPrefix(line, "+x") {
			t.Fatalf("unfenced line %q", line)
		}
	}
}

// Every line break a terminal or model would honour gets its own mark, and a
// cut inside a line keeps whole runes.
func TestSection(t *testing.T) {
	var b strings.Builder
	section(&b, "T", "one\rtwo\u2028three\r\nfour", 100)
	if got := b.String(); got != "T:\n| one\n| two\n| three\n| four\n\n" {
		t.Fatalf("%q", got)
	}
	b.Reset()
	section(&b, "T", strings.Repeat("é", 10), 7)
	if got := b.String(); got != "T:\n| éé\n(cut here: 16 more bytes not shown)\n\n" {
		t.Fatalf("%q", got)
	}
}
