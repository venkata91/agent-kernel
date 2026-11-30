package captain

import (
	"strings"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/devlane"
)

// With a judge block, show_lane lists the rule tier's shadow verdicts and its
// fallbacks among the lane's moves; the lanes end as they would without it.
func TestShowLaneJudge(t *testing.T) {
	home, repo, s := kernel(t)
	if err := devlane.SaveRepoConfig(home, repo, devlane.RepoConfig{Judge: &devlane.JudgeConfig{}}); err != nil {
		t.Fatal(err)
	}
	c := connect(t, &Service{S: s, Home: home, Wait: 10 * time.Second})

	bad := laneID(t, c.ok("submit_task", map[string]any{"repo": repo, "task": "add hello.txt REJECT", "review": "on"}))
	c.until("needs_attention", nil, bad+"  failed")
	show := c.until("show_lane", map[string]any{"lane": bad}, " judge_verdict ")
	if !strings.Contains(show, "kernel judge_verdict failed: review_done verdict ") ||
		!strings.Contains(show, " (shadow, rule tier): fix; occurrence "+bad+"-r") {
		t.Fatalf("show_lane:\n%s", show)
	}

	ask := laneID(t, c.ok("submit_task", map[string]any{"repo": repo, "task": "ASK FIRST: add hello.txt"}))
	show = c.until("show_lane", map[string]any{"lane": ask}, " judge_fallback ")
	if !strings.Contains(show, "kernel judge_fallback parked: worker_question, occurrence ") ||
		!strings.Contains(show, ": rule tier undecided; fallback: the question waits for the captain") ||
		!strings.Contains(show, "parked/decision") {
		t.Fatalf("show_lane:\n%s", show)
	}
}
