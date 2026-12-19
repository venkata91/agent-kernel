package supervisor

import (
	"fmt"
	"testing"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

func TestRotationBouncesPastLegacyLimitAndRestartsOnNewHead(t *testing.T) {
	t.Parallel()
	e := newEnv(t, hooked, func(c *Config) { c.MaxVerifyRejects = 1 })
	caps := e.ad.Caps()
	caps.PickModel = true
	e.ad.Capability = caps
	e.repoChecks(devlane.RepoConfig{NoChecks: true, Review: true, ReviewRounds: 6,
		ReviewModels: []store.ReviewModel{{Model: "a"}, {Model: "b"}}})
	id := e.submit("x")
	e.tick()
	for i := 0; i < 3; i++ {
		r := e.launches(1 + i*2)
		_, rr := e.finish(id, r, fmt.Sprintf("fix%d.txt", i))
		if rr.Spec.Model != []string{"a", "b"}[i%2] {
			t.Fatalf("rotation order: round %d, model %s", i, rr.Spec.Model)
		}
		e.declare(rr, worker.Declaration{Kind: worker.Complete, Verdict: worker.VerdictChanges,
			Findings: []store.Finding{{Text: "must fix", Severity: worker.SevBlocking}}})
		e.tick()
		e.tick()
		e.want(id, "running")
	}
	_, rr := e.finish(id, e.launches(7), "fixed.txt")
	e.declare(rr, worker.Declaration{Kind: worker.Complete, Verdict: worker.VerdictApprove})
	e.tick()
	e.tick()
	e.want(id, "verifying")
	rr = e.launches(9)
	if rr.Spec.Model != "a" {
		t.Fatalf("new-head rotation did not continue: %s", rr.Spec.Model)
	}
	e.declare(rr, worker.Declaration{Kind: worker.Complete, Verdict: worker.VerdictApprove})
	e.tick()
	e.tick()
	l := e.want(id, "done")
	if l.VerifyAttempts != 0 || len(l.ReviewCycle.History) != 5 {
		t.Fatalf("cycle %+v", l)
	}
}
