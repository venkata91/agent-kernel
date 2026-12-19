package bearings

import (
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/supervisor"
)

func TestYourCallIncludesAttentionStates(t *testing.T) {
	for _, mode := range []string{"silent", "stuck launch", "unread", "process wait"} {
		t.Run(mode, func(t *testing.T) {
			s := fixture(t)
			l, err := store.GetLane(s.DB, "l01")
			if err != nil {
				t.Fatal(err)
			}
			r, err := store.GetRun(s.DB, l.CurrentRunID)
			if err != nil {
				t.Fatal(err)
			}
			want := supervisor.AttnSilent
			switch mode {
			case "silent":
				r.Busy, r.LastActivityAt = adapter.HookBusy, clock-supervisor.DefaultBusyStale-1
			case "stuck launch":
				r.Phase, r.EndCause = store.PhaseLaunching, "session could not be stopped"
			case "unread":
				want = supervisor.AttnUnread
				m := &store.Message{LaneID: l.ID, Text: "Please add tests", CreatedAt: clock - 300}
				if err := store.InsertMessage(s.DB, m); err != nil {
					t.Fatal(err)
				}
				m.GaveUpAt = clock - 1
				if err := store.SaveMessage(s.DB, m); err != nil {
					t.Fatal(err)
				}
			case "process wait":
				l.State = "queued"
				if err := store.Audit(s.DB, store.AuditRow{LaneID: l.ID, At: clock - supervisor.RelaunchWaitAttention,
					Action: supervisor.ActionRelaunchWait, Detail: "process still alive"}); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.SaveRun(s.DB, r); err != nil {
				t.Fatal(err)
			}
			if err := store.SaveLane(s.DB, l, clock); err != nil {
				t.Fatal(err)
			}
			attention, _, err := supervisor.Attention(s, clock, supervisor.DefaultBusyStale)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, it := range attention {
				found = found || it.Lane != nil && it.Lane.ID == l.ID && it.Kind == want
			}
			if !found {
				t.Fatal("fixture did not raise needs_attention")
			}
			b, err := Snapshot(s, Options{Now: clock})
			if err != nil {
				t.Fatal(err)
			}
			for _, it := range b.YourCall {
				if it.Lane == l.ID && it.Kind == want && len(it.Options) > 0 && it.Recommendation != "" {
					return
				}
			}
			t.Fatalf("%s disappeared from Your call", mode)
		})
	}
}

func TestRecentlyLandedExcludesUnlandedWork(t *testing.T) {
	for _, tc := range []struct{ name, state, before, action, followEnd string }{
		{"open PR", "following", "verifying", "delivered", ""},
		{"failed cleanup", "closed", "failed", "cleanup", ""},
		{"cancelled cleanup", "closed", "cancelled", "cleanup", ""},
		{"unmerged PR", "done", "following", "pr_closed", "closed"},
		{"unmerged PR cleanup", "closed", "done", "cleanup", "closed"},
		{"discard", "closed", "done", "discard", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fixture(t)
			l := &store.Lane{ID: "stopped", Title: tc.name, Repo: "/repo/app", State: tc.state,
				FollowEnd: tc.followEnd}
			if err := store.InsertLane(s.DB, l); err != nil {
				t.Fatal(err)
			}
			if err := store.Audit(s.DB, store.AuditRow{LaneID: l.ID, At: clock - 1,
				Before: tc.before, After: tc.state, Action: tc.action}); err != nil {
				t.Fatal(err)
			}
			b, err := Snapshot(s, Options{Now: clock})
			if err != nil {
				t.Fatal(err)
			}
			for _, it := range b.RecentlyLanded {
				if it.Lane == l.ID {
					t.Fatalf("unlanded work reported as landed: %+v", it)
				}
			}
		})
	}
}

func TestCancelledAdviceAndRelativeWaits(t *testing.T) {
	s := fixture(t)
	if _, err := s.DB.Exec(`UPDATE lanes SET not_before = ? WHERE id = 'l00'`, clock+90); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`UPDATE decisions SET held_until = ?`, clock+60); err != nil {
		t.Fatal(err)
	}
	b, err := Snapshot(s, Options{Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	cancelled := false
	for _, it := range b.YourCall {
		cancelled = cancelled || it.Kind == "cancelled"
		if it.Kind == "cancelled" && (strings.Contains(it.Recommendation, "failure") ||
			!strings.Contains(it.Recommendation, "cancel")) {
			t.Errorf("cancelled lane got failure advice: %s", it.Recommendation)
		}
	}
	if !cancelled {
		t.Fatal("cancelled lane missing")
	}
	out := Format(b)
	if strings.Contains(out, "200090") || strings.Contains(out, "200060") ||
		!strings.Contains(out, "retry in 1m30s") || !strings.Contains(out, "judge for up to 1m0s") {
		t.Fatalf("waits should be relative:\n%s", out)
	}
}
