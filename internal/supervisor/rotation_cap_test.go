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
			for _, kind := range []string{CmdResume, CmdSteer} {
				if res := e.send(kind, id, Command{Text: "try another fix"}); !strings.Contains(res, "answer the review limit question") {
					t.Fatalf("%s bypassed the review limit: %s", kind, res)
				}
			}
			e.want(id, "parked/decision")
			if res := e.send(CmdAnswer, id, Command{Answer: "sure"}); !strings.Contains(res, "answer with") {
				t.Fatalf("ambiguous answer accepted: %s", res)
			}
			e.send(CmdAnswer, id, Command{Answer: answer})
			e.tick()
			if l = e.lane(id); l.ReviewCycle.Pending || l.ReviewCycle.QuestionHead != "" {
				t.Fatalf("answered review question retained: %+v", l.ReviewCycle)
			}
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

func TestRotationCapCancellationClearsDecision(t *testing.T) {
	for _, kind := range []string{CmdCancel, CmdDiscard} {
		t.Run(kind, func(t *testing.T) {
			e := newEnv(t, hooked, nil)
			e.repoChecks(devlane.RepoConfig{NoChecks: true, Review: true, ReviewRounds: 1})
			id := e.submit("x")
			e.tick()
			_, rr := e.finish(id, e.launches(1), "a.txt")
			e.declare(rr, worker.Declaration{Kind: worker.Complete, Verdict: worker.VerdictChanges,
				Findings: []store.Finding{{Text: "missing validation", Severity: worker.SevBlocking}}})
			e.tick()
			e.tick()
			e.want(id, "parked/decision")
			e.send(kind, id, Command{})
			l := e.lane(id)
			if l.ReviewCycle.Pending || l.ReviewCycle.QuestionHead != "" {
				t.Fatalf("%s retained the review question: %+v", kind, l.ReviewCycle)
			}
			qs, err := store.Decisions(e.sv.S.DB, id, true)
			if err != nil || len(qs) != 0 {
				t.Fatalf("open questions after %s: %+v, %v", kind, qs, err)
			}
			if kind == CmdCancel {
				e.send(CmdRetry, id, Command{})
				l = e.want(id, "running")
				if l.ReviewCycle.Since != 1 || l.ReviewCycle.Extra != 0 || l.ReviewCycle.Retry || l.ReviewCycle.OverrideHead != "" {
					t.Fatalf("cancel/retry retained the review budget: %+v", l.ReviewCycle)
				}
				e.declare(e.launches(3), worker.Declaration{Kind: worker.NeedsDecision,
					Question: "Which fix?", Options: []string{"small", "large"}})
				e.tick()
				e.want(id, "parked/decision")
				if res := e.send(CmdAnswer, id, Command{Answer: "small"}); !strings.HasPrefix(res, "answered;") {
					t.Fatalf("ordinary worker question misrouted: %s", res)
				}
				e.want(id, "running")
			}
		})
	}
}
