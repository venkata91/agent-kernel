package worker

import (
	"encoding/json"
	"testing"

	"github.com/venkata91/agent-kernel/internal/store"
)

// A judge lane's ak mcp gets its judge tools through the broker, as the
// real worker does, not only through Local.
func TestRelayJudgeTools(t *testing.T) {
	s, _, _ := setup(t)
	raw, _ := json.Marshal(JudgeSpec{Class: "review_done", Tier: "cheap", Subject: subject, Refs: 1,
		Actions: []string{"fix", "escalate"}})
	jl := &store.Lane{ID: "l1-j1", Pack: "judge", State: "running", JudgeOf: "l1", Judge: string(raw)}
	if err := store.InsertLane(s.DB, jl); err != nil {
		t.Fatal(err)
	}
	jr := newRun(t, s, jl, 2)
	dir := t.TempDir()
	listen(t, s, dir, jr.Token)
	if _, tools := connect(t, Relay{RunDir: dir, Token: jr.Token}); tools != "escalate,fix,undecided" {
		t.Fatalf("tools over the relay: %s", tools)
	}
}
