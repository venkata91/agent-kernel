package bearings

import (
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/store"
)

func TestQuestionHeldForJudgeStaysVisible(t *testing.T) {
	s := fixture(t)
	if _, err := s.DB.Exec(`UPDATE decisions SET held_until = ?`, clock+60); err != nil {
		t.Fatal(err)
	}
	b, err := Snapshot(s, Options{Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range b.YourCall {
		if it.Lane == "l02" {
			t.Fatal("question reached the user before the judge's deadline")
		}
	}
	for _, it := range b.Next {
		if it.Lane == "l02" && it.Blocker == "judge" {
			return
		}
	}
	t.Fatal("lane waiting for its judge disappeared from bearings")
}

func TestMissingChangedAndInvalidForgeReads(t *testing.T) {
	s := fixture(t)
	if _, err := s.DB.Exec(`DELETE FROM forge_prs WHERE lane_id = 'l07'`); err != nil {
		t.Fatal(err)
	}
	checkUnknown := func() {
		t.Helper()
		b, err := Snapshot(s, Options{Now: clock})
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range b.Underway {
			if it.Lane == "l07" && it.PR != nil && it.PR.AgeSeconds == nil && it.PR.CI == "unknown" {
				if !strings.Contains(Format(b), "never read") {
					t.Fatal("missing read not disclosed")
				}
				return
			}
		}
		t.Fatal("missing read treated as known")
	}
	checkUnknown()
	f := &store.ForgePR{LaneID: "l07", PRURL: "https://github.com/org/app/pull/999",
		Status: `{"state":"OPEN"}`, ReadAt: clock - 60}
	if err := store.SaveForgePR(s.DB, f); err != nil {
		t.Fatal(err)
	}
	checkUnknown()
	f.PRURL, f.Status = "https://github.com/org/app/pull/7", "invalid"
	if err := store.SaveForgePR(s.DB, f); err != nil {
		t.Fatal(err)
	}
	if _, err := Snapshot(s, Options{Now: clock}); err == nil ||
		!strings.Contains(err.Error(), "invalid stored PR read") {
		t.Fatalf("invalid cache silently ignored: %v", err)
	}
}
