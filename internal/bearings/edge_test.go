package bearings

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/supervisor"
	"github.com/venkata91/agent-kernel/internal/worker"
)

func TestReviewJudgeBlocker(t *testing.T) {
	for _, state := range []string{"queued", "running", "paused", ""} {
		t.Run("judge_"+state, func(t *testing.T) {
			s := fixture(t)
			l, err := store.GetLane(s.DB, "l06")
			if err != nil {
				t.Fatal(err)
			}
			l.VerifyStep = supervisor.StepJudge
			if err := store.SaveLane(s.DB, l, clock); err != nil {
				t.Fatal(err)
			}
			if err := store.InsertLane(s.DB, &store.Lane{ID: l.ReviewLane, Repo: l.Repo,
				ReviewOf: l.ID, State: "closed"}); err != nil {
				t.Fatal(err)
			}
			for _, j := range []struct{ id, state, class, occurrence string }{
				{"a-question", "running", supervisor.ClassWorkerQuestion, "question"},
				{"b-old-review", "running", supervisor.ClassReviewDone, "old-review"},
				{"c-closed", "closed", supervisor.ClassReviewDone, l.ReviewLane},
				{"z-current-judge", state, supervisor.ClassReviewDone, l.ReviewLane},
			} {
				if j.state == "" {
					continue
				}
				spec, err := json.Marshal(worker.JudgeSpec{Class: j.class,
					Subject: worker.JudgeSubject{Lane: l.ID, Occurrence: j.occurrence}})
				if err != nil {
					t.Fatal(err)
				}
				if err := store.InsertLane(s.DB, &store.Lane{ID: j.id, Repo: l.Repo,
					State: j.state, JudgeOf: l.ID, Judge: string(spec)}); err != nil {
					t.Fatal(err)
				}
			}
			b, err := Snapshot(s, Options{Now: clock})
			if err != nil {
				t.Fatal(err)
			}
			kind, id := "judge", ""
			if state != "" {
				kind, id = "lane", "z-current-judge"
			}
			for _, it := range b.Next {
				if it.Lane == l.ID {
					if it.Blocker != kind || it.BlockerLane != id ||
						id != "" && !strings.Contains(it.Text, id) {
						t.Fatalf("wrong judge blocker: %+v", it)
					}
					return
				}
			}
			t.Fatal("judge wait missing from Next")
		})
	}
}

func TestRegisteredRepoIncludesLegacyLanes(t *testing.T) {
	s := fixture(t)
	if _, err := s.DB.Exec(`UPDATE lanes SET origin_url = '' WHERE repo = '/repo/app'`); err != nil {
		t.Fatal(err)
	}
	for _, repo := range []string{"app", "/repo/app", "github.com/org/app"} {
		t.Run(repo, func(t *testing.T) {
			b, err := Snapshot(s, Options{Now: clock, Repo: repo})
			if err != nil {
				t.Fatal(err)
			}
			if len(b.Underway) != 5 || len(b.RecentlyLanded) != 3 {
				t.Fatalf("legacy lanes missing: %d underway, %d landed", len(b.Underway), len(b.RecentlyLanded))
			}
			for _, section := range [][]Item{b.YourCall, b.RecentlyLanded, b.Underway, b.Next} {
				for _, it := range section {
					if it.Lane == "other" || it.Repo == "github.com/org/other" {
						t.Fatalf("unrelated repo included: %+v", it)
					}
				}
			}
		})
	}
}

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
