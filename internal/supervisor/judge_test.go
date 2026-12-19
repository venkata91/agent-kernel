package supervisor

import (
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

func (e *env) judge() {
	e.t.Helper()
	e.repoChecks(devlane.RepoConfig{Judge: &devlane.JudgeConfig{}})
}

// moves lists a lane's audit trail without the judge's rows, oldest first.
// Lane ids and times differ between runs, so details are left out.
func (e *env) moves(id string) []string {
	e.t.Helper()
	rows, err := store.AuditLog(e.sv.S.DB, id, 1000)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for i := len(rows) - 1; i >= 0; i-- {
		if a := rows[i]; !strings.HasPrefix(a.Action, "judge_") {
			out = append(out, a.Action+" "+a.Before+">"+a.After)
		}
	}
	return out
}

func (e *env) judgeRows(id string) []store.AuditRow {
	e.t.Helper()
	rows, err := store.AuditLog(e.sv.S.DB, id, 1000)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []store.AuditRow
	for i := len(rows) - 1; i >= 0; i-- {
		if strings.HasPrefix(rows[i].Action, "judge_") {
			out = append(out, rows[i])
		}
	}
	return out
}

func (e *env) verdicts(id string) []store.Verdict {
	e.t.Helper()
	vs, err := store.Verdicts(e.sv.S.DB, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return vs
}

func (e *env) decides() int {
	e.t.Helper()
	var n int
	if err := e.sv.S.DB.QueryRow(`SELECT COUNT(*) FROM events WHERE type = 'kernel.decide'`).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// scrub drops what differs between two runs of a scenario from s.
func (e *env) scrub(s string, lanes ...string) string {
	s = strings.ReplaceAll(s, e.tmp, "TMP")
	for i, id := range lanes {
		s = strings.ReplaceAll(s, id, "LANE"+strconv.Itoa(i))
	}
	return s
}

// trace is what a scenario did, for comparing it with and without a judge.
type trace struct {
	moves, reviewMoves []string
	launches           int
	feedback, prompt   string
	sent               []string
}

func reviewChanges(t *testing.T, judge bool) (*env, string, *store.Lane, trace) {
	e := newEnv(t, hooked, nil)
	if judge {
		e.judge()
	}
	id := e.submitReviewed("add a greeting")
	e.tick()
	rv, rr := e.finish(id, e.launches(1), "a.txt")
	e.declare(rr, worker.Declaration{Kind: worker.Complete, Verdict: worker.VerdictChanges, Note: "a.txt lacks a newline check"})
	e.tick()
	e.tick()
	l := e.want(id, "running")
	r2 := e.launches(3)
	return e, id, rv, trace{moves: e.moves(id), reviewMoves: e.moves(rv.ID), launches: len(e.ad.Launches()),
		feedback: e.scrub(l.Feedback, id, rv.ID), prompt: e.scrub(r2.Spec.Prompt, id, rv.ID)}
}

// With a judge block the lane waits on the decision, and the rule tier's fix
// takes the path today's code takes.
func TestJudgeReviewDoneRule(t *testing.T) {
	parallelForgeTest(t)
	off, offID, _, want := reviewChanges(t, false)
	if n := off.decides(); n != 0 || len(off.verdicts(offID)) != 0 || len(off.judgeRows(offID)) != 0 ||
		off.audited(offID, "review_held", "") {
		t.Fatalf("no judge block, yet %d decisions, verdicts %+v", n, off.verdicts(offID))
	}

	e, id, rv, got := reviewChanges(t, true)
	if !e.audited(id, "review_held", "lane "+rv.ID+" asked for changes in "+rv.StartAt) {
		t.Fatalf("moves %v", got.moves)
	}
	got.moves = slices.DeleteFunc(got.moves, func(m string) bool { return strings.HasPrefix(m, "review_held ") })
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the rule tier's fix isn't today's path:\n got %+v\nwant %+v", got, want)
	}
	vs := e.verdicts(id)
	if len(vs) != 1 {
		t.Fatalf("verdicts %+v", vs)
	}
	v := vs[0]
	wantItems := []store.VerdictItem{{Ref: 1, Disposition: "must_fix"}}
	if v.Class != ClassReviewDone || v.Tier != "rule" || v.Action != "fix" || v.Status != store.VerdictApplied ||
		v.SubjectHead != rv.StartAt || v.SubjectOccurrence != rv.ID || v.Confidence != "high" ||
		v.Reason != "every finding is blocking" || !reflect.DeepEqual(v.Items, wantItems) || v.JudgeLane != "" {
		t.Fatalf("verdict %+v", v)
	}
	ev, err := store.GetEvent(e.sv.S.DB, v.EventID)
	if err != nil || ev.Type != "kernel.decide" || !strings.HasPrefix(ev.Result, "returned to the worker: the judge sent back") ||
		ev.DedupKey != "decide:review_done:"+id+":"+rv.ID {
		t.Fatalf("decide event %+v: %v", ev, err)
	}
	rows := e.judgeRows(id)
	if len(rows) != 1 || rows[0].Detail != "review_done verdict "+strconv.FormatInt(v.ID, 10)+
		" (applied, rule tier): fix; occurrence "+rv.ID+" at "+rv.StartAt {
		t.Fatalf("judge rows %+v", rows)
	}
}

func stuckThenPark(t *testing.T, judge bool) (*env, string, trace) {
	e := newEnv(t, hooked, nil)
	if judge {
		e.judge()
	}
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	e.hook(r1, adapter.HookBusy)
	e.hook(r1, adapter.HookIdle)
	e.tick()
	e.clk.Add(61)
	e.tick()
	e.hook(r1, adapter.HookBusy)
	e.hook(r1, adapter.HookIdle)
	e.tick()
	e.clk.Add(61)
	e.tick()
	e.want(id, "running")
	e.clk.Add(61)
	e.tick()
	e.want(id, "parked/stale")
	return e, id, trace{moves: e.moves(id), launches: len(e.ad.Launches()), sent: r1.Sent()}
}

// With the rule tier alone, a worker_stuck decision falls back to the ladder.
func TestJudgeWorkerStuckRuleOnly(t *testing.T) {
	parallelForgeTest(t)
	off, offID, want := stuckThenPark(t, false)
	if n := off.decides(); n != 0 || len(off.judgeRows(offID)) != 0 {
		t.Fatalf("no judge block, yet %d decisions", n)
	}
	e, id, got := stuckThenPark(t, true)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the judge changed today's path:\n got %+v\nwant %+v", got, want)
	}
	if len(want.sent) != 2 {
		t.Fatalf("sent %q", want.sent)
	}
	// Two nudges and the park: three idle checks, each its own occurrence.
	rows := e.judgeRows(id)
	if len(rows) != 3 {
		t.Fatalf("judge rows %+v", rows)
	}
	const head, mid = "worker_stuck, occurrence ", ": rule tier undecided; fallback: "
	seen := map[string]bool{}
	for i, a := range rows {
		key, ok := strings.CutPrefix(a.Detail, head)
		key, step, ok2 := strings.Cut(key, mid)
		if a.Action != "judge_fallback" || !ok || !ok2 || (i < 2) != (step == "nudged") ||
			i == 2 && !strings.HasPrefix(step, "parked: idle without reporting after 2 nudges") ||
			!strings.HasPrefix(key, "idle:"+strconv.FormatInt(a.RunID, 10)+":") || seen[key] {
			t.Fatalf("judge row %+v", a)
		}
		seen[key] = true
	}
	if vs := e.verdicts(id); len(vs) != 0 {
		t.Fatalf("an undecided rule tier stored verdicts %+v", vs)
	}
}

func askQuestion(t *testing.T, judge bool) (*env, string, trace) {
	e := newEnv(t, hooked, nil)
	if judge {
		e.judge()
	}
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	e.hook(r1, adapter.HookBusy)
	e.declare(r1, worker.Declaration{Kind: worker.NeedsDecision, Question: "Which API?", Options: []string{"v1", "v2"},
		Recommendation: "v2"})
	e.tick()
	e.want(id, "parked/decision")
	qs, _ := store.Decisions(e.sv.S.DB, id, true)
	if len(qs) != 1 {
		t.Fatalf("open decisions %+v", qs)
	}
	if res := e.send(CmdAnswer, id, Command{Answer: "use v2"}); res != "answered; lane requeued" {
		t.Fatalf("answer: %q", res)
	}
	e.want(id, "running")
	return e, id, trace{moves: e.moves(id), launches: len(e.ad.Launches()), prompt: e.scrub(e.launches(2).Spec.Prompt, id),
		sent: r1.Sent()}
}

// With the rule tier alone, a worker question isn't held and waits for the
// captain as today.
func TestJudgeWorkerQuestionRuleOnly(t *testing.T) {
	parallelForgeTest(t)
	off, offID, want := askQuestion(t, false)
	if n := off.decides(); n != 0 || len(off.judgeRows(offID)) != 0 {
		t.Fatalf("no judge block, yet %d decisions", n)
	}
	e, id, got := askQuestion(t, true)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the judge changed today's path:\n got %+v\nwant %+v", got, want)
	}
	qs, _ := store.Decisions(e.sv.S.DB, id, false)
	if len(qs) != 1 || qs[0].Status != "answered" || qs[0].Answer != "use v2" {
		t.Fatalf("decisions %+v", qs)
	}
	rows := e.judgeRows(id)
	occ := strconv.FormatInt(qs[0].ID, 10)
	if len(rows) != 1 || rows[0].Action != "judge_fallback" || rows[0].Before != rows[0].After ||
		rows[0].Detail != "worker_question, occurrence "+occ+": rule tier undecided; fallback: the question waits for the captain" {
		t.Fatalf("judge rows %+v", rows)
	}
	if vs := e.verdicts(id); len(vs) != 0 {
		t.Fatalf("verdicts %+v", vs)
	}
}

// stepUntil handles pending events one at a time until cond holds, as a
// supervisor that stops between them would.
func (e *env) stepUntil(cond func() bool) {
	e.t.Helper()
	for i := 0; i < 50 && !cond(); i++ {
		if err := e.sv.drain(1); err != nil {
			e.t.Fatal(err)
		}
	}
	if !cond() {
		e.t.Fatal("condition never held")
	}
}

// A verdict given after the decision's deadline, here by a supervisor that
// was down, is stored late and the fallback applies (rule 9).
func TestJudgeLateVerdict(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	e.judge()
	id := e.submitReviewed("add a greeting")
	e.tick()
	rv, rr := e.finish(id, e.launches(1), "a.txt")
	e.declare(rr, worker.Declaration{Kind: worker.Complete, Verdict: worker.VerdictChanges, Note: "a.txt lacks a newline check"})
	e.stepUntil(func() bool { return e.lane(id).VerifyStep == StepJudge })
	if e.decides() != 1 {
		t.Fatalf("%d decisions", e.decides())
	}
	e.clk.Add(DecideDeadline + 1)
	e.tick()
	vs := e.verdicts(id)
	if len(vs) != 1 || vs[0].Status != store.VerdictLate || vs[0].SubjectOccurrence != rv.ID {
		t.Fatalf("verdicts %+v", vs)
	}
	if ev, _ := store.GetEvent(e.sv.S.DB, vs[0].EventID); !strings.HasPrefix(ev.Result,
		"review_done: the verdict came after the deadline; fallback: returned to the worker: review by lane "+rv.ID) {
		t.Fatalf("result %q", ev.Result)
	}
	l := e.want(id, "running")
	if !strings.Contains(l.Feedback, "a.txt lacks a newline check") || strings.Contains(l.Feedback, "judge") {
		t.Fatalf("feedback %q", l.Feedback)
	}
}

func TestJudgeRejectsBadDecisions(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	for key, c := range map[string]struct {
		lane string
		p    any
		want string
	}{
		"class": {id, decidePayload{Class: "merge", Occurrence: "x", Deadline: e.clk.Now() + 60}, `rejected: unknown decision class "merge"`},
		"lane":  {"nope", decidePayload{Class: ClassWorkerStuck, Occurrence: "x", Deadline: e.clk.Now() + 60}, `rejected: no lane "nope"`},
		"json":  {id, `{"class": 1}`, "rejected: bad payload"},
	} {
		evID, _, err := store.InsertEvent(e.sv.S.DB, e.clk.Now(), store.NewEvent{Source: "kernel", Type: "kernel.decide",
			LaneID: c.lane, DedupKey: "decide:" + key, Payload: c.p})
		if err != nil {
			t.Fatal(err)
		}
		e.tick()
		if ev, _ := store.GetEvent(e.sv.S.DB, evID); ev.Status != "done" || !strings.HasPrefix(ev.Result, c.want) {
			t.Fatalf("%s: event %+v", key, ev)
		}
	}
	if vs := e.verdicts(id); len(vs) != 0 || len(e.judgeRows(id)) != 0 {
		t.Fatalf("verdicts %+v", vs)
	}
}

// Unreadable repo settings raise nothing and leaves today's path alone.
func TestJudgeBadRepoConfig(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submitReviewed("x")
	e.tick()
	_, rr := e.finish(id, e.launches(1), "a.txt")
	e.repoChecks(devlane.RepoConfig{})
	if err := store.SetRepoConfig(e.sv.S.DB, e.repo, "{"); err != nil {
		t.Fatal(err)
	}
	e.declare(rr, worker.Declaration{Kind: worker.Complete, Verdict: worker.VerdictChanges, Note: "wrong"})
	e.tick()
	e.tick()
	e.want(id, "running")
	if n := e.decides(); n != 0 {
		t.Fatalf("%d decisions", n)
	}
}

func TestReviewRule(t *testing.T) {
	for _, c := range []struct {
		sev    []string
		action string
		disp   string
	}{
		{[]string{"blocking"}, "fix", "must_fix"},
		{[]string{"blocking", "blocking"}, "fix", "must_fix"},
		{[]string{"nit", "nit"}, "proceed", "nit"},
		{[]string{"blocking", "nit"}, "", ""},
		{[]string{"should_fix"}, "", ""},
		{nil, "", ""},
	} {
		v, ok := reviewRule(c.sev)
		if ok != (c.action != "") || v.Action != c.action {
			t.Fatalf("%v: %+v %v", c.sev, v, ok)
		}
		if !ok {
			continue
		}
		if len(v.Items) != len(c.sev) || v.Confidence != "high" {
			t.Fatalf("%v: %+v", c.sev, v)
		}
		for i, it := range v.Items {
			if it.Ref != i+1 || it.Disposition != c.disp {
				t.Fatalf("%v: items %+v", c.sev, v.Items)
			}
		}
	}
	sv := &Supervisor{}
	for _, class := range []string{ClassWorkerStuck, ClassWorkerQuestion} {
		if _, ok, err := sv.ruleTier(decision{p: decidePayload{Class: class}}); ok || err != nil {
			t.Fatalf("rule tier decided %s: %v", class, err)
		}
	}
}
