package bearings

import (
	"testing"

	"github.com/venkata91/agent-kernel/internal/store"
)

func TestReviewConfigurationInSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name, laneReview, repoConfig, want string
		ready                              bool
	}{
		{"default off", "", "{}", "none", true},
		{"repo on", "", `{"review":true}`, "pending", false},
		{"lane on", "on", "{}", "pending", false},
		{"lane off overrides repo", "off", `{"review":true}`, "none", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fixture(t)
			l, err := store.GetLane(s.DB, "l07")
			if err != nil {
				t.Fatal(err)
			}
			l.ReviewedHead, l.Review = "", tc.laneReview
			if err := store.SaveLane(s.DB, l, clock); err != nil {
				t.Fatal(err)
			}
			if err := store.SetRepoConfig(s.DB, l.Repo, tc.repoConfig); err != nil {
				t.Fatal(err)
			}
			b, err := Snapshot(s, Options{Now: clock})
			if err != nil {
				t.Fatal(err)
			}
			found, ready := false, false
			for _, it := range b.Underway {
				if it.Lane == l.ID {
					found = it.PR != nil && it.PR.Review == tc.want
				}
			}
			for _, it := range b.YourCall {
				ready = ready || it.Lane == l.ID && it.Kind == "merge_ready"
			}
			if !found || ready != tc.ready {
				t.Fatalf("want review %s, ready %v; matching review=%v, ready=%v", tc.want, tc.ready, found, ready)
			}
		})
	}
}
