package captain

import (
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/skills"
	"github.com/venkata91/agent-kernel/internal/store"
)

// Score is the scorecard as JSON readers see it.
type Score struct {
	Since      int64               `json:"since"` // 0 is all time
	Rows       []store.ScoreRow    `json:"rows"`
	Failures   []store.LaneFailure `json:"failures,omitempty"`
	LaneSkills []store.LaneSkills  `json:"lane_skills,omitempty"`
}

// Scorecard scores the dev lanes created since (ParseSince's forms, ""
// for all time) by the skills version they loaded, with the lanes that went
// wrong if failures is set.
func (c *Service) Scorecard(since string, failures bool) (*Score, error) {
	sc := Score{Rows: []store.ScoreRow{}}
	if strings.TrimSpace(since) != "" {
		at, err := ParseSince(since, c.now())
		if err != nil {
			return nil, err
		}
		sc.Since = at
	}
	rows, err := store.Scorecard(c.S.DB, sc.Since)
	if err != nil {
		return nil, err
	}
	sc.Rows = append(sc.Rows, rows...)
	if sc.LaneSkills, err = store.ScoreLaneSkills(c.S.DB, sc.Since); err != nil {
		return nil, err
	}
	if failures {
		if sc.Failures, err = store.ScoreFailures(c.S.DB, sc.Since); err != nil {
			return nil, err
		}
		redactFailures(sc.Failures)
	}
	return &sc, nil
}

// redactFailures takes what looks like a secret out of the worker text in
// fs, which the store keeps as the workers wrote it.
func redactFailures(fs []store.LaneFailure) {
	env := os.Environ()
	for i := range fs {
		f := &fs[i]
		for _, l := range [][]string{f.Blocking, f.Questions} {
			for j := range l {
				l[j] = devlane.Redact(l[j], env)
			}
		}
		for j := range f.Undone {
			r := &f.Undone[j]
			r.What, r.Why, r.Cost = devlane.Redact(r.What, env), devlane.Redact(r.Why, env), devlane.Redact(r.Cost, env)
		}
	}
}

// ScorecardText is Scorecard as a table.
func (c *Service) ScorecardText(since string, failures bool) (string, error) {
	sc, err := c.Scorecard(since, failures)
	if err != nil {
		return "", err
	}
	when := "of all time"
	if sc.Since != 0 {
		when = "since " + time.Unix(sc.Since, 0).Format("2006-01-02 15:04")
	}
	var b strings.Builder
	if len(sc.Rows) == 0 {
		if sc.Since == 0 {
			b.WriteString("scorecard: no dev lanes yet.\n")
		} else {
			fmt.Fprintf(&b, "scorecard: no dev lanes %s.\n", when)
		}
		writeLaneSkills(&b, sc.LaneSkills)
		return b.String(), nil
	}
	fmt.Fprintf(&b, "scorecard: dev lanes %s, by the skills version they loaded\n", when)
	w := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "skills\tlanes\tfirst pass\tblocking/PR\trounds/merge\tquestions/PR\trulings\tundone")
	for _, r := range sc.Rows {
		fmt.Fprintf(w, "%s\t%d\t%s\t%s\t%s\t%s\t%d\t%d\n", skillsLabel(r.Skills), r.Lanes,
			ratioText(r.FirstPassRate, r.FirstPass, r.Checked, true), ratioText(r.BlockingPerPR, r.Blocking, r.PRs, false),
			ratioText(r.FollowPerMerge, r.FollowRounds, r.Merged, false), ratioText(r.QuestionsPerPR, r.Questions, r.PRs, false),
			r.Rulings, r.Undone)
	}
	w.Flush()
	b.WriteString("first pass: the lanes whose checks passed the first time they ran. rounds/merge: the follow rounds " +
		"a merged PR took. The per-PR ratios count only lanes that reached a PR. -failures still lists a lane without one. " +
		"A ratio is - when nothing was there to divide by. Blocking findings can reflect different reviewer skills versions, listed below.\n")
	if failures {
		writeFailures(&b, sc.Failures)
	}
	writeLaneSkills(&b, sc.LaneSkills)
	return b.String(), nil
}

func writeLaneSkills(b *strings.Builder, lanes []store.LaneSkills) {
	if len(lanes) == 0 {
		return
	}
	b.WriteString("\nreport and review lane skills:\n")
	w := tabwriter.NewWriter(b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "kind\tskills\tlanes")
	for _, l := range lanes {
		fmt.Fprintf(w, "%s\t%s\t%d\n", l.Kind, skillsLabel(l.Skills), l.Lanes)
	}
	w.Flush()
}

func skillsLabel(v string) string {
	if v == "none" {
		return v
	}
	return skills.Short(v)
}

func ratioText(r *float64, n, d int, percent bool) string {
	switch {
	case r == nil:
		return "-"
	case percent:
		return fmt.Sprintf("%.0f%% (%d/%d)", *r*100, n, d)
	}
	return fmt.Sprintf("%.1f (%d/%d)", *r, n, d)
}

func writeFailures(b *strings.Builder, fs []store.LaneFailure) {
	if len(fs) == 0 {
		b.WriteString("\nno lane went wrong.\n")
		return
	}
	b.WriteString("\nlanes that went wrong:\n")
	for _, f := range fs {
		check := "first check " + f.FirstCheck
		if f.FirstCheck == "" {
			check = "checks never ran"
		}
		fmt.Fprintf(b, "  %s (%s, %s): %q\n", f.LaneID, skillsLabel(f.Skills), check, f.Title)
		list := func(what string, items []string) {
			if len(items) == 0 {
				return
			}
			for i, it := range items {
				items[i] = "- " + strings.ReplaceAll(it, "\n", "\n  ")
			}
			fmt.Fprintf(b, "    %s, %s\n", what, quoted(strings.Join(items, "\n"), "      "))
		}
		var blocking, questions, rulings []string
		for _, s := range f.Blocking {
			blocking = append(blocking, clip(s, 300))
		}
		for _, s := range f.Questions {
			questions = append(questions, clip(s, 300))
		}
		for _, r := range f.Undone {
			rulings = append(rulings, fmt.Sprintf("#%d %s\nwhy: %s\ncost if wrong: %s", r.ID, r.What, r.Why, r.Cost))
		}
		list("blocking findings", blocking)
		list("questions", questions)
		list("undone rulings", rulings)
	}
}
