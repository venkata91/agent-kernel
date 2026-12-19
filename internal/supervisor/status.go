package supervisor

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
)

// DefaultBusyStale is the status overlay threshold when none is configured.
const DefaultBusyStale = 30 * 60

type LaneView struct {
	store.Lane
	Run       *store.Run // the current run, if any
	Activity  string     // derived from hooks and declared waits
	Questions []store.Decision
	Unread    []store.Message // captain messages no worker will read; see Unread
	Dead      []store.Event   // the lane's events the supervisor gave up on, newest first
	// RelaunchWait is what holds a queued lane's relaunch, as last audited,
	// and WaitSince when that began; see leftovers and recheckWaits.
	RelaunchWait string
	WaitSince    int64
	// PrepSince is when a queued lane's worktree prep began, 0 if none is
	// under way; see Preparing.
	PrepSince int64
	// ReasonByWorker is whether OutcomeReason is a worker's own blocked or
	// fail note rather than the kernel's words.
	ReasonByWorker bool
}

// ReasonByWorker reports whether a worker's report wrote l's OutcomeReason.
func ReasonByWorker(q store.Q, l *store.Lane) (bool, error) {
	if l.OutcomeReason == "" {
		return false, nil
	}
	actor, err := store.MoveActor(q, l.ID, l.OutcomeReason)
	return actor == string(lane.Worker), err
}

// reviewerWords match kernel lines that end in a reviewer's own words (its
// findings, or why its lane ended) or in the end of a dead run's screen. See
// reviewed. Each lead is the kernel's exact prefix, so a copy of it inside the
// quoted words stays quoted.
var reviewerWords = []*regexp.Regexp{
	regexp.MustCompile(`(?s)^((?:failed verification: )?review by lane \S+ asked for changes): (.*)$`),
	regexp.MustCompile(`(?s)^(review could not finish: review lane \S+ ended \S+): (.*)$`),
	regexp.MustCompile(`(?s)^(review could not finish: review lane \S+ could not run): (.*)$`),
	regexp.MustCompile(`(?s)^(lane \S+ approved \S+): (.*)$`),
	regexp.MustCompile(`(?s)^(harness process exited(?: \(last hook [^)]*\))?(?:; relaunch (?:\d+ of \d+|budget spent))?); screen ends: (.*)$`),
}

// SplitWords splits a kernel reason or audit detail into the kernel's lead
// and the words a worker or reviewer wrote, which must reach the captain
// quoted. byWorker means all of it is a worker's.
func SplitWords(text string, byWorker bool) (lead, words string) {
	if byWorker {
		return "", text
	}
	for _, re := range reviewerWords {
		if m := re.FindStringSubmatch(text); m != nil {
			return m[1], m[2]
		}
	}
	return text, ""
}

// SplitActivity splits a run's activity into the kernel's lead and the note
// the worker gave with a declared wait.
func SplitActivity(r *store.Run, activity string) (lead, note string) {
	if r != nil && r.WaitReason != "" {
		if lead, ok := strings.CutSuffix(activity, ": "+r.WaitReason); ok {
			return lead, r.WaitReason
		}
	}
	return activity, ""
}

// DeadText says what went wrong with a dead event. Its error can echo a
// worker's text: a push rejection can name the worker's files.
func DeadText(e *store.Event) string { return DeadLead(e) + ": " + e.LastError }

// DeadLead is the kernel's part of DeadText.
func DeadLead(e *store.Event) string {
	return fmt.Sprintf("event %d %s went dead after %d attempts", e.ID, e.Type, e.Attempts)
}

// Status is a read-only view for the CLI. It needs no leader lock.
func Status(s *store.Store, now, busyStale int64) ([]LaneView, error) {
	lanes, err := store.ListLanes(s.DB, "")
	if err != nil {
		return nil, err
	}
	out := make([]LaneView, 0, len(lanes))
	for _, l := range lanes {
		v := LaneView{Lane: l}
		if v.ReasonByWorker, err = ReasonByWorker(s.DB, &l); err != nil {
			return nil, err
		}
		if l.CurrentRunID != 0 {
			if v.Run, err = store.GetRun(s.DB, l.CurrentRunID); err != nil {
				return nil, err
			}
			v.Activity = Activity(v.Run, now, busyStale)
		}
		if l.State == string(lane.Verifying) {
			v.Activity = VerifyActivity(&l)
		}
		if l.State == string(lane.Queued) && l.CurrentRunID != 0 {
			w, err := relaunchWait(s.DB, l.ID)
			if err != nil {
				return nil, err
			}
			if v.RelaunchWait, v.WaitSince = w.Detail, w.Since; v.RelaunchWait != "" {
				v.Activity = v.RelaunchWait
			}
		}
		if err := v.NotePrep(s.DB, now); err != nil {
			return nil, err
		}
		if v.Questions, err = store.Decisions(s.DB, l.ID, true); err != nil {
			return nil, err
		}
		ms, err := store.Messages(s.DB, l.ID, true)
		if err != nil {
			return nil, err
		}
		v.Unread = Unread(&l, ms)
		if v.Dead, err = store.ListEvents(s.DB, "dead", l.ID, 5); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// NotePrep shows a queued lane whose worktree is being prepared.
func (v *LaneView) NotePrep(q store.Q, now int64) error {
	if v.State != string(lane.Queued) || v.RelaunchWait != "" {
		return nil
	}
	at, err := Preparing(q, v.ID)
	if err != nil || at == 0 {
		return err
	}
	v.PrepSince, v.Activity = at, PrepActivity(at, now)
	return nil
}

// Unread picks the lane's captain messages that no worker will read: the
// doorbell gave up on them, or the lane finished first. A closed lane has
// none: nothing can be done about them any more.
func Unread(l *store.Lane, ms []store.Message) []store.Message {
	var out []store.Message
	if l.State == string(lane.Closed) {
		return nil
	}
	for _, m := range ms {
		if m.AckedAt == 0 && (m.GaveUpAt > 0 || l.State == string(lane.Done)) {
			out = append(out, m)
		}
	}
	return out
}

// ActivityStuckLaunch is Activity for a failed launch whose session the
// kernel can't kill.
const ActivityStuckLaunch = "session survives a failed launch"

// Activity describes what a run is doing. A worker busy for longer than
// busyStale with no hook and no declared wait shows as busy-stale; v0 only
// reports it.
func Activity(r *store.Run, now, busyStale int64) string {
	switch {
	case r == nil || r.Phase == store.PhaseExited:
		return ""
	case stuckLaunch(r):
		return ActivityStuckLaunch
	case r.Phase == store.PhaseLaunching:
		return "launching"
	case r.Busy == "":
		return "starting"
	case r.WaitUntil > now:
		return fmt.Sprintf("waiting %dm: %s", (r.WaitUntil-now+59)/60, r.WaitReason)
	case r.Busy == adapter.HookBusy && now-r.LastActivityAt > busyStale:
		return fmt.Sprintf("busy-stale: no activity for %dm", (now-r.LastActivityAt)/60)
	case r.Busy == adapter.HookIdle:
		s := fmt.Sprintf("idle %ds", now-r.LastHookAt)
		if r.Nudges > 0 {
			s += fmt.Sprintf(", nudged %d", r.Nudges)
		}
		return s
	}
	return r.Busy
}
