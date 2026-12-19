package supervisor

import (
	"testing"

	"github.com/venkata91/agent-kernel/internal/store"
)

func TestRotationSubmitAndSetChecks(t *testing.T) {
	t.Parallel()
	e := newEnv(t, hooked, nil)
	models := []store.ReviewModel{{Model: "a"}, {Model: "b"}}
	id, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "x", Repo: e.repo,
		NoChecks: true, Review: ReviewOn, ReviewModels: models, ReviewRounds: 7})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	l := e.lane(id)
	if len(l.ReviewCycle.Models) != 2 || l.ReviewCycle.Rounds != 7 {
		t.Fatalf("submit lost settings: %+v", l.ReviewCycle)
	}
	e.send(CmdSetChecks, id, Command{ReviewRounds: 9})
	if l = e.lane(id); l.ReviewCycle.Rounds != 9 || len(l.ReviewCycle.Models) != 2 {
		t.Fatalf("set checks lost settings: %+v", l.ReviewCycle)
	}
	for _, c := range []Command{
		{ReviewRounds: -1}, {ReviewModels: []store.ReviewModel{{Model: ""}}},
		{ReviewModels: []store.ReviewModel{{Model: "a", Harness: "agy"}}},
		{ReviewModels: []store.ReviewModel{{Model: "a", Effort: "bogus"}}},
	} {
		c.Task, c.Repo = "bad", e.repo
		if _, _, err := Submit(e.sv.S, e.clk.Now(), "", c); err == nil {
			t.Fatalf("invalid configuration accepted: %+v", c)
		}
	}
}
