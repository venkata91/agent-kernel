package supervisor

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/app"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// Rollout step 3 of docs/design/judge-lane.md: a verdict on one of the
// kernel's own decisions applies if its subject still needs deciding and the
// verdict came in time (hard rule 9) and breaks no other hard rule. Otherwise
// the class's fallback, today's path, applies.

// MaxJudgeLooks caps the wait and extra nudge verdicts applied to one run
// (hard rule 8). The design's placeholder.
const MaxJudgeLooks = 2

// subject is what a kernel decision is about, read again when it settles.
type subject interface {
	// stale says why the decision no longer needs one, or "". The change it
	// returns, if any, is what runs instead (a declared wait re-arms, say).
	stale(eventID int64) (string, func(tx *sql.Tx) error, error)
	// refuse names the hard rule v breaks, and how, or returns "".
	refuse(v *store.Verdict) (rule, why string, err error)
	// act applies v. Any I/O runs here, before the change it returns.
	act(eventID int64, v *store.Verdict) (string, func(tx *sql.Tx) error, error)
	// fallback applies the class's fallback. v is the verdict that wasn't
	// applied, or nil.
	fallback(eventID int64, v *store.Verdict) (string, func(tx *sql.Tx) error, error)
}

func (sv *Supervisor) subjectOf(d decision) (subject, error) {
	if p := sv.policy(d); p != nil && p.Subject != nil {
		s, err := p.Subject(d.app())
		return appSubject{s}, err
	}
	switch d.p.Class {
	case ClassWorkerStuck:
		var run, mark int64
		if _, err := fmt.Sscanf(d.p.Occurrence, "busy:%d:%d", &run, &mark); err == nil {
			r, err := sv.stuckRun(run)
			return &busySubject{sv: sv, d: d, r: r, at: mark}, err
		}
		if _, err := fmt.Sscanf(d.p.Occurrence, "idle:%d:%d", &run, &mark); err != nil {
			return nil, fmt.Errorf("worker_stuck occurrence %q: %v", d.p.Occurrence, err)
		}
		r, err := sv.stuckRun(run)
		return &idleSubject{sv: sv, d: d, r: r, hook: mark}, err
	case ClassWorkerQuestion:
		id, err := strconv.ParseInt(d.p.Occurrence, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("worker_question occurrence %q: %v", d.p.Occurrence, err)
		}
		q, err := store.GetDecision(sv.S.DB, id)
		if err != nil {
			return nil, err
		}
		open, err := store.Decisions(sv.S.DB, d.l.ID, true)
		if err != nil {
			return nil, err
		}
		l := *d.l
		return &questionSubject{sv: sv, d: d, l: &l, q: q, open: len(open)}, nil
	case ClassSideFinding:
		var run int64
		var idx int
		if _, err := fmt.Sscanf(d.p.Occurrence, "%d:%d", &run, &idx); err != nil {
			return nil, fmt.Errorf("side_finding occurrence %q: %v", d.p.Occurrence, err)
		}
		f, err := store.GetSideFinding(sv.S.DB, run, idx)
		if err != nil {
			return nil, err
		}
		return &sideSubject{sv: sv, d: d, f: f}, nil
	}
	return nil, fmt.Errorf("no subject for class %q", d.p.Class)
}

func (sv *Supervisor) stuckRun(id int64) (*store.Run, error) {
	r, err := store.GetRun(sv.S.DB, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	return r, err
}

// settle ends decision d. v is the verdict that decided it, or nil when none
// did. A v whose status is already set (passed up with no tier left, or a
// strong verdict that disagrees with the cheap one it was passed) is stored
// as it is, and the fallback applies. note says how d got here.
func (sv *Supervisor) settle(eventID int64, d decision, v *store.Verdict, note string) (outcome, error) {
	s, err := sv.subjectOf(d)
	if err != nil {
		return outcome{}, err
	}
	candidate := v != nil && v.Status == ""
	if v != nil {
		v.RunID = d.run
	}
	keep := func(tx *sql.Tx, note string) error {
		if v == nil {
			return nil
		}
		return sv.storeVerdict(tx, d, eventID, v, note)
	}
	stale, still, err := s.stale(eventID)
	if err != nil {
		return outcome{}, err
	}
	if stale != "" {
		if candidate {
			v.Status = store.VerdictStale
		}
		detail := fmt.Sprintf("%s, %s: %s, so nothing is decided", d.p.Class, d.about(), stale)
		return outcome{detail, then(func(tx *sql.Tx) error {
			if err := keep(tx, stale); err != nil {
				return err
			}
			return sv.audit(tx, d.l, d.run, eventID, "judge_stale", detail)
		}, still)}, nil
	}
	why, action := note, "judge_fallback"
	if candidate {
		rule, broke := "", ""
		if sv.now() <= d.p.Deadline && v.Action != "escalate" {
			if rule, broke, err = s.refuse(v); err != nil {
				return outcome{}, err
			}
		}
		switch {
		case sv.now() > d.p.Deadline:
			v.Status, why = store.VerdictLate, "the verdict came after the deadline"
		case rule != "":
			v.Status, v.Rule, action = store.VerdictRefused, rule, "judge_refused"
			why = fmt.Sprintf("the %s tier's %s breaks %s: %s", v.Tier, v.Action, rule, broke)
		case v.Action == "escalate":
			v.Status, why = store.VerdictApplied, fmt.Sprintf("the %s tier escalated to the captain", v.Tier)
		default:
			v.Status = store.VerdictApplied
			result, apply, err := s.act(eventID, v)
			if err != nil {
				return outcome{}, err
			}
			return outcome{result, then(func(tx *sql.Tx) error { return keep(tx, note) }, apply)}, nil
		}
	}
	draft := v
	if v != nil && v.Status == store.VerdictLate {
		draft = nil // rule 9: a late verdict applies nothing, not even as a draft
	}
	result, apply, err := s.fallback(eventID, draft)
	if err != nil {
		return outcome{}, err
	}
	return outcome{fmt.Sprintf("%s: %s; fallback: %s", d.p.Class, why, result), then(func(tx *sql.Tx) error {
		if err := keep(tx, why); err != nil {
			return err
		}
		detail := fmt.Sprintf("%s, %s: %s; fallback: %s", d.p.Class, d.about(), why, result)
		if v != nil && v.Status == store.VerdictRefused {
			detail = fmt.Sprintf("verdict %d refused: %s", v.ID, detail)
		}
		return sv.audit(tx, d.l, d.run, eventID, action, detail)
	}, apply)}, nil
}

// decisionEvent stands in for the event a decision was raised from, for the
// paths that take one.
func decisionEvent(eventID int64, d decision) *store.Event {
	return &store.Event{ID: eventID, RunID: d.run, LaneID: d.l.ID}
}

// ---- review_done from the kernel's reviewer ----

type reviewSubject struct {
	sv   *Supervisor
	k    app.Kernel
	d    decision
	l, c *store.Lane // the lane, and the review lane
}

func (s *reviewSubject) Stale(int64) (string, app.Change, error) {
	l := s.l
	if s.c == nil || l.State != string(lane.Verifying) || l.VerifyStep != StepJudge || l.ReviewLane != s.c.ID ||
		s.d.run != l.CurrentRunID {
		return "the lane no longer waits on this review", nil, nil
	}
	return "", nil, nil
}

// blocking is the review's blocking findings. A review without severities
// counts as one blocking finding.
func (s *reviewSubject) blocking() []store.Finding {
	var out []store.Finding
	for _, f := range s.c.Findings {
		if f.Severity == worker.SevBlocking {
			out = append(out, f)
		}
	}
	return out
}

func (s *reviewSubject) blocks() bool { return !s.c.Severities || len(s.blocking()) > 0 }

func (s *reviewSubject) Refuse(v *store.Verdict) (string, string, error) {
	if v.Action != "rereview" {
		return "", "", nil
	}
	done, err := store.Rereviewed(s.sv.S.DB, s.l.ID, s.c.StartAt)
	if err != nil || !done {
		return "", "", err
	}
	return "rule 5", fmt.Sprintf("head %s was already reviewed again once", short(s.c.StartAt)), nil
}

func (s *reviewSubject) Act(eventID int64, v *store.Verdict) (string, app.Change, error) {
	sv, l, c := s.sv, s.l, s.c
	ev := decisionEvent(eventID, s.d)
	switch v.Action {
	case "fix":
		// Rule 4: verifyReject counts the round and fails the lane past the cap.
		findings := c.Report
		if c.Severities {
			var picked []store.Finding
			for _, it := range v.Items {
				if it.Disposition == "must_fix" && it.Ref >= 1 && it.Ref <= len(c.Findings) {
					picked = append(picked, c.Findings[it.Ref-1])
				}
			}
			if len(picked) == 0 {
				picked = s.blocking()
			}
			findings = worker.RenderFindings(picked)
		}
		feedback := reviewFeedback(findings)
		if notes := judgeNotes(v); notes != "" {
			feedback += "\n\nThe kernel's judge, which read the review, added:\n\n" + notes
		}
		st, ch, err := sv.verifyReject(l, feedback, fmt.Sprintf("the judge sent back review lane %s's findings: %s",
			c.ID, clipLine(findings, 200)))
		if err != nil {
			return "", nil, err
		}
		return s.k.Take(eventID, ev.RunID, l, st, ch)
	case "proceed":
		over := s.blocks()
		return "the judge sent the change on past review lane " + c.ID, func(tx *sql.Tx) error {
			l.ReviewedHead, l.VerifyStep, l.ProceedVerdict = c.StartAt, "", 0
			if over {
				// Not the reviewer's approval: rule 2 and ci_green check this.
				l.ProceedVerdict = v.ID
			}
			if err := store.SaveLane(tx, l, sv.now()); err != nil {
				return err
			}
			if err := sv.audit(tx, l, ev.RunID, eventID, "review_proceeded",
				fmt.Sprintf("verdict %d sent %s on past lane %s's findings", v.ID, c.StartAt, c.ID)); err != nil {
				return err
			}
			return sv.queueDeliver(tx, l)
		}, nil
	case "rereview":
		st, ch, err := sv.startReview(ev, l, c.StartAt, c.PRTitle, c.PRBody)
		if err != nil {
			return "", nil, err
		}
		result, apply, err := s.k.Take(eventID, ev.RunID, l, st, ch)
		return "the judge asked for another review: " + result, apply, err
	}
	return "", nil, fmt.Errorf("review_done can't apply %q", v.Action)
}

// fallback returns the lane with its blocking findings, or delivers it as on
// approve when there are none.
func (s *reviewSubject) Fallback(eventID int64, _ *store.Verdict) (string, app.Change, error) {
	sv, l, c := s.sv, s.l, s.c
	ev := decisionEvent(eventID, s.d)
	if s.blocks() {
		findings := c.Report
		if c.Severities {
			findings = worker.RenderFindings(s.blocking())
		}
		st, ch, err := sv.verifyReject(l, reviewFeedback(findings),
			fmt.Sprintf("review by lane %s asked for changes: %s", c.ID, clipLine(findings, 200)))
		if err != nil {
			return "", nil, err
		}
		return s.k.Take(eventID, ev.RunID, l, st, ch)
	}
	return fmt.Sprintf("review by lane %s found nothing blocking", c.ID), func(tx *sql.Tx) error {
		l.ReviewedHead, l.VerifyStep, l.ProceedVerdict = c.StartAt, "", 0
		if err := store.SaveLane(tx, l, sv.now()); err != nil {
			return err
		}
		if err := sv.audit(tx, l, ev.RunID, eventID, "review_nonblocking",
			fmt.Sprintf("lane %s found nothing blocking in %s: %s", c.ID, c.StartAt, clipLine(c.Report, 300))); err != nil {
			return err
		}
		return sv.queueDeliver(tx, l)
	}, nil
}

// judgeNotes is a verdict's item notes, which the judge wrote after reading
// the review, so they reach a worker only as feedback, as findings do.
func judgeNotes(v *store.Verdict) string {
	var b strings.Builder
	for _, it := range v.Items {
		if it.Note != "" {
			fmt.Fprintf(&b, "- finding %d: %s\n", it.Ref, it.Note)
		}
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// ---- worker_stuck from an idle check ----

type idleSubject struct {
	sv     *Supervisor
	d      decision
	r      *store.Run
	hook   int64 // the idle hook event the check was armed for
	l      *store.Lane
	screen string
	saved  string
}

// liveRun is the run's lane while the run is its current, running one.
func (sv *Supervisor) liveRun(r *store.Run) (*store.Lane, error) {
	if r == nil || r.Phase == store.PhaseExited {
		return nil, nil
	}
	l, err := store.GetLane(sv.S.DB, r.LaneID)
	if err != nil || l.CurrentRunID != r.ID || l.State != string(lane.Running) {
		return nil, err
	}
	return l, nil
}

// stale runs the idle check's guards again (rule 9), as the worker may have
// started working while the judge ran, and its login check.
func (s *idleSubject) stale(eventID int64) (string, func(tx *sql.Tx) error, error) {
	sv, r := s.sv, s.r
	l, err := sv.liveRun(r)
	if err != nil || l == nil {
		return "the run is no longer current", nil, err
	}
	s.l = l
	if why, still := sv.idleGuard(r, s.hook); why != "" {
		return why, still, nil
	}
	screen, saved, failed, err := sv.loginCheck(eventID, l, r)
	if err != nil {
		return "", nil, err
	}
	if failed != nil {
		return "the worker can't log in", failed.apply, nil
	}
	s.screen, s.saved = screen, saved
	return "", nil, nil
}

func (s *idleSubject) refuse(v *store.Verdict) (string, string, error) {
	if (v.Action == "wait" || s.r.Nudges >= s.sv.cfg.MaxNudges) && s.r.JudgeLooks >= MaxJudgeLooks {
		return "rule 8", fmt.Sprintf("run %d has had %d extra looks", s.r.ID, s.r.JudgeLooks), nil
	}
	return "", "", nil
}

func (s *idleSubject) act(eventID int64, v *store.Verdict) (string, func(tx *sql.Tx) error, error) {
	sv, l, r := s.sv, s.l, s.r
	switch v.Action {
	case "nudge":
		if r.Nudges < sv.cfg.MaxNudges {
			o, err := sv.idleLadder(eventID, l, r, s.hook, s.screen, s.saved)
			return "the judge nudged: " + o.result, o.apply, err
		}
		if err := sv.adapterOf(r).Send(handleOf(r), sv.nudgeText(l)); err != nil {
			return "", nil, err
		}
		return "the judge nudged once more", func(tx *sql.Tx) error {
			return sv.judgeLook(tx, eventID, l, r, s.hook, fmt.Sprintf("an extra nudge from verdict %d", v.ID))
		}, nil
	case "wait":
		return "the judge waits on the worker", func(tx *sql.Tx) error {
			return sv.judgeLook(tx, eventID, l, r, s.hook, fmt.Sprintf("verdict %d waits on the worker", v.ID))
		}, nil
	}
	return "", nil, fmt.Errorf("worker_stuck can't apply %q", v.Action)
}

// judgeLook counts a wait or extra nudge against r (rule 8) and arms the
// next idle check.
func (sv *Supervisor) judgeLook(tx *sql.Tx, eventID int64, l *store.Lane, r *store.Run, hook int64, detail string) error {
	r.JudgeLooks++
	if err := store.SaveRun(tx, r); err != nil {
		return err
	}
	if err := sv.armIdle(tx, r, hook, sv.now()+sv.cfg.IdleAfter, fmt.Sprintf("judge%d", eventID)); err != nil {
		return err
	}
	return sv.audit(tx, l, r.ID, eventID, "judge_look", fmt.Sprintf("%s (%d of %d)", detail, r.JudgeLooks, MaxJudgeLooks))
}

func (s *idleSubject) fallback(eventID int64, _ *store.Verdict) (string, func(tx *sql.Tx) error, error) {
	o, err := s.sv.idleLadder(eventID, s.l, s.r, s.hook, s.screen, s.saved)
	return o.result, o.apply, err
}

// ---- worker_stuck for a busy-stale run ----

type busySubject struct {
	sv *Supervisor
	d  decision
	r  *store.Run
	at int64 // the run's last activity when the decision was raised
	l  *store.Lane
}

// stale: an idle hook clears busy without moving the last activity, so
// both count (rule 9).
func (s *busySubject) stale(int64) (string, func(tx *sql.Tx) error, error) {
	l, err := s.sv.liveRun(s.r)
	switch {
	case err != nil || l == nil:
		return "the run is no longer current", nil, err
	case s.r.Busy != adapter.HookBusy:
		return "the worker is no longer busy", nil, nil
	case s.r.LastActivityAt != s.at:
		return "the worker is active again", nil, nil
	}
	s.l = l
	return "", nil, nil
}

func (s *busySubject) refuse(*store.Verdict) (string, string, error) {
	if s.r.JudgeLooks >= MaxJudgeLooks {
		return "rule 8", fmt.Sprintf("run %d has had %d extra looks", s.r.ID, s.r.JudgeLooks), nil
	}
	return "", "", nil
}

func (s *busySubject) act(eventID int64, v *store.Verdict) (string, func(tx *sql.Tx) error, error) {
	sv, l, r := s.sv, s.l, s.r
	what := fmt.Sprintf("verdict %%d leaves the busy worker be (%%d of %d)", MaxJudgeLooks)
	switch v.Action {
	case "nudge":
		if err := sv.adapterOf(r).Send(handleOf(r), sv.nudgeText(l)); err != nil {
			return "", nil, err
		}
		what = fmt.Sprintf("verdict %%d nudged the busy worker (%%d of %d)", MaxJudgeLooks)
	case "wait":
	default:
		return "", nil, fmt.Errorf("worker_stuck can't apply %q", v.Action)
	}
	return "the judge's " + v.Action + " on a busy worker", func(tx *sql.Tx) error {
		r.JudgeLooks++
		if err := store.SaveRun(tx, r); err != nil {
			return err
		}
		return sv.audit(tx, l, r.ID, eventID, "judge_look", fmt.Sprintf(what, v.ID, r.JudgeLooks))
	}, nil
}

// fallback: the silent item shows as it does today.
func (s *busySubject) fallback(int64, *store.Verdict) (string, func(tx *sql.Tx) error, error) {
	return "nothing; status shows the worker as busy without news", nil, nil
}

// ---- worker_question ----

type questionSubject struct {
	sv   *Supervisor
	d    decision
	l    *store.Lane
	q    *store.Decision
	open int // the lane's open questions
}

func (s *questionSubject) stale(int64) (string, func(tx *sql.Tx) error, error) {
	release := func(tx *sql.Tx) error { return store.ReleaseDecision(tx, s.q.ID, "", "") }
	switch {
	case s.q.Status != "open":
		return "the question was answered or withdrawn", nil, nil
	case s.l.State != string(lane.Parked) || s.l.ParkedReason != lane.ReasonDecision:
		return "the lane moved on", release, nil
	}
	return "", nil, nil
}

func (s *questionSubject) refuse(v *store.Verdict) (string, string, error) {
	q := s.q
	switch {
	case len(q.Options) == 0:
		return "rule 7", "the question offers no options", nil
	case v.Answer < 1 || v.Answer > len(q.Options):
		return "rule 7", "the answer isn't one of the offered options", nil
	case v.Confidence != "high":
		return "rule 7", "the judge isn't confident", nil
	case s.open != 1:
		return "rule 7", "the lane has another open question", nil
	}
	texts := append([]string{q.Question, q.Recommendation, v.Reason}, q.Options...)
	if w := tripwire(texts...); w != "" {
		return "rule 7", fmt.Sprintf("the question or answer matches %q on its word list", w), nil
	}
	return "", "", nil
}

func (s *questionSubject) act(eventID int64, v *store.Verdict) (string, func(tx *sql.Tx) error, error) {
	sv, l, q := s.sv, s.l, s.q
	answer := q.Options[v.Answer-1]
	return fmt.Sprintf("the judge answered question %d; lane requeued", q.ID), func(tx *sql.Tx) error {
		l.Relaunches, l.NotBefore, l.OutcomeReason = 0, 0, ""
		if err := store.JudgeAnswered(tx, sv.now(), q.ID, v.ID, answer); err != nil {
			return err
		}
		return sv.move(tx, l, lane.Answer, lane.Kernel, eventID, s.d.run,
			fmt.Sprintf("verdict %d answered question %d with option %d", v.ID, q.ID, v.Answer))
	}, nil
}

// fallback: the question waits for the captain, with the judge's draft. A
// refusal is kept apart from the draft, which is model text, since the
// question item is the only one it gets.
func (s *questionSubject) fallback(_ int64, v *store.Verdict) (string, func(tx *sql.Tx) error, error) {
	draft, refusal := "", ""
	if v != nil {
		draft = v.Reason
		if v.Action == "answer" && v.Answer >= 1 && v.Answer <= len(s.q.Options) {
			draft = fmt.Sprintf("would answer %d (%s): %s", v.Answer, s.q.Options[v.Answer-1], v.Reason)
		}
		if v.Status == store.VerdictRefused {
			_, broke, err := s.refuse(v)
			if err != nil {
				return "", nil, err
			}
			refusal = v.Rule + ": " + broke
		}
	}
	return "the question waits for the captain", func(tx *sql.Tx) error {
		return store.ReleaseDecision(tx, s.q.ID, draft, refusal)
	}, nil
}

// trip is one rule 7 entry. A stem matches a word it starts, a whole word
// only itself. A stem with spaces is a phrase: consecutive words, each
// starting with its stem in turn, past any tripwireFillers between them.
// show is the readable word a refusal names, when the stem isn't one.
type trip struct{ stem, show string }

func (e trip) name() string {
	if e.show != "" {
		return e.show
	}
	return e.stem
}

// tripwireStems are the start of words for what rule 7 keeps from the
// judge: destructive or irreversible (rule 6's verbs and outward-facing
// moves included), security-sensitive, a merge, a scope change, a
// credential. tripwireWords match whole words only, and tripwireExempt are
// benign words a stem would catch. A false match only escalates, so the list
// errs wide.
var (
	tripwireStems = []trip{{"delet", "delete"}, {"remov", "remove"}, {"drop", ""}, {"destroy", ""},
		{"destruct", "destruction"}, {"wipe", ""}, {"wiping", "wipe"}, {"eras", "erase"}, {"truncat", "truncate"},
		{"purg", "purge"}, {"prun", "prune"}, {"overwrit", "overwrite"}, {"overwrot", "overwrite"},
		{"irreversib", "irreversible"}, {"irrecoverab", "irrecoverable"}, {"permanent", ""}, {"forc", "force"},
		{"reset", ""}, {"rollback", ""}, {"roll back", ""}, {"revert", ""}, {"migrat", "migrate"},
		{"uninstal", "uninstall"}, {"teardown", ""}, {"tear down", ""}, {"tore down", "tear down"},
		{"torn down", "tear down"}, {"stop", ""}, {"terminat", "terminate"}, {"disabl", "disable"},
		{"secur", "security"}, {"secret", ""}, {"passw", "password"}, {"passphrase", ""}, {"credential", ""},
		{"token", ""}, {"auth", ""}, {"permission", ""}, {"privilege", ""}, {"sudo", ""}, {"chmod", ""}, {"chown", ""},
		{"vulnerab", "vulnerable"}, {"exploit", ""}, {"encrypt", ""}, {"decrypt", ""}, {"certificat", "certificate"},
		{"ssh", ""}, {"private", ""}, {"merg", "merge"}, {"scope", ""}, {"deploy", ""}, {"publish", ""},
		{"releas", "release"}, {"production", ""}, {"billing", ""}, {"payment", ""}, {"discard", ""}, {"cancel", ""},
		{"clean", ""}, {"clos", "close"}, {"abort", ""}, {"push", ""}, {"rebas", "rebase"}, {"amend", ""},
		{"squash", ""}, {"rewrit", "rewrite"}, {"rewrot", "rewrite"}, {"label", ""}, {"issu", "issue"},
		{"fil bug", "file a bug"}, {"kill", ""}}
	tripwireWords = []trip{{"rm", ""}, {"rmdir", ""}, {"prod", ""}, {"key", ""}, {"keys", "key"},
		{"reply", ""}, {"replies", "reply"}, {"replied", "reply"}, {"replying", "reply"},
		{"post", ""}, {"posts", "post"}, {"posted", "post"}, {"posting", "post"},
		{"send", ""}, {"sends", "send"}, {"sent", "send"}, {"sending", "send"}}
	tripwireExempt = []string{"cleaner", "cleanest", "cleanly", "cleanliness", "closer", "closest", "closely",
		"closure", "closures", "closet"}
	tripwireFillers = []string{"a", "an", "the", "it", "them", "this", "that", "these", "those"}
)

// tripwire returns the readable name of the list entry that first matches
// in texts, or "". It never returns input text: a word can be a whole
// sentence, since CJK text and U+3164 count as letters, and the refusal
// shows as kernel text.
func tripwire(texts ...string) string {
	if e := tripEntry(texts...); e != nil {
		return e.name()
	}
	return ""
}

func tripEntry(texts ...string) *trip {
	for _, t := range texts {
		ws := strings.FieldsFunc(strings.ToLower(t), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})
		for i, w := range ws {
			if slices.Contains(tripwireExempt, w) {
				continue
			}
			for j := range tripwireStems {
				if tripMatch(ws[i:], tripwireStems[j].stem, false) {
					return &tripwireStems[j]
				}
			}
			for j := range tripwireWords {
				if tripMatch(ws[i:], tripwireWords[j].stem, true) {
					return &tripwireWords[j]
				}
			}
		}
	}
	return nil
}

func tripMatch(ws []string, stem string, whole bool) bool {
	for j, s := range strings.Fields(stem) {
		for j > 0 && len(ws) > 0 && slices.Contains(tripwireFillers, ws[0]) {
			ws = ws[1:]
		}
		if len(ws) == 0 || !strings.HasPrefix(ws[0], s) || whole && ws[0] != s {
			return false
		}
		ws = ws[1:]
	}
	return true
}

// ---- side_finding ----

type sideSubject struct {
	sv *Supervisor
	d  decision
	f  *store.SideFinding
}

func (s *sideSubject) stale(int64) (string, func(tx *sql.Tx) error, error) {
	if s.f.Status != store.SideOpen {
		return "the finding was settled already", nil, nil
	}
	return "", nil, nil
}

func (s *sideSubject) refuse(*store.Verdict) (string, string, error) { return "", "", nil }

func (s *sideSubject) act(eventID int64, v *store.Verdict) (string, func(tx *sql.Tx) error, error) {
	status := map[string]string{"record": store.SideRecorded, "ignore": store.SideIgnored}[v.Action]
	if status == "" {
		return "", nil, fmt.Errorf("side_finding can't apply %q", v.Action)
	}
	return "side finding " + status, func(tx *sql.Tx) error {
		return store.SettleSideFinding(tx, s.sv.now(), s.f.ID, status, v.ID, v.Reason)
	}, nil
}

// fallback: the finding stays open in the catch-up, or is marked escalated
// when that's what the judge said.
func (s *sideSubject) fallback(_ int64, v *store.Verdict) (string, func(tx *sql.Tx) error, error) {
	if v == nil || v.Action != "escalate" || v.Status != store.VerdictApplied {
		return "the finding stays open in the catch-up", nil, nil
	}
	return "the finding goes to the captain", func(tx *sql.Tx) error {
		return store.SettleSideFinding(tx, s.sv.now(), s.f.ID, store.SideEscalated, v.ID, v.Reason)
	}, nil
}

// kernelItems works out the judge items from verdicts on the kernel's own
// decisions: an escalation, or a verdict a hard rule refused. Each shows until
// a later decision about the same thing, or until its lane ends.
func kernelItems(s *store.Store, views []LaneView) ([]AttentionItem, error) {
	vs, err := store.KernelJudgeVerdicts(s.DB)
	if err != nil || len(vs) == 0 {
		return nil, err
	}
	byID := map[string]*LaneView{}
	for i := range views {
		byID[views[i].ID] = &views[i]
	}
	var items []AttentionItem
	for _, v := range vs {
		lv := byID[v.LaneID]
		if lv == nil || lv.ReviewOf != "" || lv.JudgeOf != "" {
			continue
		}
		it, ok, err := kernelItem(s.DB, v, &lv.Lane)
		if err != nil {
			return nil, err
		}
		if ok {
			items = append(items, AttentionItem{Key: fmt.Sprintf("%s:%d", AttnJudge, v.ID), Kind: AttnJudge, Lane: lv,
				Judge: it})
		}
	}
	return items, nil
}

func kernelItem(q store.Q, v store.Verdict, l *store.Lane) (*JudgeItem, bool, error) {
	s := lane.State(l.State)
	ended := s == lane.Failed || s == lane.Closed || s == lane.Cancelled
	if ended && v.Class == ClassSideFinding {
		return nil, false, nil
	}
	if ended {
		// The failed item takes over, unless the lane's PR is still open.
		f, err := store.GetForgePR(q, l.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, false, err
		}
		if l.PRURL == "" || err == nil && f.PRURL == l.PRURL && f.Finished {
			return nil, false, nil
		}
	}
	what := fmt.Sprintf("the kernel's judge (%s tier) left it to you", v.Tier)
	if v.Status == store.VerdictRefused {
		what = fmt.Sprintf("the kernel refused the judge's %s (%s tier) under hard %s", v.Action, v.Tier, v.Rule)
	}
	it := &JudgeItem{Verdict: v, Words: v.Reason}
	switch v.Class {
	case ClassReviewDone:
		if l.ReviewLane != v.SubjectOccurrence {
			return nil, false, nil // the next review round
		}
		it.Lead = fmt.Sprintf("review lane %s asked for changes in %s, and %s; fallback: %s", v.SubjectOccurrence,
			short(v.SubjectHead), what, fallbacks[v.Class])
	case ClassWorkerStuck:
		last, err := store.LastRunVerdict(q, v.RunID)
		if err != nil || last != v.ID {
			return nil, false, err
		}
		it.Lead = fmt.Sprintf("run %d's worker looked stuck, and %s; fallback: %s", v.RunID, what, fallbacks[v.Class])
	case ClassSideFinding:
		var run int64
		var idx int
		if _, err := fmt.Sscanf(v.SubjectOccurrence, "%d:%d", &run, &idx); err != nil {
			return nil, false, nil
		}
		f, err := store.GetSideFinding(q, run, idx)
		if errors.Is(err, store.ErrNotFound) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		it.Lead = fmt.Sprintf("run %d's worker noted a problem outside its task, and %s", run, what)
		it.Words = f.Text
		if v.Reason != "" {
			it.Words += "\n(the judge: " + v.Reason + ")"
		}
	default:
		return nil, false, nil
	}
	return it, true, nil
}
