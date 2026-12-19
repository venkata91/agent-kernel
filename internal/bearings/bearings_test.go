package bearings

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/memory"
	"github.com/venkata91/agent-kernel/internal/store"
)

func TestEmptySnapshot(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "ak.db"))
	if err != nil {
		t.Fatal(err)
	}

	defer s.Close()
	b, err := Snapshot(s, Options{Now: 200000})
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"now":200000,"since":113600,"your_call":[],"recently_landed":[],"underway":[],"next":[]}`
	if string(got) != want {
		t.Fatalf("snapshot = %s, want %s", got, want)
	}
}

const clock = int64(200000)

func fixture(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "ak.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	for i, state := range []string{"queued", "running", "parked/decision", "parked/blocked", "parked/stale",
		"parked/paused", "verifying", "following", "done", "failed", "cancelled", "closed", "done", "queued", "parked/follow"} {
		st, reason, _ := strings.Cut(state, "/")
		l := &store.Lane{ID: fmt.Sprintf("l%02d", i), Pack: "dev", Title: "Task " + state,
			Repo: "/repo/app", OriginURL: "git@github.com:org/app.git", Branch: fmt.Sprintf("ak/l%02d", i),
			BaseBranch: "main", State: st, ParkedReason: reason, CreatedAt: clock - 1000,
			UpdatedAt: clock - 50, WorktreeState: "present", OutcomeReason: "reason"}
		if i == 8 {
			l.Pack, l.Delivery, l.Report = "report", "none", "findings"
		}
		if i == 6 {
			l.VerifyStep, l.ReviewLane = "review", "l-review"
		}
		if i == 7 || i == 12 {
			l.PRURL, l.ReviewedHead = fmt.Sprintf("https://github.com/org/app/pull/%d", i), "head"
			l.Review = "on"
		}
		if err := store.InsertLane(s.DB, l); err != nil {
			t.Fatal(err)
		}
		if st == "done" || st == "closed" {
			action := "complete"
			before := "verifying"
			if st == "closed" {
				action, before = "cleanup", "done"
			}
			if err := store.Audit(s.DB, store.AuditRow{LaneID: l.ID, At: clock - int64(i),
				Action: action, Before: before, After: st}); err != nil {
				t.Fatal(err)
			}
		}
		if i == 1 {
			r := &store.Run{LaneID: l.ID, Token: "token", Adapter: "copilot", AdapterVersion: "0.0.0",
				Phase: store.PhaseLive, StartedAt: clock - 600, Busy: "busy", LastActivityAt: clock - 5}
			if err := store.InsertRun(s.DB, r); err != nil {
				t.Fatal(err)
			}
			l.CurrentRunID = r.ID
			if err := store.SaveRun(s.DB, r); err != nil {
				t.Fatal(err)
			}
			if err := store.SaveLane(s.DB, l, l.UpdatedAt); err != nil {
				t.Fatal(err)
			}
		}
		if i == 7 || i == 12 {
			result := devlane.CIPass
			if i == 12 {
				result = devlane.CIFail
			}
			mergeable := true
			st := devlane.PRStatus{State: "OPEN", Head: "head", Branch: l.Branch, Base: "main",
				Mergeable: &mergeable, RequiredKnown: true,
				Runs: []devlane.CIRun{{Name: "tests", Event: "push", Branch: l.Branch, Result: result}}}
			raw, _ := json.Marshal(st)
			if err := store.SaveForgePR(s.DB, &store.ForgePR{LaneID: l.ID, PRURL: l.PRURL, Status: string(raw),
				ReadAt: clock - 7200, LastError: "last poll failed"}); err != nil {
				t.Fatal(err)
			}
			e, err := store.EnsureEffect(s.DB, clock-100, l.ID, "push", l.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.FinishEffect(s.DB, clock-100, e.ID, "done", "head", ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := store.InsertDecision(s.DB, &store.Decision{LaneID: "l02", Question: "Which greeting?",
		Options: []string{"hello", "hi"}, Recommendation: "hello", CreatedAt: clock - 100}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"l01", "l11"} {
		e, _, err := store.InsertEvent(s.DB, clock-30, store.NewEvent{LaneID: id, Source: "kernel", Type: "test",
			DedupKey: id})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(`UPDATE events SET status = 'dead', last_error = 'broken' WHERE id = ?`, e); err != nil {
			t.Fatal(err)
		}
	}
	for i, status := range []string{memory.Active, memory.Unreviewed} {
		m := &store.Memory{Scope: memory.Repo, Repo: "github.com/org/app", Text: "Run tests first.",
			Norm: memory.Normalize("Run tests first."), Status: status, LaneID: "l08", CreatedAt: clock - int64(i)}
		if err := store.InsertMemory(s.DB, m); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Audit(s.DB, store.AuditRow{At: clock - 10, LaneID: "l13",
		Action: "relaunch_wait", Detail: "waiting for process 123"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BumpEpoch(s.DB, store.Leader{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`UPDATE leader SET skills_epoch = 0`); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertRepo(s.DB, &store.Repo{Name: "app", Path: "/repo/app", Origin: "git@github.com:org/app.git"}); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertLane(s.DB, &store.Lane{ID: "other", Repo: "/repo/other", Title: "Merged change",
		OriginURL: "https://github.com/org/other", State: "closed", FollowEnd: "merged",
		PRURL: "https://github.com/org/other/pull/42"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Audit(s.DB, store.AuditRow{LaneID: "other", At: clock - 20,
		Action: "pr_merged", Before: "following", After: "done"}); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertMemory(s.DB, &store.Memory{Scope: memory.Repo, Repo: "github.com/org/other",
		Status: memory.Unreviewed, Text: "Other repo note.", LaneID: "other"}); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSnapshotFixture(t *testing.T) {
	s := fixture(t)
	b, err := Snapshot(s, Options{Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	if len(b.YourCall) < 8 || len(b.Underway) != 5 || len(b.Next) < 4 {
		t.Fatalf("missing current state: %+v", b)
	}
	got, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile("testdata/bearings.json", got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile("testdata/bearings.json")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("bearings differs from golden:\n%s", got)
	}
}

func TestSnapshotWindowFilterAndAge(t *testing.T) {
	s := fixture(t)
	since := clock - 10
	for _, repo := range []string{"app", "/repo/app", "github.com/org/app"} {
		b, err := Snapshot(s, Options{Now: clock, Since: &since, Repo: repo})
		if err != nil {
			t.Fatal(err)
		}
		if len(b.RecentlyLanded) != 1 || b.RecentlyLanded[0].Lane != "l08" {
			t.Fatalf("%s: wrong landed window: %+v", repo, b.RecentlyLanded)
		}
		ready, dead, duplicate := 0, 0, false
		for _, it := range b.YourCall {
			if it.Repo != "github.com/org/app" {
				t.Fatalf("%s leaked repo: %+v", repo, it)
			}
			switch it.Kind {
			case "merge_ready":
				ready++
				if it.Lane != "l07" || it.PR == nil || it.PR.AgeSeconds == nil || *it.PR.AgeSeconds != 7200 {
					t.Fatalf("missing stale read age: %+v", it)
				}
			case "dead":
				dead++
				if it.Lane == "l11" {
					t.Fatal("dead event on closed lane")
				}
			case "memory":
				duplicate = len(it.DuplicateOf) == 1 && it.DuplicateOf[0] == 1
			}
		}

		if ready != 1 || dead != 1 || !duplicate || len(b.Underway) != 5 {
			t.Fatalf("incomplete snapshot: %+v", b)
		}
		out := Format(b)
		if !strings.Contains(out, "forge read 2h0m0s ago") || !strings.Contains(out, "https://github.com/org/app/pull/7") {
			t.Fatalf("stale read not disclosed:\n%s", out)
		}
	}
}

func TestSnapshotMergeGates(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*store.Lane, *devlane.PRStatus)
	}{
		{"old approval", func(l *store.Lane, _ *devlane.PRStatus) { l.ReviewedHead = "old" }},
		{"no approval", func(l *store.Lane, _ *devlane.PRStatus) { l.ReviewedHead = "" }},
		{"judge override", func(l *store.Lane, _ *devlane.PRStatus) { l.ProceedVerdict = 123 }},
		{"red CI", func(_ *store.Lane, st *devlane.PRStatus) { st.Runs[0].Result = devlane.CIFail }},
		{"unknown checks", func(_ *store.Lane, st *devlane.PRStatus) { st.RequiredKnown = false }},
		{"unknown mergeability", func(_ *store.Lane, st *devlane.PRStatus) { st.Mergeable = nil }},
		{"closed PR", func(_ *store.Lane, st *devlane.PRStatus) { st.State = "CLOSED" }},
		{"moved head", func(_ *store.Lane, st *devlane.PRStatus) { st.Head = "other" }},
		{"changes requested", func(_ *store.Lane, st *devlane.PRStatus) {
			st.Reviews = []devlane.PRReview{{Author: "reviewer", State: "CHANGES_REQUESTED"}}
		}},
		{"review off with changes requested", func(l *store.Lane, st *devlane.PRStatus) {
			l.Review, l.ReviewedHead = "off", ""
			st.Reviews = []devlane.PRReview{{Author: "reviewer", State: "CHANGES_REQUESTED"}}
		}},
		{"review off with judge override", func(l *store.Lane, _ *devlane.PRStatus) {
			l.Review, l.ReviewedHead, l.ProceedVerdict = "off", "", 123
		}},
		{"review off with red CI", func(l *store.Lane, st *devlane.PRStatus) {
			l.Review, l.ReviewedHead = "off", ""
			st.Runs[0].Result = devlane.CIFail
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fixture(t)
			l, err := store.GetLane(s.DB, "l07")
			if err != nil {
				t.Fatal(err)
			}
			f, err := store.GetForgePR(s.DB, l.ID)
			if err != nil {
				t.Fatal(err)
			}
			var st devlane.PRStatus
			if err := json.Unmarshal([]byte(f.Status), &st); err != nil {
				t.Fatal(err)
			}
			tc.edit(l, &st)
			if err := store.SaveLane(s.DB, l, l.UpdatedAt); err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(st)
			f.Status = string(raw)
			if err := store.SaveForgePR(s.DB, f); err != nil {
				t.Fatal(err)
			}
			b, err := Snapshot(s, Options{Now: clock})
			if err != nil {
				t.Fatal(err)
			}
			for _, it := range b.YourCall {
				if it.Kind == "merge_ready" {
					t.Fatalf("failed gate appeared ready: %+v", it)
				}
			}
		})
	}
}

func TestSnapshotRepoWithoutLanes(t *testing.T) {
	s := fixture(t)
	if err := store.InsertRepo(s.DB, &store.Repo{Name: "notes", Path: "/repo/notes", Origin: "https://github.com/org/notes"}); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertMemory(s.DB, &store.Memory{Scope: memory.Repo, Repo: "github.com/org/notes",
		Status: memory.Unreviewed, Text: "A pending note.", LaneID: "old-lane"}); err != nil {
		t.Fatal(err)
	}
	b, err := Snapshot(s, Options{Now: clock, Repo: "/repo/notes"})
	if err != nil {
		t.Fatal(err)
	}
	if len(b.YourCall) != 1 || b.YourCall[0].RepoURL != "https://github.com/org/notes" {
		t.Fatalf("missing repo-only note: %+v", b)
	}
}
