package supervisor

import (
	"errors"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// A cheap verdict that would go up, given at the deadline or after it,
// starts no tier: at the deadline it is stored passed up, after it late,
// and the fallback runs either way.
func TestMutxVerdictAtDeadline(t *testing.T) {
	for _, c := range []struct {
		after  int64
		status string
	}{{DecideDeadline, store.VerdictPassedUp}, {DecideDeadline + 1, store.VerdictLate}} {
		e, id, _ := reviewFindings(t, judgeCaps, map[string][]string{ClassReviewDone: {"rule", "cheap", "strong"}}, blockingAndNit)
		e.clk.Add(c.after)
		e.verdict(id+"-j1", worker.Judgement{Action: "proceed", Confidence: "high",
			Items: []store.VerdictItem{{Ref: 1, Disposition: "nit"}}})
		if v := e.lastVerdict(id); v.Status != c.status || v.Tier != "cheap" {
			t.Fatalf("+%d: verdict %+v", c.after, v)
		}
		if _, err := store.GetLane(e.sv.S.DB, id+"-j2"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("+%d: a tier started at the deadline: %v", c.after, err)
		}
		if l := e.want(id, "running"); !strings.Contains(l.Feedback, "drops the error") {
			t.Fatalf("+%d: feedback %q", c.after, l.Feedback)
		}
	}
}

// A class that lists no rule tier goes straight to its first model tier.
func TestMutxNoRuleTier(t *testing.T) {
	e, id, _ := reviewFindings(t, judgeCaps, map[string][]string{ClassReviewDone: {"cheap"}}, blockingAndNit)
	if l := e.want(id, "verifying"); l.VerifyStep != StepJudge {
		t.Fatalf("lane %+v doesn't wait on the judge", l)
	}
	if _, err := store.GetLane(e.sv.S.DB, id+"-j1"); err != nil {
		t.Fatalf("no cheap judge: %v; audit %+v", err, e.judgeRows(id))
	}
	spec, err := worker.ParseJudgeSpec(e.lane(id + "-j1"))
	if err != nil || spec.Tier != "cheap" || spec.PassedUp != 0 {
		t.Fatalf("spec %+v: %v", spec, err)
	}
	if !e.audited(id, "judge_started", "no rule tier; lane "+id+"-j1 judges on the cheap tier") {
		t.Fatalf("audit %+v", e.judgeRows(id))
	}
}

// An undecided tier hands on a fresh decision: the next tier's verdict
// applies on its own. A judge closed at its deadline has its run ended.
func TestMutxUndecidedHandsOn(t *testing.T) {
	e, id, rv := reviewFindings(t, judgeCaps, map[string][]string{ClassReviewDone: {"rule", "cheap", "strong"}}, blockingAndNit)
	sub := worker.JudgeSubject{Head: rv.StartAt, Occurrence: rv.ID}
	e.answer(id+"-j1", worker.Judgement{Action: worker.Undecided, Subject: sub})
	e.answer(id+"-j2", worker.Judgement{Action: "fix", Confidence: "high", Subject: sub,
		Items: []store.VerdictItem{{Ref: 1, Disposition: "must_fix"}}})
	if v := e.lastVerdict(id); v.Tier != "strong" || v.Status != store.VerdictApplied || v.Action != "fix" {
		t.Fatalf("verdict %+v", v)
	}
	e.want(id, "running")

	e, id, rv = reviewFindings(t, judgeCaps, map[string][]string{ClassReviewDone: {"rule", "cheap", "strong"}}, blockingAndNit)
	e.answer(id+"-j1", worker.Judgement{Action: worker.Undecided, Subject: worker.JudgeSubject{Head: rv.StartAt, Occurrence: rv.ID}})
	j2 := e.judgeRun(id + "-j2")
	if j2 == nil {
		t.Fatal("strong judge never launched")
	}
	run := e.lane(id + "-j2").CurrentRunID
	e.clk.Add(DecideDeadline)
	e.tick()
	e.tick()
	e.want(id+"-j2", "closed")
	if r := e.run(run); r.Phase != store.PhaseExited || r.EndCause != "deadline passed" {
		t.Fatalf("judge run %+v", r)
	}
}
