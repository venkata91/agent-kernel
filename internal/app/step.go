package app

import (
	"fmt"

	"github.com/venkata91/agent-kernel/internal/lane"
)

// StepKind is what an app decides a lane does next. The kernel turns it into
// a transition by the lane's state, through the table below, so an app never
// names a lane event itself.
type StepKind string

const (
	// Wait: no transition. The change, if any, still commits.
	Wait StepKind = "wait"
	// Done: the lane's work is finished and handed on.
	Done StepKind = "done"
	// NoChange: the lane is finished with nothing to hand on.
	NoChange StepKind = "no_change"
	// Follow: the lane is handed on and the app keeps watching it.
	Follow StepKind = "follow"
	// BackToWorker: the lane goes back to its worker with Feedback. From
	// verifying it uses one of the lane's reject rounds, and the kernel makes
	// it BackToWorkerFinal once they run out.
	BackToWorker StepKind = "back_to_worker"
	// BackToWorkerFinal: the lane fails.
	BackToWorkerFinal StepKind = "back_to_worker_final"
	// Ask: the lane parks for the captain.
	Ask StepKind = "ask"
	// Landed and Withdrawn: what a watched lane handed on was taken, or
	// dropped.
	Landed    StepKind = "landed"
	Withdrawn StepKind = "withdrawn"
	// Close: the lane closes, its workspace released.
	Close StepKind = "close"
)

// Step is an app's decision for a lane.
type Step struct {
	Kind StepKind
	// Result is the event's result. For BackToWorker the kernel writes it
	// from Reason.
	Result string
	// Detail is the transition's audit detail.
	Detail string
	// Reason and Feedback are for BackToWorker: the one-line cause, and what
	// the worker reads.
	Reason   string
	Feedback string
	// NoRejectLimit is for an app that owns its own bounded retry policy.
	NoRejectLimit bool
}

// Steps from finishing stay spelled verifying until the state is renamed
// (phase 4). The design's Ask from finishing has no use yet, so it has no row.
var steps = []struct {
	kind StepKind
	from lane.State
	ev   lane.Event
}{
	{Done, lane.Verifying, lane.VerifyPass},
	{NoChange, lane.Verifying, lane.NoChange},
	{Follow, lane.Verifying, lane.Follow},
	{BackToWorker, lane.Verifying, lane.VerifyReject},
	{BackToWorkerFinal, lane.Verifying, lane.VerifyRejectFinal},
	{Ask, lane.Verifying, lane.ReviewLimit},
	// A lane with a PR whose PR merged or closed before its change was pushed.
	{Landed, lane.Verifying, lane.PRMerged},
	{Withdrawn, lane.Verifying, lane.PRClosed},

	// A watched lane: a fix round, a stop for the captain, or its end.
	{BackToWorker, lane.Following, lane.FollowUp},
	{Ask, lane.Following, lane.FollowStop},
	{Landed, lane.Following, lane.PRMerged},
	{Landed, lane.Parked, lane.PRMerged},
	{Withdrawn, lane.Following, lane.PRClosed},
	{Withdrawn, lane.Parked, lane.PRClosed},

	{Close, lane.Done, lane.Cleanup},
}

// Transition is the lane event a step from state from makes, by the kernel.
// Wait makes none.
func Transition(k StepKind, from lane.State) (lane.Event, error) {
	if k == Wait {
		return "", nil
	}
	for _, s := range steps {
		if s.kind == k && s.from == from {
			return s.ev, nil
		}
	}
	return "", fmt.Errorf("no %s step from %s", k, from)
}
