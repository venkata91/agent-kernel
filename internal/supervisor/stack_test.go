package supervisor

import (
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
)

func TestStackedBaseIsShownButNotEnrolled(t *testing.T) {
	e, ff := newFollowEnv(t)
	ff.forge.prs["main"] = &devlane.PR{Number: 80, URL: "https://github.com/o/r/pull/80", State: "OPEN"}
	id, ev, err := Submit(e.sv.S, e.clk.Now(), Command{Task: "Stacked change", Repo: e.repo})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	event, err := store.GetEvent(e.sv.S.DB, ev)
	if err != nil || !strings.Contains(event.Result, "pull/80") || !strings.Contains(event.Result, "adopt_pr") {
		t.Fatalf("submit did not disclose base PR: %+v %v", event, err)
	}
	l := e.lane(id)
	step, apply := e.sv.prEnded(l, "MERGED", "")
	if step.Kind == "" {
		t.Fatal("no merge step")
	}
	if err := e.sv.S.Tx(apply); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(l.OutcomeReason, "not followed") || !strings.Contains(l.OutcomeReason, "adopt_pr") {
		t.Fatalf("merge omitted explicit adoption: %s", l.OutcomeReason)
	}
	if ls, _ := store.ListLanes(e.sv.S.DB, ""); len(ls) != 1 {
		t.Fatal("base PR was automatically enrolled")
	}
}
