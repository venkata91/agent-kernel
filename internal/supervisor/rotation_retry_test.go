package supervisor

import (
	"testing"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

func TestRotationRetryAfterCapFailure(t *testing.T) {
	t.Parallel()
	e := newEnv(t, hooked, nil)
	e.repoChecks(devlane.RepoConfig{NoChecks: true, Review: true, ReviewRounds: 1})
	id := e.submit("x")
	e.tick()
	_, rr := e.finish(id, e.launches(1), "a.txt")
	for i := 0; i < 2; i++ {
		e.declare(rr, worker.Declaration{Kind: worker.Complete, Verdict: worker.VerdictChanges,
			Findings: []store.Finding{{Text: "missing validation", Severity: worker.SevBlocking}}})
		e.tick()
		e.tick()
		e.want(id, "parked/decision")
		if i == 0 {
			e.send(CmdAnswer, id, Command{Answer: "give it 1 more rounds"})
			e.want(id, "running")
			_, rr = e.finish(id, e.launches(3), "b.txt")
		}
	}
	e.send(CmdAnswer, id, Command{Answer: "fail"})
	e.want(id, "failed")
	e.send(CmdRetry, id, Command{})
	e.want(id, "running")
	_, rr = e.finish(id, e.launches(5), "fixed.txt")
	l := e.want(id, "verifying")
	if l.ReviewCycle.Since != 2 || l.ReviewCycle.Extra != 0 || len(l.ReviewCycle.History) != 2 {
		t.Fatalf("retry retained the exhausted budget: %+v", l.ReviewCycle)
	}
	e.declare(rr, worker.Declaration{Kind: worker.Complete, Verdict: worker.VerdictApprove})
	e.tick()
	e.tick()
	e.want(id, "done")
}

func TestRotationRetryAfterReviewerFailures(t *testing.T) {
	t.Parallel()
	e := newEnv(t, hooked, nil)
	e.repoChecks(devlane.RepoConfig{NoChecks: true, Review: true, ReviewRounds: 4})
	id := e.submit("x")
	e.tick()
	_, rr := e.finish(id, e.launches(1), "a.txt")
	for i := 0; i < 2; i++ {
		e.declare(rr, worker.Declaration{Kind: worker.Blocked, Note: "reviewer unavailable"})
		e.tick()
		e.tick()
		if i == 0 {
			e.want(id, "verifying")
			rr = e.launches(3)
		}
	}
	e.want(id, "failed")
	e.send(CmdRetry, id, Command{})
	e.want(id, "running")
	_, rr = e.finish(id, e.launches(4), "fixed.txt")
	e.declare(rr, worker.Declaration{Kind: worker.Blocked, Note: "reviewer unavailable"})
	e.tick()
	e.tick()
	l := e.want(id, "verifying")
	if l.ReviewCycle.Since != 2 || len(l.ReviewCycle.History) != 3 || !l.ReviewCycle.Retry {
		t.Fatalf("new attempt did not get its reviewer retry: %+v", l.ReviewCycle)
	}
	e.declare(e.launches(6), worker.Declaration{Kind: worker.Complete, Verdict: worker.VerdictApprove})
	e.tick()
	e.tick()
	e.want(id, "done")
}
