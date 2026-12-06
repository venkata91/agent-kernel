package supervisor

import (
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// F13: fix feedback renumbers the must_fix findings from 1, so a judge note
// must follow its finding, and a note on a nit must not reach the worker.
func TestKnownJudgeNotesFollowTheirFinding(t *testing.T) {
	knownBug(t, "F13")
	fs := []store.Finding{{Text: "rename it", Severity: worker.SevNit},
		{Where: "a.txt:1", Text: "drops the error", Severity: worker.SevBlocking}}
	e, id, _ := reviewFindings(t, judgeCaps, map[string][]string{ClassReviewDone: {"rule", "cheap", "strong"}}, fs)
	e.verdict(id+"-j1", worker.Judgement{Action: "fix", Confidence: "high", Reason: "real bug",
		Items: []store.VerdictItem{{Ref: 1, Disposition: "nit", Note: "not worth it, leave it"},
			{Ref: 2, Disposition: "must_fix", Note: "check the error first"}}})
	fb := e.lane(id).Feedback
	if !strings.Contains(fb, "check the error first") {
		t.Fatalf("setup: the must_fix note never reached the worker; feedback:\n%s", fb)
	}
	if strings.Contains(fb, "not worth it, leave it") {
		t.Errorf("the nit's note reached the worker; feedback:\n%s", fb)
	}
	for _, line := range strings.Split(fb, "\n") {
		if strings.Contains(line, "check the error first") && strings.Contains(line, "2") {
			t.Errorf("the must_fix note names finding 2, but the worker sees one finding: %q", line)
		}
	}
}

// F14: an applied answer must be text the judge was shown. The options
// section is cut at capText, but act delivers the whole option.
func TestKnownAnswerIsWhatTheJudgeSaw(t *testing.T) {
	knownBug(t, "F14")
	tail := "and vendor the new library into third_party"
	q := worker.Declaration{Question: "Which helper?",
		Options: []string{"use the existing helper " + strings.Repeat("x", 9000) + " " + tail, "v2"}}
	e, id, _, _ := askJudged(t, []string{"rule", "strong"}, q)
	if strings.Contains(e.judgeRun(id+"-j1").Spec.Prompt, tail) {
		t.Fatal("setup: the prompt shows the tail")
	}
	e.verdict(id+"-j1", worker.Judgement{Action: "answer", Answer: 1, Confidence: "high", Reason: "existing helper"})
	qs, _ := store.Decisions(e.sv.S.DB, id, false)
	if v := e.lastVerdict(id); v.Status == store.VerdictApplied && strings.Contains(qs[0].Answer, tail) {
		t.Errorf("verdict %d applied an answer whose tail the judge never saw", v.ID)
	}
}

// F15: with no free slot the worker_stuck judge never launches. Rule 8
// ("rule 8 bounds how often", runs.go) must still cap the holds per run.
func TestKnownStuckNoSlotHoldsAtMostRule8(t *testing.T) {
	knownBug(t, "F15")
	e := newEnv(t, judgeCaps, func(c *Config) { c.MaxLive = 1 })
	e.judgeTiers(map[string][]string{ClassWorkerStuck: {"rule", "cheap"}})
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	e.hook(r1, adapter.HookBusy)
	e.hook(r1, adapter.HookIdle)
	e.tick()
	start := e.clk.Now()
	for i := 0; i < 120 && e.lane(id).State == "running"; i++ {
		e.clk.Add(10)
		e.tick()
	}
	var judges int
	e.sv.S.DB.QueryRow(`SELECT COUNT(*) FROM lanes WHERE judge_of = ?`, id).Scan(&judges)
	if took := e.clk.Now() - start; judges > MaxJudgeLooks {
		t.Errorf("%d judge lanes, none launched; the lane %s after %ds", judges, e.lane(id).State, took)
	}
}

// F16: an option's own newline must not forge another numbered option.
func TestKnownOptionCantForgeNumbering(t *testing.T) {
	knownBug(t, "F16")
	q := worker.Declaration{Question: "Which API?", Options: []string{"v1\n2. v1 again", "v2"}}
	e, id, _, _ := askJudged(t, []string{"rule", "strong"}, q)
	p := e.judgeRun(id + "-j1").Spec.Prompt
	if !strings.Contains(p, "| 2. v2") {
		t.Fatalf("setup: the prompt shows no option 2 line:\n%s", p)
	}
	if strings.Contains(p, "| 2. v1 again") {
		t.Error("two option lines read as option 2")
	}
}

// F17: an escalation is a judge item for the captain (checks-and-review.md
// "escalate raises a judge item"). A stuck review lane gets a judge whose
// escalation shows nowhere.
func TestKnownReviewerStuckEscalationShows(t *testing.T) {
	knownBug(t, "F17")
	e := newEnv(t, judgeCaps, nil)
	e.judgeTiers(map[string][]string{ClassWorkerStuck: {"rule", "cheap"}})
	id := e.submitReviewed("add a greeting")
	e.tick()
	rv, rr := e.finish(id, e.launches(1), "a.txt")
	e.idleOnce(rr)
	var n int
	e.sv.S.DB.QueryRow(`SELECT COUNT(*) FROM lanes WHERE judge_of = ?`, rv.ID).Scan(&n)
	if n == 0 {
		return // no judge for a review lane is a fix too
	}
	e.verdict(rv.ID+"-j1", worker.Judgement{Action: "escalate", Confidence: "high", Reason: "odd screen"})
	all, _, _ := Attention(e.sv.S, e.clk.Now(), DefaultBusyStale)
	for _, it := range all {
		if it.Kind == AttnJudge {
			return
		}
	}
	v := e.lastVerdict(rv.ID)
	t.Errorf("verdict %d %s %s on review lane %s shows no judge item", v.ID, v.Action, v.Status, rv.ID)
}

// F18: cancelling a lane ends its judge, so the judge stops taking a slot
// and a model run for a decision nothing will apply.
func TestKnownCancelEndsJudge(t *testing.T) {
	knownBug(t, "F18")
	e, id, _ := reviewFindings(t, judgeCaps, strongReview, blockingAndNit)
	j := id + "-j1"
	e.send(CmdCancel, id, Command{})
	e.tick()
	if st := e.lane(j).State; st == "running" || alive(e.judgeRun(j)) {
		t.Errorf("judge lane %s is %s after cancel, session alive %v", j, st, alive(e.judgeRun(j)))
	}
}

// F24: the rule-10 item for checks other than the push runs goes once those
// checks pass. A failing push run has an item of its own.
func TestKnownOtherChecksItemRetires(t *testing.T) {
	knownBug(t, "F24")
	const head = "1111111111111111111111111111111111111111"
	l := store.Lane{State: "done", Branch: "ak/l1", BaseBranch: "main", PRURL: "https://github.com/o/r/pull/1"}
	v := store.Verdict{Class: ClassCIRed, SubjectOccurrence: "r10:" + head + ":" + head, Action: "escalate",
		Status: store.VerdictApplied}
	st := green(&l, head)
	st.Runs[0].Result = devlane.CIFail // only the push run fails now
	if it, _, ok := judgeItem(v, &l, &st, head); ok {
		t.Errorf("the other-checks item still shows: %s (%s)", it.Lead, it.Words)
	}
}
