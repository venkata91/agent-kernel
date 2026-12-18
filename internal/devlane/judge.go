package devlane

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// JudgeConfig turns on decisions for the judge lane (docs/design/judge-lane.md).
// With the block present the rule tier judges every decision, and a class
// that lists model tiers sends what the rule tier leaves undecided to a judge
// lane. Every verdict is stored in shadow: nothing acts on it.
type JudgeConfig struct {
	// Forge turns on the forge poller: the kernel reads each delivered lane's
	// PR for CI, conflicts and reviews, and tells the captain. Its decisions
	// get the rule tier only.
	Forge bool `json:"forge,omitempty"`
	// Harness runs the model tiers. Empty prefers the supervisor's default
	// when capable, then Claude Code, then Copilot. It also picks the default
	// models, which each harness names its own way.
	Harness string      `json:"harness,omitempty"`
	Models  JudgeModels `json:"models,omitzero"`
	// Classes maps a decision class to its tiers. A class missing here uses
	// the rule tier only.
	Classes map[string]JudgeClass `json:"classes,omitempty"`
}

// JudgeModels names each model tier's model, as the provider names it.
type JudgeModels struct {
	Cheap  string `json:"cheap,omitempty"`
	Strong string `json:"strong,omitempty"`
}

type JudgeClass struct {
	Tiers []string `json:"tiers"`
	// Models overrides the block's models for this class.
	Models JudgeModels `json:"models,omitzero"`
}

// The tiers, in the order a class may list them.
const (
	TierRule   = "rule"
	TierCheap  = "cheap"
	TierStrong = "strong"
)

// The models a tier runs when the config names none, on Claude Code and on
// any harness HarnessModels doesn't list.
const (
	DefaultCheapModel  = "claude-haiku-5-5"
	DefaultStrongModel = "claude-opus-5-5"
)

// HarnessModels are the default models on a harness that names them its own
// way. Copilot CLI 1.0.123-2 refuses claude-haiku-5-5 and lists Claude
// Haiku 5.5 as claude-haiku-5.5.
var HarnessModels = map[string]JudgeModels{
	"copilot": {Cheap: "claude-haiku-5.5", Strong: "claude-opus-5.5"},
}

// JudgeClasses are the decision classes this ak raises.
var JudgeClasses = []string{"review_done", "worker_stuck", "worker_question", "side_finding"}

var tierOrder = []string{TierRule, TierCheap, TierStrong}

// Validate checks that every class is known and lists its tiers once each,
// in order.
func (j *JudgeConfig) Validate() error {
	for class, c := range j.Classes {
		if !slices.Contains(JudgeClasses, class) {
			return fmt.Errorf("judge: unknown class %q; known: %s", class, strings.Join(JudgeClasses, ", "))
		}
		if len(c.Tiers) == 0 {
			return fmt.Errorf("judge: class %s lists no tiers", class)
		}
		last := -1
		for _, t := range c.Tiers {
			i := slices.Index(tierOrder, t)
			if i < 0 {
				return fmt.Errorf("judge: class %s: unknown tier %q; tiers are rule, cheap and strong", class, t)
			}
			if i <= last {
				return fmt.Errorf("judge: class %s: tiers must run rule, cheap, strong, each at most once", class)
			}
			last = i
		}
	}
	return nil
}

// Tiers is the class's tiers: the rule tier alone unless the config lists more.
func (j *JudgeConfig) Tiers(class string) []string {
	if c, ok := j.Classes[class]; ok {
		return c.Tiers
	}
	return []string{TierRule}
}

// Model is the model a class's model tier runs on the named harness.
func (j *JudgeConfig) Model(class, tier, harness string) string {
	c := j.Classes[class].Models
	h := HarnessModels[harness]
	switch tier {
	case TierCheap:
		return cmp.Or(c.Cheap, j.Models.Cheap, h.Cheap, DefaultCheapModel)
	case TierStrong:
		return cmp.Or(c.Strong, j.Models.Strong, h.Strong, DefaultStrongModel)
	}
	return ""
}

// Severities reports whether the kernel's reviewer gives each finding a
// severity: only for a repo whose judge config has a review_done entry.
func (j *JudgeConfig) Severities() bool {
	if j == nil {
		return false
	}
	_, ok := j.Classes["review_done"]
	return ok
}

// ChangeDiff is a change's diff --stat and its diff, from base to head in
// repo, with the diff cut to at most max bytes at a line end. cut is the
// diff's full size when it was cut, and 0 when not.
func ChangeDiff(repo, base, head string, max int) (stat, diff string, cut int, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rng := "origin/" + base + "..." + head
	// A repo's config could name an external diff or a textconv filter.
	if stat, err = gitCtx(ctx, repo, "diff", "--no-ext-diff", "--no-textconv", "--stat", rng, "--"); err != nil {
		return "", "", 0, err
	}
	if diff, err = gitCtx(ctx, repo, "diff", "--no-ext-diff", "--no-textconv", rng, "--"); err != nil {
		return "", "", 0, err
	}
	if len(diff) > max {
		cut = len(diff)
		diff = diff[:max]
		if i := strings.LastIndexByte(diff, '\n'); i > 0 {
			diff = diff[:i]
		} else {
			diff = strings.ToValidUTF8(diff, "")
		}
	}
	return stat, diff, cut, nil
}
