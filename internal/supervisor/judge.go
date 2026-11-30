package supervisor

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
)

// Decision classes from rollout step 1 of docs/design/judge-lane.md: the ones
// that already have events.
const (
	ClassReviewDone     = "review_done"
	ClassWorkerStuck    = "worker_stuck"
	ClassWorkerQuestion = "worker_question"
)

// DecideDeadline is how long a decision has, in seconds, before its fallback
// applies. A verdict given later is stored late. The design's placeholder.
const DecideDeadline = 120

// fallbacks says what the kernel does for each class when a decision doesn't
// resolve: today's path. In shadow, today's path has already run when the
// decision is raised, so nothing here is applied.
var fallbacks = map[string]string{
	ClassReviewDone:     "the lane goes back to its worker with the findings",
	ClassWorkerStuck:    "the stale ladder's next step, nudge or park",
	ClassWorkerQuestion: "the question waits for the captain",
}

type decidePayload struct {
	Class      string `json:"class"`
	Head       string `json:"head,omitempty"`
	Occurrence string `json:"occurrence"`
	Deadline   int64  `json:"deadline"`
}

// judging reports whether l's repo has a judge block. Without one nothing is
// raised, so the repo behaves as before the judge existed. An unreadable
// repos.json counts as none: a shadow decision must never stop today's path.
func (sv *Supervisor) judging(l *store.Lane) bool {
	rc, err := devlane.LoadRepoConfig(sv.cfg.Home, l.Repo)
	if err != nil {
		sv.logf("lane %s: no judge decisions: %v", l.ID, err)
	}
	return err == nil && rc.Judge != nil
}

// raiseDecision queues a kernel.decide for l, once per class and occurrence.
// Call it in the same transaction as today's path for the same event.
func (sv *Supervisor) raiseDecision(q store.Q, l *store.Lane, runID int64, class, head, occurrence string) error {
	now := sv.now()
	_, _, err := store.InsertEvent(q, now, store.NewEvent{Source: "kernel", Type: "kernel.decide", LaneID: l.ID,
		RunID: runID, DedupKey: fmt.Sprintf("decide:%s:%s:%s", class, l.ID, occurrence),
		Payload: decidePayload{Class: class, Head: head, Occurrence: occurrence, Deadline: now + DecideDeadline}})
	return err
}

// decide runs the rule tier on a decision and stores its verdict as shadow, or
// late past the deadline. Rollout step 1 acts on no verdict: the lane, its
// runs and its messages are left as today's path left them.
func (sv *Supervisor) decide(ev *store.Event) (outcome, error) {
	var p decidePayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return outcome{}, reject("bad payload: %v", err)
	}
	fallback, ok := fallbacks[p.Class]
	if !ok {
		return outcome{}, reject("unknown decision class %q", p.Class)
	}
	l, err := store.GetLane(sv.S.DB, ev.LaneID)
	if errors.Is(err, store.ErrNotFound) {
		return outcome{}, reject("no lane %q", ev.LaneID)
	}
	if err != nil {
		return outcome{}, err
	}
	about := "occurrence " + p.Occurrence
	if p.Head != "" {
		about += " at " + p.Head
	}
	v, decided := ruleTier(p.Class)
	if !decided {
		detail := fmt.Sprintf("%s, %s: rule tier undecided; fallback: %s", p.Class, about, fallback)
		return outcome{detail, func(tx *sql.Tx) error {
			return sv.audit(tx, l, ev.RunID, ev.ID, "judge_fallback", detail)
		}}, nil
	}
	now := sv.now()
	v.LaneID, v.EventID, v.Class, v.Tier = l.ID, ev.ID, p.Class, "rule"
	v.SubjectHead, v.SubjectOccurrence, v.CreatedAt, v.DecidedAt = p.Head, p.Occurrence, ev.CreatedAt, now
	v.Status = store.VerdictShadow
	if now > p.Deadline {
		v.Status = store.VerdictLate
	}
	return outcome{fmt.Sprintf("%s verdict %s, not acted on", p.Class, v.Status), func(tx *sql.Tx) error {
		if err := store.InsertVerdict(tx, &v); err != nil {
			return err
		}
		return sv.audit(tx, l, ev.RunID, ev.ID, "judge_verdict", fmt.Sprintf("%s verdict %d (%s, rule tier): %s; %s",
			p.Class, v.ID, v.Status, v.Action, about))
	}}, nil
}

// ruleTier is the deterministic first tier. It decides only review_done:
// worker_stuck has no rule, and the rule tier never answers a worker question.
func ruleTier(class string) (store.Verdict, bool) {
	if class != ClassReviewDone {
		return store.Verdict{}, false
	}
	// The reviewer sends its findings as one free-text item with no
	// severity until rollout step 2, so that item counts as blocking.
	return reviewRule([]string{"blocking"})
}

// reviewRule gives fix when every finding is blocking and proceed when every
// one is a nit. Anything else is undecided. Each finding is ref i+1.
func reviewRule(severities []string) (store.Verdict, bool) {
	if len(severities) == 0 {
		return store.Verdict{}, false
	}
	all := func(sev string) bool {
		for _, s := range severities {
			if s != sev {
				return false
			}
		}
		return true
	}
	v := store.Verdict{Confidence: "high"}
	disposition := ""
	switch {
	case all("blocking"):
		v.Action, v.Reason, disposition = "fix", "every finding is blocking", "must_fix"
	case all("nit"):
		v.Action, v.Reason, disposition = "proceed", "every finding is a nit", "nit"
	default:
		return store.Verdict{}, false
	}
	for i := range severities {
		v.Items = append(v.Items, store.VerdictItem{Ref: i + 1, Disposition: disposition})
	}
	return v, true
}
