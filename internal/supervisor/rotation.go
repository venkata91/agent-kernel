package supervisor

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

func reviewRotation(l *store.Lane, rc devlane.RepoConfig, workerHarness string) ([]store.ReviewModel, int, bool, error) {
	models := l.ReviewCycle.Models
	if len(models) == 0 {
		models = rc.ReviewModels
	}
	if len(models) == 0 && os.Getenv("AK_REVIEW_MODELS") != "" {
		for _, entry := range strings.Split(os.Getenv("AK_REVIEW_MODELS"), ",") {
			model, effort, _ := strings.Cut(strings.TrimSpace(entry), ":")
			models = append(models, store.ReviewModel{Model: model, Effort: effort})
		}
	}
	rounds := l.ReviewCycle.Rounds
	if rounds == 0 {
		rounds = rc.ReviewRounds
	}
	if rounds == 0 && os.Getenv("AK_REVIEW_ROUNDS") != "" {
		n, err := strconv.Atoi(os.Getenv("AK_REVIEW_ROUNDS"))
		if err != nil || n <= 0 {
			return nil, 0, false, fmt.Errorf("AK_REVIEW_ROUNDS must be a positive integer")
		}
		rounds = n
	}
	enabled := len(models) > 0 || rounds > 0
	if rounds == 0 {
		rounds = 4
	}
	h, m := resolveReview(l.ReviewHarness, l.ReviewModel, rc, workerHarness)
	if len(models) == 0 {
		models = []store.ReviewModel{{Harness: h, Model: m}}
	} else {
		models = append([]store.ReviewModel(nil), models...)
		for i := range models {
			if strings.TrimSpace(models[i].Model) == "" {
				return nil, 0, false, fmt.Errorf("review_models needs a nonempty model in every entry")
			}
			models[i].Harness = firstOf(models[i].Harness, h)
		}
	}
	for _, model := range models {
		if err := ValidateHarnessModel(model.Harness, model.Model); err != nil {
			return nil, 0, false, err
		}
		if err := validateEffort(model.Harness, model.Effort); err != nil {
			return nil, 0, false, err
		}
	}
	return models, rounds + l.ReviewCycle.Extra, enabled, nil
}

func validateEffort(harness, effort string) error {
	if effort == "" {
		return nil
	}
	if harness != "copilot" && harness != "claude-code" {
		return fmt.Errorf("harness %s cannot pick reasoning effort", harness)
	}
	switch effort {
	case "low", "medium", "high", "xhigh", "max":
		return nil
	}
	return fmt.Errorf("unknown reasoning effort %q", effort)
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
