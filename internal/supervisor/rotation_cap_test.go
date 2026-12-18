package supervisor

import (
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

func TestRotationCapAnswers(t *testing.T) {
	for _, answer := range []string{"ship anyway", "give it 2 more rounds", "fail"} {
		t.Run(answer, func(t *testing.T) {
			e := newEnv(t, hooked, nil)
			e.repoChecks(devlane.RepoConfig{NoChecks: true, Review: true, ReviewRounds: 1})
			id := e.submit("x")
			e.tick()
			_, rr := e.finish(id, e.launches(1), "a.txt")
			e.declare(rr, worker.Declaration{Kind: worker.Complete, Verdict: worker.VerdictChanges,
				Findings: []store.Finding{{Text: "missing validation", Severity: worker.SevBlocking}}})
			e.tick()
			e.tick()
			l := e.want(id, "parked/decision")
			qs, err := store.Decisions(e.sv.S.DB, id, true)
			if err != nil || len(qs) != 1 || !strings.Contains(qs[0].Question, "missing validation") ||
				len(qs[0].Options) != 3 || !l.ReviewCycle.Pending || !strings.Contains(qs[0].Question, l.ReviewCycle.QuestionHead) {
				t.Fatalf("question %+v, err %v, lane %+v", qs, err, l)
			}
			e.reopen()
			if res := e.send(CmdAnswer, id, Command{Answer: "sure"}); !strings.Contains(res, "answer with") {
				t.Fatalf("ambiguous answer accepted: %s", res)
			}
			e.send(CmdAnswer, id, Command{Answer: answer})
			e.tick()
			switch answer {
			case "ship anyway":
				e.want(id, "done")
			case "fail":
				e.want(id, "failed")
			default:
				l = e.want(id, "running")
				if l.ReviewCycle.Extra != 2 || !strings.Contains(e.launches(3).Spec.Prompt, "missing validation") {
					t.Fatalf("extension: %+v", l)
				}
				_, review := e.finish(id, e.launches(3), "fixed.txt")
				e.declare(review, worker.Declaration{Kind: worker.Complete, Verdict: worker.VerdictApprove})
				e.tick()
				e.tick()
				e.want(id, "done")
			}
		})
	}
}
