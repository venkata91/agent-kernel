package captain

import (
	"path/filepath"
	"testing"

	"github.com/venkata91/agent-kernel/internal/store"
)

func TestCatchUpSeparatesDeliveryFromStoppedWork(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "ak.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, tc := range []struct{ id, state, before, action, followEnd string }{
		{"open-pr", "following", "verifying", "delivered", ""},
		{"failed-cleanup", "closed", "failed", "cleanup", ""},
		{"cancelled-cleanup", "closed", "cancelled", "cleanup", ""},
		{"unmerged", "done", "following", "pr_closed", "closed"},
		{"unmerged-cleanup", "closed", "done", "cleanup", "closed"},
		{"discard", "closed", "done", "discard", ""},
	} {
		l := &store.Lane{ID: tc.id, Title: tc.id, State: tc.state, FollowEnd: tc.followEnd}
		if err := store.InsertLane(s.DB, l); err != nil {
			t.Fatal(err)
		}
		if err := store.Audit(s.DB, store.AuditRow{LaneID: l.ID, At: 199999, Before: tc.before,
			After: tc.state, Action: tc.action}); err != nil {
			t.Fatal(err)
		}
	}
	c := &Service{S: s, User: "test", Clock: func() int64 { return 200000 }}
	b, err := c.CatchUp("", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Landed) != 1 || b.Landed[0].Lane != "open-pr" || len(b.Stopped) != 5 {
		t.Fatalf("stopped work reported as landed: %+v", b)
	}
}
