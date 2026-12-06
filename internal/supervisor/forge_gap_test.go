package supervisor

import (
	"reflect"
	"slices"
	"testing"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
)

func TestJudgeItem(t *testing.T) {
	const head, other = "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"
	l := store.Lane{State: "done", Branch: "ak/l1", BaseBranch: "main", PRURL: "https://github.com/o/r/pull/1"}
	no := false
	red := func(st *devlane.PRStatus) { st.Runs[0].Result = devlane.CIFail }
	ext := func(st *devlane.PRStatus) {
		st.Checks = []devlane.CICheck{{Name: "ext", App: "ci", Result: devlane.CIFail}}
	}
	v := func(class, occ string) store.Verdict {
		return store.Verdict{Class: class, SubjectOccurrence: occ, Action: "escalate", Status: store.VerdictApplied}
	}
	sentOn := v(ClassCIGreen, head)
	sentOn.Status = store.VerdictEscalated
	for _, c := range []struct {
		name, state string
		v           store.Verdict
		read        func(*devlane.PRStatus)
		kind        string // "" for no item
	}{
		{"red push run", "", v(ClassCIRed, head+":7:1"), red, AttnJudge},
		{"lane sent back", "running", v(ClassCIRed, head+":7:1"), red, ""},
		{"re-run passed", "", v(ClassCIRed, head+":7:1"), nil, ""},
		{"dismissed review", "", v(ClassReviewDone, "forge:5"), func(st *devlane.PRStatus) {
			st.Reviews = []devlane.PRReview{{ID: 5, Author: "x", State: "DISMISSED", Body: "hm"}}
		}, ""},
		{"answered review", "", v(ClassReviewDone, "forge:5"), func(st *devlane.PRStatus) {
			st.Reviews = []devlane.PRReview{{ID: 5, Author: "x", State: "COMMENTED", Body: "hm"},
				{ID: 6, Author: "x", State: "APPROVED"}}
		}, ""},
		{"other check fails", "", v(ClassCIRed, "r10:"+head+":"+head), ext, AttnJudge},
		{"other check passes again", "", v(ClassCIRed, "r10:"+head+":"+head), nil, ""},
		{"foreign head red", "", v(ClassCIRed, "r10:"+other+":"+head), func(st *devlane.PRStatus) {
			st.Head = other
			ext(st)
		}, AttnJudge},
		{"foreign head moved on", "", v(ClassCIRed, "r10:"+other+":"+head), func(st *devlane.PRStatus) {
			st.Head = "3333333333333333333333333333333333333333"
			ext(st)
		}, ""},
		{"conflict", "", v(ClassMergeConflict, head), func(st *devlane.PRStatus) { st.Mergeable = &no }, AttnJudge},
		{"conflict cleared", "", v(ClassMergeConflict, head), nil, ""},
		{"conflict after a force-push", "", v(ClassMergeConflict, head), func(st *devlane.PRStatus) {
			st.Head, st.Mergeable = other, &no
		}, ""},
		{"green", "", v(ClassCIGreen, head), nil, AttnMergeReady},
		{"green, then red", "", v(ClassCIGreen, head), red, ""},
		{"green, sent on over a blocking finding", "", sentOn, nil, ""},
	} {
		lc := l
		if c.state != "" {
			lc.State = c.state
		}
		st := green(&lc, head)
		if c.read != nil {
			c.read(&st)
		}
		if _, kind, ok := judgeItem(c.v, &lc, &st, head); ok != (c.kind != "") || kind != c.kind {
			t.Errorf("%s: item %q %v, want %q", c.name, kind, ok, c.kind)
		}
	}
}

// Every decision a read shows is raised, and a read that shows nothing
// raises nothing.
func TestForgeRaisesAll(t *testing.T) {
	e, pf := newForgeEnv(t)
	e.forgeOn(true)
	l, head := e.delivered()
	raised := func() []string {
		var out []string
		for _, v := range e.verdicts(l.ID) {
			out = append(out, v.Class+" "+v.SubjectOccurrence)
		}
		slices.Sort(out)
		return out
	}
	no := false
	st := green(l, head)
	st.Runs[0].Result = devlane.CIFail
	st.Checks = []devlane.CICheck{{Name: "ext", App: "ci", Result: devlane.CIFail}}
	st.Mergeable = &no
	st.Reviews = []devlane.PRReview{{ID: 1, Author: "x", State: "COMMENTED", CommitID: head, Body: "hm"}}
	pf.set(l.PRURL, st)
	e.forgeTick()
	want := []string{"ci_red " + head + ":7:1", "ci_red r10:" + head + ":" + head, "merge_conflict " + head,
		"review_done forge:1"}
	slices.Sort(want)
	if got := raised(); !reflect.DeepEqual(got, want) {
		t.Fatalf("raised %q", got)
	}

	const foreign = "f00df00df00df00df00df00df00df00df00df00d"
	st.Head, st.Checks = foreign, nil
	st.Reviews = append(st.Reviews, devlane.PRReview{ID: 2, Author: "y", State: "COMMENTED", CommitID: foreign, Body: "hm"})
	pf.set(l.PRURL, st)
	e.clk.Add(e.sv.cfg.ForgeEvery)
	e.forgeTick()
	r10 := "r10:" + foreign + ":" + head
	want = append(want, "ci_red "+r10, "merge_conflict "+r10, "review_done forge:2")
	slices.Sort(want)
	if got := raised(); !reflect.DeepEqual(got, want) {
		t.Fatalf("raised %q", got)
	}

	n := e.decides()
	st = green(l, head)
	st.Head = "beefbeefbeefbeefbeefbeefbeefbeefbeefbeef"
	pf.set(l.PRURL, st)
	e.clk.Add(e.sv.cfg.ForgeEvery)
	e.forgeTick()
	if e.decides() != n {
		t.Fatalf("raised %q", raised())
	}
}

func TestForgeText(t *testing.T) {
	e, pf := newForgeEnv(t)
	e.forgeOn(true)
	l, head := e.delivered()
	text := func() string {
		t.Helper()
		out, err := ForgeText(e.sv.S.DB, e.lane(l.ID), e.clk.Now())
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	e.forgeTick() // the fake has no such PR yet
	if got := text(); got != "not read yet; the last 1 read(s) failed: no such PR" {
		t.Fatalf("text %q", got)
	}
	pf.set(l.PRURL, green(l, head))
	e.clk.Add(2 * e.sv.cfg.ForgeEvery)
	e.forgeTick()
	e.clk.Add(5)
	if got, want := text(), "open at "+head[:12]+", green, merges cleanly; read 5s ago"; got != want {
		t.Fatalf("text %q, want %q", got, want)
	}
	pf.set(l.PRURL, devlane.PRStatus{State: "MERGED", Head: head, Branch: l.Branch, Base: l.BaseBranch})
	e.clk.Add(e.sv.cfg.ForgeEvery)
	e.forgeTick()
	if got, want := text(), "merged at "+head[:12]+"; read 0s ago"; got != want {
		t.Fatalf("text %q, want %q", got, want)
	}
}
