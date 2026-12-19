package supervisor

import (
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
)

type MoveClass string

const (
	MoveLanded    MoveClass = "landed"
	MoveDelivered MoveClass = "delivered"
	MoveStopped   MoveClass = "stopped"
)

// ClassifyMove is the shared catch-up and snapshot classification of a lane's
// latest move. Cleanup alone is not evidence that the work landed.
func ClassifyMove(l *store.Lane, m store.AuditRow) MoveClass {
	if l.ReviewOf != "" || l.JudgeOf != "" {
		return ""
	}
	switch lane.State(l.State) {
	case lane.Done, lane.Following:
		if l.FollowEnd == "closed" {
			return MoveStopped
		}
		if lane.State(l.State) == lane.Following {
			return MoveDelivered
		}
		return MoveLanded
	case lane.Closed:
		if m.Action == string(lane.Discard) || m.Before == string(lane.Failed) ||
			m.Before == string(lane.Cancelled) || l.FollowEnd == "closed" {
			return MoveStopped
		}
		return MoveLanded
	case lane.Failed, lane.Cancelled:
		return MoveStopped
	case lane.Parked:
		if l.ParkedReason != lane.ReasonDecision {
			return MoveStopped
		}
	}
	return ""
}
