package supervisor

import (
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
)

// CachedPRSummary applies the poller's CI rules to a stored read. A configured
// review must approve this exact head; a judge override is never approval.
// With review off there is no review to wait for. This is not merge authority.
func CachedPRSummary(l *store.Lane, st *devlane.PRStatus, deliveredHead string, reviewEnabled bool) (ci, review string, ready bool) {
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
	case !reviewEnabled:
		review = "none"
	}
	return ci, review, f.green && (review == "approved" || review == "none")
}
