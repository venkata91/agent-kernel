// Package worker is the worker side of the protocol: declarations a worker
// makes (progress, needs_decision, blocked, complete, fail), the notes it
// proposes for memory, and the hook reports its harness makes. Each one
// carries the run's incarnation token and becomes an event; the supervisor
// checks the token again when it consumes the event, since a run can be
// replaced in between.
package worker

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/memory"
	"github.com/venkata91/agent-kernel/internal/store"
)

const (
	Progress      = "progress"
	NeedsDecision = "needs_decision"
	Blocked       = "blocked"
	Complete      = "complete"
	Fail          = "fail"
)

var Kinds = []string{Progress, NeedsDecision, Blocked, Complete, Fail}

// A reviewer's verdicts. Its complete carries one, with the findings or the
// summary as the note.
const (
	VerdictApprove = "approve"
	VerdictChanges = "changes"
)

type Declaration struct {
	Kind string `json:"kind"`
	// Note is the progress note, blocked or fail reason, or complete summary
	// (a report lane's findings).
	Note           string   `json:"note,omitempty"`
	NoChange       bool     `json:"no_change,omitempty"` // complete: the task needs no change, and Note says why
	Verdict        string   `json:"verdict,omitempty"`   // complete: a reviewer's verdict
	WaitMinutes    int      `json:"wait_minutes,omitempty"`
	Question       string   `json:"question,omitempty"`
	Options        []string `json:"options,omitempty"`
	Recommendation string   `json:"recommendation,omitempty"`
	// MemoryUsed (complete): ids of memory notes the worker relied on that
	// held. Each confirmed note its brief showed counts as reinforced, so it
	// does not age out.
	MemoryUsed []int64 `json:"memory_used,omitempty"`
	// Findings (complete, verdict changes): a reviewer's findings with
	// severities, on a review lane that takes them. validate renders them
	// into Note.
	Findings []store.Finding `json:"findings,omitempty"`
	// Judgement (complete): a judge lane's verdict.
	Judgement *Judgement `json:"judgement,omitempty"`
	// SideFindings (complete): problems the worker saw outside its task.
	SideFindings []string `json:"side_findings,omitempty"`
	PRTitle      *string  `json:"pr_title,omitempty"`
	PRBody       *string  `json:"pr_body,omitempty"`
}

// ErrStale means the token does not belong to the lane's current, unended
// run. The worker must stop.
var ErrStale = errors.New("stale token: this run has ended or been replaced; stop now and change nothing")

// Limits on side findings. Longer ones are refused, never clipped.
const (
	MaxSideFindings    = 5
	MaxSideFindingText = 500
)

// MaxWaitMinutes caps a declared wait, so a worker cannot opt out of the
// stale checks indefinitely.
const MaxWaitMinutes = 120

// CurrentRun returns the run token belongs to, or ErrStale.
func CurrentRun(q store.Q, token string) (*store.Run, error) {
	if token == "" {
		return nil, ErrStale
	}
	r, err := store.GetRunByToken(q, token)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrStale
	}
	if err != nil {
		return nil, err
	}
	l, err := store.GetLane(q, r.LaneID)
	if err != nil {
		return nil, err
	}
	if r.Phase == store.PhaseExited || l.CurrentRunID != r.ID {
		return nil, ErrStale
	}
	return r, nil
}

func validate(d *Declaration) error {
	d.Note = strings.TrimSpace(d.Note)
	if len(d.SideFindings) > 0 {
		if d.Kind != Complete || d.Verdict != "" || d.Judgement != nil {
			return errors.New("only complete takes side findings")
		}
		if len(d.SideFindings) > MaxSideFindings {
			return fmt.Errorf("%d side findings; report at most %d", len(d.SideFindings), MaxSideFindings)
		}
		for i, f := range d.SideFindings {
			f = strings.TrimSpace(f)
			switch n := len([]rune(f)); {
			case n == 0:
				return fmt.Errorf("side finding %d has no text", i+1)
			case n > MaxSideFindingText:
				return fmt.Errorf("side finding %d is %d characters; shorten it to %d", i+1, n, MaxSideFindingText)
			}
			d.SideFindings[i] = f
		}
	}
	switch d.Kind {
	case Progress:
		if d.WaitMinutes < 0 || d.WaitMinutes > MaxWaitMinutes {
			return fmt.Errorf("wait_minutes must be 0..%d", MaxWaitMinutes)
		}
	case NeedsDecision:
		if strings.TrimSpace(d.Question) == "" {
			return errors.New("needs_decision needs a question")
		}
	case Blocked, Fail:
		if d.Note == "" {
			return fmt.Errorf("%s needs a reason", d.Kind)
		}
	case Complete:
		if d.NoChange && d.Note == "" {
			return errors.New("complete with no_change needs a summary saying why no change is needed")
		}
		if len(d.Findings) > 0 {
			if d.Verdict != VerdictChanges {
				return errors.New("only request_changes takes findings")
			}
			if err := checkFindings(d.Findings); err != nil {
				return err
			}
			d.Note = RenderFindings(d.Findings)
		}
		switch {
		case d.Judgement != nil && (d.Verdict != "" || d.NoChange || len(d.MemoryUsed) > 0):
			return errors.New("a judgement takes nothing else")
		case d.Verdict != "" && d.Verdict != VerdictApprove && d.Verdict != VerdictChanges:
			return fmt.Errorf("unknown verdict %q", d.Verdict)
		case d.Verdict == VerdictChanges && d.Note == "":
			return errors.New("request_changes needs the findings")
		case d.Verdict != "" && d.NoChange:
			return errors.New("a verdict takes no no_change")
		}
	default:
		return fmt.Errorf("unknown declaration %q", d.Kind)
	}
	return nil
}

// Declare records a worker declaration. Repeating a terminal declaration
// (anything but progress) returns the first event instead of a new one.
func Declare(s *store.Store, now int64, token string, d Declaration) (int64, error) {
	if err := validate(&d); err != nil {
		return 0, err
	}
	r, err := CurrentRun(s.DB, token)
	if err != nil {
		return 0, err
	}
	l, err := store.GetLane(s.DB, r.LaneID)
	if err != nil {
		return 0, err
	}
	review, judge := l.Pack == lane.KindReview, l.Pack == lane.KindJudge
	hasPR := d.PRTitle != nil || d.PRBody != nil
	if hasPR && (d.Kind != Complete || l.Pack != lane.KindDev || (l.Delivery != "" && l.Delivery != "pr") || d.NoChange) {
		return 0, errors.New("pr_title and pr_body are only for complete with a change on a pr delivery")
	}
	if d.Kind == Complete && l.Pack == lane.KindDev && (l.Delivery == "" || l.Delivery == "pr") && !d.NoChange {
		if (l.PRURL == "" || hasPR) && (d.PRTitle == nil || d.PRBody == nil) {
			return 0, errors.New("complete for pr delivery requires both pr_title and pr_body")
		}
	}
	if judge && (d.Kind != Complete || d.Judgement == nil) {
		return 0, errors.New("you are judging: call one of your verdict tools, or undecided")
	}
	if d.Kind == Complete || d.Kind == NeedsDecision || d.Kind == Fail {
		switch {
		case !judge && d.Judgement != nil:
			return 0, errors.New("only a judge lane gives a judgement")
		case review && l.Severities && d.Verdict == VerdictChanges && len(d.Findings) == 0:
			return 0, errors.New("this review takes findings with severities: pass each finding with its severity")
		case review && !l.Severities && len(d.Findings) > 0:
			return 0, errors.New("this review takes its findings as text")
		case review && d.Kind == NeedsDecision:
			return 0, errors.New("you are reviewing: put what is unclear in request_changes, or call blocked")
		case review && d.Kind == Fail:
			return 0, errors.New("you are reviewing: call request_changes, or blocked")
		case review && d.Verdict == "":
			return 0, errors.New("you are reviewing: call approve or request_changes")
		case !review && d.Verdict != "":
			return 0, errors.New("only a reviewer gives a verdict; call complete")
		case d.Kind == Complete && d.Note == "" && l.Pack == lane.KindReport:
			return 0, errors.New("this is a report task: pass your findings in full as the summary")
		}
		if judge {
			spec, err := ParseJudgeSpec(l)
			if err != nil {
				return 0, err
			}
			if err := spec.Check(d.Judgement); err != nil {
				return 0, err
			}
		}
	}
	key := fmt.Sprintf("worker:%d:%s", r.ID, d.Kind)
	if d.Kind == Progress {
		key += ":" + nonce()
	}
	id, _, err := store.InsertEvent(s.DB, now, store.NewEvent{Source: "worker", Type: "worker." + d.Kind,
		LaneID: r.LaneID, RunID: r.ID, Token: token, DedupKey: key, Payload: d})
	return id, err
}

// Read is the event a worker makes when it reads its captain messages.
const Read = "read"

// Doorbell is typed into a running worker that has unread messages. It stays
// one short line: session backends flatten newlines, and tmux can drop the
// Enter after a long paste.
const Doorbell = `agent-kernel: the captain sent you a message. Call the read_messages tool now (or run "$AK_BIN" worker read) and follow it.`

// ReadMessages returns the lane's unacked messages and records an event that
// acknowledges them. The supervisor applies the ack, so a message read by a
// run that ended first is delivered again.
func ReadMessages(s *store.Store, now int64, token string) ([]store.Message, error) {
	r, err := CurrentRun(s.DB, token)
	if err != nil {
		return nil, err
	}
	ms, err := store.Messages(s.DB, r.LaneID, true)
	if err != nil || len(ms) == 0 {
		return nil, err
	}
	through := ms[len(ms)-1].Seq
	_, _, err = store.InsertEvent(s.DB, now, store.NewEvent{Source: "worker", Type: "worker." + Read, LaneID: r.LaneID,
		RunID: r.ID, Token: token, DedupKey: fmt.Sprintf("worker:%d:read:%d", r.ID, through),
		Payload: map[string]int{"through": through}})
	return ms, err
}

// Hook records a harness hook report; detail says why for a fatal one.
// Reports from stale runs are dropped with ErrStale; callers in hook context
// should ignore it.
func Hook(s *store.Store, now int64, token, kind, harnessEvent, detail string) error {
	r, err := CurrentRun(s.DB, token)
	if err != nil {
		return err
	}
	_, _, err = store.InsertEvent(s.DB, now, store.NewEvent{Source: "hook", Type: "hook." + kind, LaneID: r.LaneID,
		RunID: r.ID, Token: token, DedupKey: fmt.Sprintf("hook:%d:%s", r.ID, nonce()),
		Payload: map[string]string{"event": harnessEvent, "detail": detail}})
	return err
}

// Remember is the event a worker makes to propose a memory note.
const Remember = "remember"

// Learning is a note a worker proposes for its repo's memory.
type Learning struct {
	Note     string `json:"note"`
	Until    string `json:"until,omitempty"`    // a label for when it stops holding; makes the note perishable
	Corrects int64  `json:"corrects,omitempty"` // a note this one says is wrong
}

// Propose records a learning for the supervisor to add to the repo's memory
// as an unreviewed note. Text the rules would refuse is refused here, so the
// worker can fix it; proposing the same text again in one run is a no-op.
func Propose(s *store.Store, now int64, token string, n Learning) (int64, error) {
	text, err := memory.CheckText(n.Note)
	if err != nil {
		return 0, err
	}
	if n.Until, err = memory.CheckUntil(n.Until); err != nil {
		return 0, err
	}
	n.Note = text
	if n.Corrects < 0 {
		return 0, errors.New("corrects must be a note id")
	}
	if n.Corrects > 0 {
		if m, err := store.GetMemory(s.DB, n.Corrects); err == nil && m.Scope == memory.User {
			return 0, fmt.Errorf("#%d is a note from the user, and corrects takes only a note about this repo. Say in "+
				"your note that #%d doesn't hold here, and leave corrects out", m.ID, m.ID)
		} else if err == nil && memory.Protected(m) {
			return 0, fmt.Errorf("#%d is a note the user wrote or pinned, and corrects can't name one. Say in your "+
				"note that #%d doesn't hold and why, and leave corrects out; the user decides", m.ID, m.ID)
		}
	}
	r, err := CurrentRun(s.DB, token)
	if err != nil {
		return 0, err
	}
	l, err := store.GetLane(s.DB, r.LaneID)
	if err != nil {
		return 0, err
	}
	switch l.Pack {
	case lane.KindReview:
		return 0, errors.New("you are reviewing, and a reviewer saves no notes: put what you found in your verdict")
	case lane.KindJudge:
		return 0, errors.New("you are judging, and a judge saves no notes")
	}
	// The supervisor checks again when it saves the note; this tells the
	// worker now. The repo key only names the budget in the refusal.
	if err := memory.CheckSize(memory.Note{Scope: memory.Repo, Repo: "this repo", Text: text, Until: n.Until, Source: memory.FromWorker,
		LaneID: l.ID, Corrects: n.Corrects}); err != nil {
		return 0, err
	}
	// Without a key the supervisor refuses the note anyway.
	if key, err := memory.LaneKey(s.DB, l); err == nil {
		if err := memory.Dropped(s.DB, key, text); err != nil {
			return 0, err
		}
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%d\x00%s", memory.Normalize(text), n.Corrects, n.Until))
	id, _, err := store.InsertEvent(s.DB, now, store.NewEvent{Source: "worker", Type: "worker." + Remember,
		LaneID: r.LaneID, RunID: r.ID, Token: token,
		DedupKey: fmt.Sprintf("worker:%d:remember:%x", r.ID, sum[:8]), Payload: n})
	return id, err
}

func nonce() string {
	var b [8]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
