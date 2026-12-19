package supervisor

import (
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/venkata91/agent-kernel/internal/app"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

func resetReviewBudget(l *store.Lane) {
	l.ReviewCycle.Since = len(l.ReviewCycle.History)
	l.ReviewCycle.Extra, l.ReviewCycle.Retry = 0, false
}

func (sv *Supervisor) rotationReviewed(ev *store.Event, l, c *store.Lane, models []store.ReviewModel, limit int, drop func(*sql.Tx) error) (app.Step, app.Change, error) {
	r := store.ReviewRound{Lane: c.ID, Model: c.Model, Harness: c.Harness, Effort: c.ReasoningEffort,
		Head: c.StartAt, Verdict: c.Verdict, Findings: c.Findings}
	var blocking, optional []store.Finding
	for _, f := range c.Findings {
		if f.Severity == worker.SevBlocking {
			blocking = append(blocking, f)
		} else {
			optional = append(optional, f)
		}
	}
	r.Blocking = len(blocking)
	if c.State != string(lane.Done) || !validReview(c) {
		r.Verdict = "failed"
		r.Reason = firstOf(c.OutcomeReason, firstOf(c.Report, "review ended without a valid verdict"))
	}
	l.ReviewCycle.History = append(l.ReviewCycle.History, r)
	if r.Verdict != "failed" {
		l.ReviewCycle.Optional = append(l.ReviewCycle.Optional, optional...)
	}
	record := then(drop, func(tx *sql.Tx) error {
		return sv.audit(tx, l, ev.RunID, ev.ID, "review_round",
			fmt.Sprintf("%s model %q harness %q effort %q head %s verdict %s blocking %d",
				r.Lane, r.Model, r.Harness, r.Effort, r.Head, r.Verdict, r.Blocking))
	})
	l.VerifyStep = ""
	if r.Verdict == "failed" {
		if len(l.ReviewCycle.History)-l.ReviewCycle.Since >= limit {
			l.ReviewCycle.Retry = !l.ReviewCycle.Retry
			return sv.reviewLimit(l, c.StartAt, limit, record)
		}
		if l.ReviewCycle.Retry {
			why := "review could not finish after one retry"
			return app.Step{Kind: app.BackToWorkerFinal, Result: why, Detail: why}, then(record, func(*sql.Tx) error {
				l.OutcomeReason = why
				return nil
			}), nil
		}
		l.ReviewCycle.Retry = true
	} else {
		l.ReviewCycle.Retry = false
		if rotationClean(l.ReviewCycle, models, c.StartAt) {
			l.ReviewedHead = c.StartAt
			l.ProceedVerdict = 0
		}
		if l.ReviewedHead != c.StartAt && len(l.ReviewCycle.History)-l.ReviewCycle.Since >= limit {
			return sv.reviewLimit(l, c.StartAt, limit, record)
		}
		if r.Blocking > 0 {
			st, _, err := sv.verifyReject(l, reviewFeedback(worker.RenderFindings(blocking)), "review asked for blocking changes")
			st.NoRejectLimit = true
			return st, record, err
		}
	}
	return app.Step{Kind: app.Wait, Result: "review round recorded"}, then(record, func(tx *sql.Tx) error {
		if err := store.SaveLane(tx, l, sv.now()); err != nil {
			return err
		}
		return sv.queueDeliver(tx, l)
	}), nil
}

func (sv *Supervisor) reviewLimit(l *store.Lane, head string, limit int, before app.Change) (app.Step, app.Change, error) {
	return app.Step{Kind: app.Ask, Result: "review round limit reached; captain decision required", Detail: "review round limit reached"},
		then(before, func(tx *sql.Tx) error {
			l.VerifyStep = ""
			l.ReviewCycle.Pending = true
			l.ReviewCycle.QuestionHead = head
			l.OutcomeReason = fmt.Sprintf("review used its %d rounds without a clean head", limit)
			q := &store.Decision{LaneID: l.ID, RunID: l.CurrentRunID, CreatedAt: sv.now(),
				Question:       l.OutcomeReason + " at head " + head + ". Open blocking findings (reviewer text):\n" + openReviewFindings(l.ReviewCycle),
				Options:        []string{"ship anyway", "give it N more rounds", "fail"},
				Recommendation: "give it N more rounds"}
			return store.InsertDecision(tx, q)
		}), nil
}

func openReviewFindings(c store.ReviewCycle) string {
	seen := map[string]bool{}
	var lines []string
	for i := len(c.History) - 1; i >= c.Since; i-- {
		r := c.History[i]
		if r.Verdict == "failed" {
			continue
		}
		if seen[r.Model] {
			continue
		}
		seen[r.Model] = true
		for _, f := range r.Findings {
			if f.Severity == worker.SevBlocking {
				lines = append(lines, fmt.Sprintf("%s at %s: %s", r.Model, r.Head, strconv.Quote(worker.RenderFindings([]store.Finding{f}))))
			}
		}
	}
	if len(lines) == 0 {
		return "None recorded; the required clean reviews have not completed."
	}
	return strings.Join(lines, "\n")
}

func (sv *Supervisor) answerReviewLimit(ev *store.Event, l *store.Lane, answer string) (outcome, error) {
	answer = strings.TrimSpace(answer)
	var extra int
	action := lane.ReviewContinue
	switch answer {
	case "ship anyway":
	case "fail":
		action = lane.ReviewAbort
	default:
		if _, err := fmt.Sscanf(answer, "give it %d more rounds", &extra); err != nil || extra <= 0 ||
			answer != fmt.Sprintf("give it %d more rounds", extra) || extra > 1000 {
			return outcome{}, reject("answer with ship anyway, give it N more rounds (N from 1 to 1000), or fail")
		}
	}
	head := l.ReviewCycle.QuestionHead
	return outcome{"review limit answered: " + answer, func(tx *sql.Tx) error {
		bounce := false
		l.ReviewCycle.Pending, l.ReviewCycle.QuestionHead = false, ""
		l.OutcomeReason = ""
		if action == lane.ReviewAbort {
			l.OutcomeReason = "captain failed the lane at the review limit"
		} else if extra > 0 {
			l.ReviewCycle.Extra += extra
			// A blocking last review must go to the worker before another
			// reviewer sees this head again.
			if n := len(l.ReviewCycle.History); n > 0 && l.ReviewCycle.History[n-1].Blocking > 0 {
				bounce = true
				l.Feedback = reviewFeedback(openReviewFindings(l.ReviewCycle))
			}
		} else {
			l.ReviewedHead = head
		}
		if err := store.CloseDecisions(tx, sv.now(), l.ID, answer); err != nil {
			return err
		}
		if err := sv.move(tx, l, action, lane.Captain, ev.ID, l.CurrentRunID, answer+" at "+head); err != nil {
			return err
		}
		if action == lane.ReviewAbort {
			return nil
		}
		if bounce {
			return sv.move(tx, l, lane.VerifyReject, lane.Kernel, ev.ID, l.CurrentRunID, "captain granted more review rounds")
		}
		l.VerifyRound++
		if err := store.SaveLane(tx, l, sv.now()); err != nil {
			return err
		}
		return sv.queueDeliver(tx, l)
	}}, nil
}

func validReview(c *store.Lane) bool {
	if c.Verdict == worker.VerdictApprove {
		return len(c.Findings) == 0
	}
	if c.Verdict != worker.VerdictChanges || len(c.Findings) == 0 {
		return false
	}
	for _, f := range c.Findings {
		if strings.TrimSpace(f.Text) == "" {
			return false
		}
		switch f.Severity {
		case worker.SevBlocking, worker.SevShouldFix, worker.SevNit:
		default:
			return false
		}
	}
	return true
}

func (d launchDefaults) reviewRotation(l *store.Lane, rc devlane.RepoConfig, workerHarness string) ([]store.ReviewModel, int, bool, error) {
	models := l.ReviewCycle.Models
	if len(models) == 0 {
		models = rc.ReviewModels
	}
	if len(models) == 0 && d.Env["AK_REVIEW_MODELS"] != "" {
		for _, entry := range strings.Split(d.Env["AK_REVIEW_MODELS"], ",") {
			model, effort, _ := strings.Cut(strings.TrimSpace(entry), ":")
			models = append(models, store.ReviewModel{Model: model, Effort: effort})
		}
	}
	rounds, explicitCap, err := d.reviewRoundLimit(l, rc)
	if err != nil {
		return nil, 0, false, err
	}
	enabled := len(models) > 0 || explicitCap
	if err := ValidateReviewOptions(models, 0); err != nil {
		return nil, 0, false, err
	}
	h, m := d.resolveReview(l.ReviewHarness, l.ReviewModel, rc, workerHarness)
	if len(models) == 0 {
		models = []store.ReviewModel{{Harness: h, Model: m, Effort: d.resolveReviewEffort(l.ReviewReasoningEffort, rc, h)}}
	} else {
		models = append([]store.ReviewModel(nil), models...)
		for i := range models {
			if strings.TrimSpace(models[i].Model) == "" {
				return nil, 0, false, fmt.Errorf("review_models needs a nonempty model in every entry")
			}
			models[i].Harness = firstOf(models[i].Harness, h)
			models[i].Effort = d.resolveReviewEffort(firstOf(models[i].Effort, l.ReviewReasoningEffort), rc, models[i].Harness)
		}
	}
	for _, model := range models {
		if err := ValidateHarnessModel(model.Harness, model.Model); err != nil {
			return nil, 0, false, err
		}
		if err := ValidateHarnessEffort(model.Harness, model.Effort); err != nil {
			return nil, 0, false, err
		}
	}
	return models, rounds, enabled, nil
}

func (d launchDefaults) reviewRoundLimit(l *store.Lane, rc devlane.RepoConfig) (int, bool, error) {
	rounds := l.ReviewCycle.Rounds
	if rounds == 0 {
		rounds = rc.ReviewRounds
	}
	if rounds == 0 && d.Env["AK_REVIEW_ROUNDS"] != "" {
		n, err := strconv.Atoi(d.Env["AK_REVIEW_ROUNDS"])
		if err != nil || n <= 0 {
			return 0, false, fmt.Errorf("AK_REVIEW_ROUNDS must be a positive integer")
		}
		rounds = n
	}
	explicit := rounds > 0
	if err := ValidateReviewOptions(nil, rounds); err != nil {
		return 0, false, err
	}
	if rounds == 0 {
		rounds = 4
	}
	return rounds + l.ReviewCycle.Extra, explicit, nil
}

func validateEffort(harness, effort string) error {
	if effort == "" {
		return nil
	}
	if err := ValidateHarnessEffort(harness, effort); err != nil {
		return err
	}
	switch effort {
	case "none", "minimal":
		if harness != "claude-code" {
			return nil
		}
	case "low", "medium", "high", "xhigh", "max":
		return nil
	}
	return fmt.Errorf("unknown reasoning effort %q", effort)
}

// ValidateReviewOptions validates explicit settings before they enter the inbox.
func ValidateReviewOptions(models []store.ReviewModel, rounds int) error {
	if rounds < 0 || rounds > 1000 {
		return fmt.Errorf("review_rounds must be from 0 to 1000 (0 inherits defaults)")
	}
	for _, m := range models {
		if strings.TrimSpace(m.Model) == "" {
			return fmt.Errorf("review_models needs a nonempty model in every entry")
		}
		if err := ValidateHarnessModel(m.Harness, m.Model); err != nil {
			return err
		}
		if err := validateEffort(m.Harness, m.Effort); err != nil {
			return err
		}
	}
	return nil
}

// rotationClean considers the latest result of the last two distinct models
// in this rotation. An older pass never masks a later failure.
func rotationClean(c store.ReviewCycle, models []store.ReviewModel, head string) bool {
	want := map[string]bool{}
	for _, m := range models {
		want[m.Model] = true
	}
	seen := map[string]bool{}
	for i := len(c.History) - 1; i >= c.Since; i-- {
		r := c.History[i]
		if !want[r.Model] || seen[r.Model] {
			continue
		}
		seen[r.Model] = true
		if r.Head != head || r.Blocking != 0 ||
			(r.Verdict != worker.VerdictApprove && r.Verdict != worker.VerdictChanges) {
			return false
		}
		if len(seen) == min(2, len(want)) {
			return true
		}
	}
	return false
}
