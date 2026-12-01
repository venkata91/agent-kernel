// Package lane is the lane state machine: an explicit transition table and a
// pure lookup over it. It does no I/O. The supervisor decides guards such as
// relaunch budgets before it picks the event name, so the table has none.
package lane

import "fmt"

// Lane kinds, chosen at submit and stored as the lane's pack.
const (
	KindDev    = "dev"    // change the code; complete hands the branch to delivery
	KindReport = "report" // investigate or answer; complete carries the findings and nothing is delivered
	// KindReview reviews another lane's change. Only the kernel makes one,
	// and closes it when it has the verdict.
	KindReview = "review"
	// KindJudge runs one decision a model tier makes (docs/design/judge-lane.md).
	// Only the kernel makes one, and closes it when it has the verdict.
	KindJudge = "judge"
)

// ParseKind checks a lane kind a captain can submit. Empty means KindDev.
func ParseKind(s string) (string, error) {
	switch s {
	case "":
		return KindDev, nil
	case KindDev, KindReport:
		return s, nil
	}
	return "", fmt.Errorf("unknown kind %q; use dev or report", s)
}

type State string

const (
	None      State = "" // before submit
	Queued    State = "queued"
	Running   State = "running"
	Parked    State = "parked"
	Verifying State = "verifying"
	Done      State = "done"
	Failed    State = "failed"
	Cancelled State = "cancelled"
	Closed    State = "closed"
)

var States = []State{None, Queued, Running, Parked, Verifying, Done, Failed, Cancelled, Closed}

type Event string

const (
	Submit            Event = "submit"
	Launch            Event = "launch"
	LaunchRefused     Event = "launch_refused"
	Pause             Event = "pause"
	Cancel            Event = "cancel"
	Progress          Event = "progress"
	NeedsDecision     Event = "needs_decision"
	Blocked           Event = "blocked"
	Complete          Event = "complete"
	Report            Event = "report" // a report lane's complete: the findings end the lane
	Fail              Event = "fail"
	RunLost           Event = "run_lost"
	RunLostFinal      Event = "run_lost_final"
	StalePark         Event = "stale_park"
	HarnessFailed     Event = "harness_failed"
	Answer            Event = "answer"
	Resume            Event = "resume"
	VerifyPass        Event = "verify_pass"
	VerifyReject      Event = "verify_reject"
	VerifyRejectFinal Event = "verify_reject_final"
	NoChange          Event = "no_change" // the kernel confirmed a dev lane's complete with no change
	Retry             Event = "retry"
	Cleanup           Event = "cleanup"
	Discard           Event = "discard"
)

var Events = []Event{Submit, Launch, LaunchRefused, Pause, Cancel, Progress, NeedsDecision, Blocked,
	Complete, Report, Fail, RunLost, RunLostFinal, StalePark, HarnessFailed, Answer, Resume, VerifyPass, VerifyReject,
	VerifyRejectFinal, NoChange, Retry, Cleanup, Discard}

type Actor string

const (
	Captain Actor = "captain"
	Worker  Actor = "worker"
	Kernel  Actor = "kernel"
)

var Actors = []Actor{Captain, Worker, Kernel}

// Park reasons, carried alongside the Parked state.
const (
	ReasonDecision = "decision"
	ReasonBlocked  = "blocked"
	ReasonPaused   = "paused"
	ReasonStale    = "stale"
)

type Rule struct {
	From   State
	Event  Event
	Actor  Actor
	To     State
	Reason string // park reason, set only when To == Parked
}

// Table is the complete set of legal transitions. Anything not listed is
// rejected.
var Table = []Rule{
	{None, Submit, Captain, Queued, ""},
	{None, Submit, Kernel, Queued, ""}, // a review lane

	{Queued, Launch, Kernel, Running, ""},
	{Queued, LaunchRefused, Kernel, Failed, ""},
	{Queued, Pause, Captain, Parked, ReasonPaused},
	{Queued, Cancel, Captain, Cancelled, ""},
	{Queued, Discard, Captain, Closed, ""},

	{Running, Progress, Worker, Running, ""},
	{Running, NeedsDecision, Worker, Parked, ReasonDecision},
	{Running, Blocked, Worker, Parked, ReasonBlocked},
	{Running, Complete, Worker, Verifying, ""},
	{Running, Report, Worker, Done, ""},
	{Running, Fail, Worker, Failed, ""},
	{Running, RunLost, Kernel, Queued, ""},
	{Running, RunLostFinal, Kernel, Failed, ""},
	{Running, StalePark, Kernel, Parked, ReasonStale},
	{Running, HarnessFailed, Kernel, Failed, ""},
	{Running, Pause, Captain, Parked, ReasonPaused},
	{Running, Cancel, Captain, Cancelled, ""},

	{Parked, Answer, Captain, Queued, ""},
	{Parked, Answer, Kernel, Queued, ""}, // the judge answered a worker's question
	{Parked, Resume, Captain, Queued, ""},
	{Parked, Cancel, Captain, Cancelled, ""},
	{Parked, Discard, Captain, Closed, ""},

	{Verifying, VerifyPass, Kernel, Done, ""},
	{Verifying, NoChange, Kernel, Done, ""},
	{Verifying, VerifyReject, Kernel, Queued, ""},
	{Verifying, VerifyRejectFinal, Kernel, Failed, ""},
	{Verifying, Cancel, Captain, Cancelled, ""},

	{Failed, Retry, Captain, Queued, ""},
	{Cancelled, Retry, Captain, Queued, ""},

	{Done, Cleanup, Captain, Closed, ""},
	{Failed, Cleanup, Captain, Closed, ""},
	{Cancelled, Cleanup, Captain, Closed, ""},
	{Done, Discard, Captain, Closed, ""},
	{Failed, Discard, Captain, Closed, ""},
	{Cancelled, Discard, Captain, Closed, ""},

	// The kernel closes a review lane once its verdict is in, or once the lane
	// it reviews stops waiting for it.
	{Queued, Discard, Kernel, Closed, ""},
	{Running, Discard, Kernel, Closed, ""},
	{Parked, Discard, Kernel, Closed, ""},
	{Done, Discard, Kernel, Closed, ""},
	{Failed, Discard, Kernel, Closed, ""},
	{Cancelled, Discard, Kernel, Closed, ""},
}

type InvalidError struct {
	From  State
	Event Event
	Actor Actor
}

func (e *InvalidError) Error() string {
	from := string(e.From)
	if from == "" {
		from = "(none)"
	}
	return fmt.Sprintf("no transition from %s on %s by %s", from, e.Event, e.Actor)
}

// Next returns the rule for (from, ev, actor) or an *InvalidError.
func Next(from State, ev Event, actor Actor) (Rule, error) {
	for _, r := range Table {
		if r.From == from && r.Event == ev && r.Actor == actor {
			return r, nil
		}
	}
	return Rule{}, &InvalidError{from, ev, actor}
}

// Terminal reports whether no further work happens in s without a captain
// command.
func Terminal(s State) bool {
	switch s {
	case Done, Failed, Cancelled, Closed:
		return true
	}
	return false
}
