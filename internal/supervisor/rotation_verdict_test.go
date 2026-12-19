package supervisor

import (
	"fmt"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

func TestRotationNonblockingDoesNotBounce(t *testing.T) {
	t.Parallel()
	e := newEnv(t, hooked, nil)
	e.repoChecks(devlane.RepoConfig{NoChecks: true, Review: true, ReviewRounds: 4})
	id := e.submit("x")
	e.tick()
	_, rr := e.finish(id, e.launches(1), "a.txt")
	e.declare(rr, worker.Declaration{Kind: worker.Complete, Verdict: worker.VerdictChanges,
		Findings: []store.Finding{{Text: "optional improvement", Severity: worker.SevShouldFix}}})
	e.tick()
	e.tick()
	l := e.want(id, "done")
	ms, err := store.Messages(e.sv.S.DB, id, true)
	if l.VerifyAttempts != 0 || len(l.ReviewCycle.History) != 1 || err != nil ||
		len(ms) != 0 || len(l.ReviewCycle.Optional) != 1 ||
		!strings.Contains(devlane.Brief(l, 2, nil, nil, ""), "Optional reviewer findings") {
		t.Fatalf("lane %+v messages %+v err %v", l, ms, err)
	}
}

func TestRotationMalformedVerdictRetriesOnce(t *testing.T) {
	t.Parallel()
	for _, payload := range []any{
		map[string]any{"kind": "complete", "verdict": "APPROVE"},
		map[string]any{"kind": "complete", "verdict": "approve", "findings": []store.Finding{{Text: "bad", Severity: "blocking"}}},
		map[string]any{"kind": "complete", "verdict": "approve", "extra": true},
		map[string]any{"kind": "complete", "verdict": "changes", "findings": []store.Finding{{Text: "bad", Severity: "maybe"}}},
	} {
		t.Run(fmt.Sprint(payload), func(t *testing.T) {
			e := newEnv(t, hooked, nil)
			e.repoChecks(devlane.RepoConfig{NoChecks: true, Review: true, ReviewRounds: 4})
			id := e.submit("x")
			e.tick()
			_, rr := e.finish(id, e.launches(1), "a.txt")
			for i := 0; i < 2; i++ {
				r, err := worker.CurrentRun(e.sv.S.DB, rr.Spec.Token)
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := store.InsertEvent(e.sv.S.DB, e.clk.Now(), store.NewEvent{Source: "worker",
					Type: "worker.complete", LaneID: r.LaneID, RunID: r.ID, Token: r.Token,
					DedupKey: fmt.Sprintf("malformed:%d", r.ID), Payload: payload}); err != nil {
					t.Fatal(err)
				}
				e.tick()
				e.tick()
				if i == 0 {
					l := e.want(id, "verifying")
					if len(l.ReviewCycle.History) != 1 || l.ReviewCycle.History[0].Verdict != "failed" {
						t.Fatalf("malformed verdict not recorded: %+v", l)
					}
					rr = e.launches(3)
				}
			}
			l := e.want(id, "failed")
			if len(l.ReviewCycle.History) != 2 || !strings.Contains(l.OutcomeReason, "one retry") {
				t.Fatalf("malformed verdict not bounded: %+v", l)
			}
		})
	}
}
