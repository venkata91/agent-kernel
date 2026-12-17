package supervisor

import (
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

func TestUnansweredThreadReminder(t *testing.T) {
	e, f, l, _ := newThreadEnv(t)
	e.repoChecks(devlane.RepoConfig{PRReplies: "off", ReplyAgeSeconds: 300})
	r := e.launches(2)
	e.hook(r, adapter.HookBusy)
	e.declare(r, worker.Declaration{Kind: worker.Complete, NoChange: true, Note: "Already handled",
		ThreadOutcomes: []store.ThreadOutcome{{Thread: "thread-1", Action: "no_change", Reply: "Already guarded."}}})
	e.tick()
	e.want(l.ID, "following")
	e.clk.Add(299)
	e.forgeTick()
	e.want(l.ID, "following")
	e.clk.Add(181)
	e.forgeTick()
	e.want(l.ID, "running")
	e.launches(3)
	if len(f.posts()) != 0 {
		t.Fatal("reminder posted with replies off")
	}
}

func TestDecisionThreadReminderStaysHeld(t *testing.T) {
	e, f, l, _ := newThreadEnv(t)
	e.repoChecks(devlane.RepoConfig{ReplyAgeSeconds: 300})
	r := e.launches(2)
	e.hook(r, adapter.HookBusy)
	e.declare(r, worker.Declaration{Kind: worker.NeedsDecision, Question: "Expand scope?",
		Options: []string{"No", "Yes"}, Recommendation: "No",
		ThreadOutcomes: []store.ThreadOutcome{{Thread: "thread-1", Action: "decision", Question: "Expand scope?",
			Options: []string{"No", "Yes"}, Recommendation: "No"}}})
	e.tick()
	e.want(l.ID, "parked/decision")
	e.clk.Add(301)
	e.forgeTick()
	e.want(l.ID, "parked/decision")
	if got := attnKinds(e, l.ID); !strings.Contains(got, "pr_reminder") {
		t.Fatalf("no reminder: %s", got)
	}
	if len(f.posts()) != 0 {
		t.Fatal("decision reminder posted")
	}
	e.repoChecks(devlane.RepoConfig{})
	e.clk.Add(e.sv.cfg.FollowEvery)
	e.forgeTick()
	if got := attnKinds(e, l.ID); strings.Contains(got, "pr_reminder") {
		t.Fatalf("disabled reminder remains: %s", got)
	}
}
