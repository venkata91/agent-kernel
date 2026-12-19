package supervisor

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/proc"
	"github.com/venkata91/agent-kernel/internal/store"
)

// DefaultHarness is the configured global default, before a repo override.
func DefaultHarness() string { return firstOf(os.Getenv("AK_HARNESS"), "claude-code") }

type launchDefaults struct {
	Epoch   int64             `json:"epoch"`
	Harness string            `json:"harness"`
	Env     map[string]string `json:"env"`
}

func environmentDefaults(harness string) launchDefaults {
	d := launchDefaults{Harness: firstOf(harness, DefaultHarness()), Env: make(map[string]string)}
	for _, k := range []string{
		"AK_MODEL", "AK_COPILOT_MODEL", "AK_CLAUDE_MODEL",
		"AK_REASONING_EFFORT", "AK_COPILOT_REASONING_EFFORT", "AK_CLAUDE_REASONING_EFFORT",
		"AK_REVIEW_HARNESS", "AK_REVIEW_MODEL", "AK_REVIEW_REASONING_EFFORT",
		"AK_REVIEW_MODELS", "AK_REVIEW_ROUNDS",
	} {
		d.Env[k] = os.Getenv(k)
	}
	return d
}

// submissionDefaults never imports a front end's environment into a live
// supervisor. Older leaders may not publish defaults, so leave those unset.
func submissionDefaults(q store.Q) (launchDefaults, error) {
	l, err := store.CurrentLeader(q)
	if errors.Is(err, store.ErrNotFound) || err == nil && !proc.Alive(l.PID, l.PIDStart) {
		return environmentDefaults(""), nil
	}
	if err != nil {
		return launchDefaults{}, err
	}
	value, found, err := store.MetaValue(q, store.LaunchDefaultsMeta)
	if err != nil {
		return launchDefaults{}, err
	}
	if found {
		var d launchDefaults
		if err := json.Unmarshal([]byte(value), &d); err != nil {
			return launchDefaults{}, fmt.Errorf("supervisor launch defaults: %w", err)
		}
		if d.Epoch == l.Epoch {
			return d, nil
		}
	}
	harness, err := LeaderHarness(q)
	return launchDefaults{Harness: harness}, err
}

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

func (d launchDefaults) defaultModel(harness string) string {
	if harness == "agy" {
		return ""
	}
	key := map[string]string{"copilot": "AK_COPILOT_MODEL", "claude-code": "AK_CLAUDE_MODEL"}[harness]
	return firstOf(d.Env[key], d.Env["AK_MODEL"])
}

func (d launchDefaults) defaultEffort(harness string) string {
	if harness == "agy" {
		return ""
	}
	key := map[string]string{"copilot": "AK_COPILOT_REASONING_EFFORT", "claude-code": "AK_CLAUDE_REASONING_EFFORT"}[harness]
	return firstOf(d.Env[key], d.Env["AK_REASONING_EFFORT"])
}

func (d launchDefaults) resolveLaunch(c *Command, rc devlane.RepoConfig) {
	c.Harness = firstOf(c.Harness, firstOf(rc.Harness, d.Harness))
	if c.Model == "" && c.Harness != "agy" {
		c.Model = firstOf(rc.Model, d.defaultModel(c.Harness))
	}
	if c.ReasoningEffort == "" && c.Harness != "agy" {
		c.ReasoningEffort = firstOf(rc.ReasoningEffort, d.defaultEffort(c.Harness))
	}
}

// resolveCommand also reports whether the reviewer is active or explicitly selected.
func (d launchDefaults) resolveCommand(q store.Q, c *Command) (bool, error) {
	c.Harness = strings.TrimSpace(c.Harness)
	root, err := devlane.RepoRoot(c.Repo)
	if err != nil {
		root = c.Repo // the submit path reports an invalid checkout
	}
	rc, err := devlane.LoadRepoConfig(q, root)
	if err != nil {
		return false, err
	}
	checkReview := c.ReviewHarness != "" || (c.Kind == "" || c.Kind == lane.KindDev) &&
		c.Review != ReviewOff && (c.Review == ReviewOn || rc.Review)
	d.resolveLaunch(c, rc)
	if err := ValidateHarnessModel(c.Harness, c.Model); err != nil {
		return false, err
	}
	if err := ValidateHarnessEffort(c.Harness, c.ReasoningEffort); err != nil {
		return false, err
	}
	c.ReviewHarness, c.ReviewModel = d.resolveReview(c.ReviewHarness, c.ReviewModel, rc, c.Harness)
	c.ReviewReasoningEffort = d.resolveReviewEffort(c.ReviewReasoningEffort, rc, c.ReviewHarness)
	if err := ValidateHarnessModel(c.ReviewHarness, c.ReviewModel); err != nil {
		return false, err
	}
	if err := ValidateHarnessEffort(c.ReviewHarness, c.ReviewReasoningEffort); err != nil {
		return false, err
	}
	_, _, _, err = d.reviewRotation(&store.Lane{ReviewHarness: c.ReviewHarness, ReviewModel: c.ReviewModel,
		ReviewReasoningEffort: c.ReviewReasoningEffort,
		ReviewCycle:           store.ReviewCycle{Models: c.ReviewModels, Rounds: c.ReviewRounds}}, rc, c.Harness)
	return checkReview, err
}

func (d launchDefaults) resolveReviewEffort(effort string, rc devlane.RepoConfig, harness string) string {
	if effort != "" || harness == "agy" {
		return effort
	}
	return firstOf(rc.ReviewReasoningEffort, firstOf(d.Env["AK_REVIEW_REASONING_EFFORT"], d.defaultEffort(harness)))
}

func (d launchDefaults) resolveReview(harness, model string, rc devlane.RepoConfig, workerHarness string) (string, string) {
	harness = firstOf(harness, firstOf(rc.ReviewHarness, firstOf(d.Env["AK_REVIEW_HARNESS"], workerHarness)))
	if model == "" && harness != "agy" {
		model = firstOf(rc.ReviewModel, firstOf(d.Env["AK_REVIEW_MODEL"], d.defaultModel(harness)))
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
