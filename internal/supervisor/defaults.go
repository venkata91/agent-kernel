package supervisor

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/proc"
	"github.com/venkata91/agent-kernel/internal/store"
)

// DefaultHarness is the configured global default, before a repo override.
func DefaultHarness() string { return firstOf(os.Getenv("AK_HARNESS"), "claude-code") }

// LeaderHarness is the running supervisor's default, or "" without one.
func LeaderHarness(q store.Q) (string, error) {
	l, err := store.CurrentLeader(q)
	if errors.Is(err, store.ErrNotFound) || err == nil && !proc.Alive(l.PID, l.PIDStart) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	names, known, err := store.LeaderHarnesses(q)
	if err != nil || !known || len(names) == 0 {
		return "", err
	}
	return names[0], nil
}

func defaultModel(harness string) string {
	if harness == "agy" {
		return ""
	}
	key := map[string]string{"copilot": "AK_COPILOT_MODEL", "claude-code": "AK_CLAUDE_MODEL"}[harness]
	return firstOf(os.Getenv(key), os.Getenv("AK_MODEL"))
}

func defaultEffort(harness string) string {
	if harness == "agy" {
		return ""
	}
	key := map[string]string{"copilot": "AK_COPILOT_REASONING_EFFORT", "claude-code": "AK_CLAUDE_REASONING_EFFORT"}[harness]
	return firstOf(os.Getenv(key), os.Getenv("AK_REASONING_EFFORT"))
}

func resolveLaunch(c *Command, rc devlane.RepoConfig, harness string) {
	c.Harness = firstOf(c.Harness, firstOf(rc.Harness, firstOf(harness, DefaultHarness())))
	if c.Model == "" && c.Harness != "agy" {
		c.Model = firstOf(rc.Model, defaultModel(c.Harness))
	}
	if c.ReasoningEffort == "" && c.Harness != "agy" {
		c.ReasoningEffort = firstOf(rc.ReasoningEffort, defaultEffort(c.Harness))
	}
}

func resolveCommand(q store.Q, c *Command, harness string) error {
	c.Harness = strings.TrimSpace(c.Harness)
	root, err := devlane.RepoRoot(c.Repo)
	if err != nil {
		root = c.Repo // the submit path reports an invalid checkout
	}
	rc, err := devlane.LoadRepoConfig(q, root)
	if err != nil {
		return err
	}
	resolveLaunch(c, rc, harness)
	if err := ValidateHarnessModel(c.Harness, c.Model); err != nil {
		return err
	}
	if err := ValidateHarnessEffort(c.Harness, c.ReasoningEffort); err != nil {
		return err
	}
	rh, rm := resolveReview(c.ReviewHarness, c.ReviewModel, rc, c.Harness)
	if err := ValidateHarnessModel(rh, rm); err != nil {
		return err
	}
	return ValidateHarnessEffort(rh, resolveReviewEffort(c.ReviewReasoningEffort, rc, rh))
}

func resolveReviewEffort(effort string, rc devlane.RepoConfig, harness string) string {
	if effort != "" || harness == "agy" {
		return effort
	}
	return firstOf(rc.ReviewReasoningEffort, firstOf(os.Getenv("AK_REVIEW_REASONING_EFFORT"), defaultEffort(harness)))
}

func resolveReview(harness, model string, rc devlane.RepoConfig, workerHarness string) (string, string) {
	harness = firstOf(harness, firstOf(rc.ReviewHarness, firstOf(os.Getenv("AK_REVIEW_HARNESS"), workerHarness)))
	if model == "" && harness != "agy" {
		model = firstOf(rc.ReviewModel, firstOf(os.Getenv("AK_REVIEW_MODEL"), defaultModel(harness)))
	}
	return harness, model
}

// ValidateHarnessModel checks public harness settings without rewriting model IDs.
func ValidateHarnessModel(harness, model string) error {
	switch harness {
	case "", "claude-code", "copilot":
	case "agy":
		if model != "" {
			return fmt.Errorf("harness agy can't pick a model, so drop model %q or choose copilot or claude-code", model)
		}
	default:
		if !harnessRe.MatchString(harness) {
			return fmt.Errorf("bad harness %q", harness)
		}
	}
	return nil
}

// ValidateHarnessEffort leaves supported harnesses to validate their own levels.
func ValidateHarnessEffort(harness, effort string) error {
	if harness == "agy" && effort != "" {
		return fmt.Errorf("harness agy can't pick reasoning effort, so drop reasoning_effort %q or choose copilot or claude-code", effort)
	}
	return nil
}
