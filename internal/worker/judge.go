package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/venkata91/agent-kernel/internal/store"
)

// Undecided is the judge's tool for a decision it can't make; it is not an
// action.
const Undecided = "undecided"

// Severities a reviewer gives a finding. Only a blocking one sends the change
// back when no verdict applies.
const (
	SevBlocking  = "blocking"
	SevShouldFix = "should_fix"
	SevNit       = "nit"
)

var severities = []string{SevBlocking, SevShouldFix, SevNit}

// Limits on a judge's text. Longer text is refused so the judge shortens it;
// the kernel never clips it.
const (
	MaxJudgeReason = 300
	MaxJudgeNote   = 200
)

// JudgeSubject is what a decision is about.
type JudgeSubject struct {
	Lane       string `json:"lane" jsonschema:"as your brief gives it"`
	Head       string `json:"head,omitempty" jsonschema:"as your brief gives it"`
	Occurrence string `json:"occurrence" jsonschema:"as your brief gives it"`
}

// JudgeSpec is a judge lane's decision, stored as its lane's Judge column.
type JudgeSpec struct {
	Class   string       `json:"class"`
	Tier    string       `json:"tier"`
	Model   string       `json:"model"`
	Subject JudgeSubject `json:"subject"`
	// Refs is how many items the prompt numbers; a verdict's refs are 1..Refs.
	Refs    int      `json:"refs"`
	Actions []string `json:"actions"`
	// Event is the kernel.decide event, and Deadline when its fallback applies.
	Event    int64 `json:"event"`
	Run      int64 `json:"run,omitempty"`
	Deadline int64 `json:"deadline"`
	// PassedUp is the verdict a lower tier passed up to this one, or 0.
	PassedUp int64 `json:"passed_up,omitempty"`
}

// Tools are the judge's MCP tools: undecided and its actions.
func (s JudgeSpec) Tools() []string { return append([]string{Undecided}, s.Actions...) }

// ParseJudgeSpec reads a judge lane's spec.
func ParseJudgeSpec(l *store.Lane) (JudgeSpec, error) {
	var s JudgeSpec
	if err := json.Unmarshal([]byte(l.Judge), &s); err != nil {
		return s, fmt.Errorf("lane %s: bad judge spec: %v", l.ID, err)
	}
	return s, nil
}

// Judgement is a judge's verdict as it gives it, or Undecided.
type Judgement struct {
	Action     string              `json:"action"`
	Subject    JudgeSubject        `json:"subject"`
	Items      []store.VerdictItem `json:"items,omitempty"`
	Reason     string              `json:"reason,omitempty"`
	Confidence string              `json:"confidence,omitempty"`
	// Answer (answer only) is the chosen option's number, one of the refs.
	Answer int `json:"answer,omitempty"`
}

// Check validates a judgement against the decision it answers, so the judge
// sees what is wrong and can try again.
func (s JudgeSpec) Check(j *Judgement) error {
	j.Reason = strings.TrimSpace(j.Reason)
	if j.Action != Undecided && !slices.Contains(s.Actions, j.Action) {
		return fmt.Errorf("%q is not an action this decision allows; use one of %s, or undecided", j.Action,
			strings.Join(s.Actions, ", "))
	}
	if j.Subject != s.Subject {
		return fmt.Errorf("subject must be the decision you were given: lane %q, head %q, occurrence %q", s.Subject.Lane,
			s.Subject.Head, s.Subject.Occurrence)
	}
	if n := len([]rune(j.Reason)); n > MaxJudgeReason {
		return fmt.Errorf("reason is %d characters; shorten it to %d", n, MaxJudgeReason)
	}
	switch {
	case j.Action != "answer" && j.Answer != 0:
		return fmt.Errorf("only answer takes an answer")
	case j.Action == "answer" && (j.Answer < 1 || j.Answer > s.Refs):
		if s.Refs == 0 {
			return errors.New("this question offers no options, so it can't be answered; escalate")
		}
		return fmt.Errorf("answer must be the number of one of the options, 1 to %d", s.Refs)
	}
	if j.Action == Undecided {
		if len(j.Items) > 0 {
			return errors.New("undecided takes no items")
		}
		return nil
	}
	if j.Confidence != "high" && j.Confidence != "low" {
		return errors.New(`confidence must be "high" or "low"`)
	}
	seen := map[int]bool{}
	mustFix := 0
	for i := range j.Items {
		it := &j.Items[i]
		it.Note = strings.TrimSpace(it.Note)
		switch {
		case it.Ref < 1 || it.Ref > s.Refs:
			if s.Refs == 0 {
				return fmt.Errorf("ref %d: this decision numbers no items, so pass none", it.Ref)
			}
			return fmt.Errorf("ref %d is not an item you were given; refs are 1 to %d", it.Ref, s.Refs)
		case seen[it.Ref]:
			return fmt.Errorf("ref %d is given twice", it.Ref)
		case it.Disposition != "must_fix" && it.Disposition != "nit":
			return fmt.Errorf(`ref %d: disposition must be "must_fix" or "nit"`, it.Ref)
		case len([]rune(it.Note)) > MaxJudgeNote:
			return fmt.Errorf("ref %d: note is %d characters; shorten it to %d", it.Ref, len([]rune(it.Note)), MaxJudgeNote)
		}
		seen[it.Ref] = true
		if it.Disposition == "must_fix" {
			mustFix++
		}
	}
	switch {
	case j.Action == "fix" && mustFix == 0:
		return errors.New("fix needs at least one item with disposition must_fix")
	case j.Action == "proceed" && mustFix > 0:
		return errors.New("proceed allows no must_fix item; use fix")
	case (j.Action == "ignore" || j.Action == "recommend_merge") && j.Reason == "":
		return fmt.Errorf("%s needs a reason", j.Action)
	}
	return nil
}

// checkFindings validates a reviewer's findings with severities.
func checkFindings(fs []store.Finding) error {
	if len(fs) == 0 {
		return errors.New("request_changes needs at least one finding")
	}
	for i := range fs {
		f := &fs[i]
		f.Where, f.Text = strings.TrimSpace(f.Where), strings.TrimSpace(f.Text)
		if f.Text == "" {
			return fmt.Errorf("finding %d has no text", i+1)
		}
		if !slices.Contains(severities, f.Severity) {
			return fmt.Errorf("finding %d: severity must be blocking, should_fix or nit", i+1)
		}
	}
	return nil
}

// RenderFindings is findings as the text a reviewer would have written:
// numbered, each with its severity.
func RenderFindings(fs []store.Finding) string {
	var b strings.Builder
	for i, f := range fs {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "%d. [%s]", i+1, f.Severity)
		if f.Where != "" {
			b.WriteString(" " + f.Where + ":")
		}
		b.WriteString(" " + f.Text)
	}
	return b.String()
}
