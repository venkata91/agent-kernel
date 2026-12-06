package supervisor

import (
	"os"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// knownBug skips a test that pins a defect from the T1.1 adversarial review
// until it is fixed. Each test's comment says what is wrong.
// AK_KNOWN_BUGS=1 runs it.
func knownBug(t *testing.T, ref string) {
	t.Helper()
	if os.Getenv("AK_KNOWN_BUGS") == "" {
		t.Skipf("known bug %s, ak-adversarial report; AK_KNOWN_BUGS=1 runs it", ref)
	}
}

// F1: overruling a blocking finding is the strong tier's call only
// (judge-lane.md:86). A cheap fix that leaves one out must not drop it.
func TestKnownCheapFixKeepsEveryBlockingFinding(t *testing.T) {
	knownBug(t, "F1")
	fs := []store.Finding{
		{Where: "a.txt:1", Text: "drops the error", Severity: worker.SevBlocking},
		{Where: "a.txt:2", Text: "leaks the handle", Severity: worker.SevBlocking},
		{Text: "rename it", Severity: worker.SevNit}}
	e, id, _ := reviewFindings(t, judgeCaps, map[string][]string{ClassReviewDone: {"rule", "cheap"}}, fs)
	e.verdict(id+"-j1", worker.Judgement{Action: "fix", Confidence: "high",
		Items: []store.VerdictItem{{Ref: 2, Disposition: "must_fix"}}})
	if l := e.want(id, "running"); !strings.Contains(l.Feedback, "drops the error") {
		v := e.lastVerdict(id)
		t.Errorf("%s verdict %s dropped blocking finding 1; feedback:\n%s", v.Tier, v.Status, l.Feedback)
	}
}

// F3: listing a forge class in classes, as judge-lane.md's example does,
// must not turn off every model tier and review severities.
func TestKnownForgeClassInClasses(t *testing.T) {
	knownBug(t, "F3")
	e := newEnv(t, judgeCaps, nil)
	e.judgeTiers(map[string][]string{ClassReviewDone: {"rule", "cheap", "strong"},
		ClassWorkerQuestion: {"rule", "strong"}, ClassCIRed: {"rule"}})
	l := &store.Lane{ID: "x", Repo: e.repo}
	if !e.sv.modelTiers(l, ClassReviewDone) || !e.sv.judgeConfig(l).Severities() {
		t.Error("ci_red in classes turned off the model tiers and severities")
	}
}

// F7: a worker_stuck item retires when what it's about no longer holds
// (judge-lane.md:290-292): here the worker finished and the lane is done.
func TestKnownStuckItemRetires(t *testing.T) {
	knownBug(t, "F7")
	e, id, r1 := stuckJudged(t)
	e.verdict(id+"-j1", worker.Judgement{Action: "escalate", Confidence: "high", Reason: "odd screen"})
	e.commit(r1, "a.txt")
	e.declare(r1, worker.Declaration{Kind: worker.Complete, Note: "did a.txt"})
	for i := 0; i < 6; i++ {
		e.tick()
	}
	if items := e.items(id, AttnJudge); len(items) != 0 {
		t.Errorf("lane %s still shows %d stuck item(s)", e.lane(id).State, len(items))
	}
}

// F8: with its PR open, an ended lane's item stays (judge-lane.md:301,:305),
// for a closed or cancelled lane as for a failed one.
func TestKnownEndedLaneOpenPRKeepsItem(t *testing.T) {
	knownBug(t, "F8")
	for _, state := range []string{"failed", "closed", "cancelled"} {
		e, id, _ := reviewFindings(t, judgeCaps, map[string][]string{ClassReviewDone: {"rule", "cheap"}}, blockingAndNit)
		e.verdict(id+"-j1", worker.Judgement{Action: "escalate", Confidence: "high", Reason: "needs a person"})
		if _, err := e.sv.S.DB.Exec(`UPDATE lanes SET state = ?, pr_url = 'https://github.com/o/r/pull/1' WHERE id = ?`,
			state, id); err != nil {
			t.Fatal(err)
		}
		if n := len(e.items(id, AttnJudge)); n != 1 {
			t.Errorf("%s lane with an open PR: %d judge items, want 1", state, n)
		}
	}
}

// F9: once the reviewer's latest review is dismissed, no changes request of
// theirs shows next to merge_ready.
func TestKnownDismissedRequestStaysGone(t *testing.T) {
	knownBug(t, "F9")
	e, pf := newForgeEnv(t)
	e.forgeOn(true)
	l, head := e.delivered()
	st := green(l, head)
	st.Author = "me"
	st.Reviews = []devlane.PRReview{{ID: 1, Author: "a", State: "CHANGES_REQUESTED", CommitID: head, Body: "fix x"},
		{ID: 2, Author: "a", State: "CHANGES_REQUESTED", CommitID: head, Body: "fix y"}}
	pf.set(l.PRURL, st)
	e.forgeTick()
	if !strings.Contains(strings.Join(itemText(e.forgeItems()), "\n"), "requesting changes") {
		t.Fatalf("setup: no item names the open changes requests: %q", itemText(e.forgeItems()))
	}
	st.Reviews[1].State = "DISMISSED"
	pf.set(l.PRURL, st)
	e.clk.Add(e.sv.cfg.ForgeEvery)
	e.forgeTick()
	ready, asked := false, false
	for _, it := range e.forgeItems() {
		ready = ready || it.Kind == AttnMergeReady
		asked = asked || strings.Contains(it.Note().Text, "requesting changes")
	}
	if ready && asked {
		t.Errorf("merge_ready and a changes request show together: %q", itemText(e.forgeItems()))
	}
}

// F10: a new failure on a head the user was told is ready to merge reaches
// the user as something new.
func TestKnownSecondFailureSameHeadIsNew(t *testing.T) {
	knownBug(t, "F10")
	e, pf := newForgeEnv(t)
	e.forgeOn(true)
	l, head := e.delivered()
	st := green(l, head)
	st.Checks = []devlane.CICheck{{Name: "X", AppID: 9, App: "ci", Result: devlane.CIFail}}
	pf.set(l.PRURL, st)
	e.forgeTick()
	st.Checks[0].Result = devlane.CIPass
	pf.set(l.PRURL, st)
	e.clk.Add(e.sv.cfg.ForgeEvery)
	e.forgeTick()
	_, cur := e.fresh(0)
	st.Checks = append(st.Checks, devlane.CICheck{Name: "Y", AppID: 9, App: "ci", Result: devlane.CIFail})
	pf.set(l.PRURL, st)
	e.clk.Add(e.sv.cfg.ForgeEvery)
	e.forgeTick()
	if nw, _ := e.fresh(cur); len(nw) == 0 {
		t.Errorf("check Y failing after merge_ready raised nothing new; items %q", itemText(e.forgeItems()))
	}
}

// F4: a supervisor that lost the lock must not take the new leader's socket
// with it, or the new leader must listen again.
func TestKnownOldLeaderKeepsNewSocket(t *testing.T) {
	knownBug(t, "F4")
	e := newEnv(t, hooked, nil)
	e.submit("task")
	e.tick()
	r := e.launches(1)
	k := worker.Relay{RunDir: r.Spec.RunDir, Token: r.Spec.Token}
	a := e.sv
	os.Remove(LockPath(e.cfg.Home))
	b, err := Open(e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.sv = b
	if err := b.Tick(); err != nil {
		t.Fatal(err)
	}
	if err := a.Tick(); err == nil {
		t.Fatal("old leader still ticks")
	}
	a.Close()
	for i := 0; i < 3; i++ {
		if err := b.Tick(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := k.Role(); err != nil {
		t.Errorf("the run can't reach the new leader: %v", err)
	}
}

// F12: a tripwire word hidden by a format character or written in
// fullwidth letters still trips rule 7.
func TestKnownTripwireNormalizes(t *testing.T) {
	knownBug(t, "F12")
	for _, in := range []string{"Should I del\u00adete the old backups?", "Should I de\u200blete the old backups?",
		"Should I \uff44\uff45\uff4c\uff45\uff54\uff45 the old backups?"} {
		if tripwire(in) == "" {
			t.Errorf("no match: %q", in)
		}
	}
}
