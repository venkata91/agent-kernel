package supervisor

import (
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
)

// CachedPRSummary applies the poller's CI rules to a stored read. Ready also
// requires the kernel reviewer's approval of this exact head, not a judge's
// decision to proceed over findings. It is advice, never merge authority.
func CachedPRSummary(l *store.Lane, st *devlane.PRStatus, deliveredHead string) (ci, review string, ready bool) {
	f := factsOf(st, l, deliveredHead)
	ci, review = "pending", "pending"
	switch {
	case f.failing():
		ci = "red"
	case f.green:
		ci = "green"
	case !st.RequiredKnown || !f.matches:
		ci = "unknown"
	}
	switch {
	case f.changesAsked:
		review = "changes_requested"
	case l.ProceedVerdict != 0:
		review = "judge_override"
	case st.Head != "" && l.ReviewedHead == st.Head:
		review = "approved"
	}
	return ci, review, f.green && review == "approved"
}
