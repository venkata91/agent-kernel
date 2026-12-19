package captain

import (
	"errors"
	"fmt"
	"strings"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/supervisor"
)

// RepoChange changes a repo's check settings; the zero value changes nothing.
type RepoChange struct {
	Checks                []string // the commands to run, in order
	Auto                  bool     // drop saved commands and the off switch: detect again
	Off                   bool     // run no checks
	TimeoutMinutes        int      // the time limit, when positive
	Review                string   // on or off, or "" to leave it
	ReviewHarness         *string  // nil keeps the default, empty clears it
	ReviewModel           *string
	ReviewReasoningEffort *string
	ReviewModels          []store.ReviewModel
	ReviewRounds          int
	ReviewRoundsSet       bool
	Follow                string // on or off: follow PR lanes' PRs once delivered, or "" to leave it
	FollowRounds          int    // the automatic fix rounds a followed PR gets, when positive
}

// RepoChecks shows a repo's check settings, after applying ch. The settings
// live in the repo registry, keyed by the repo's top-level path, and apply to
// each lane that verifies from then on unless the lane has its own. Changing
// them registers a repo that isn't yet.
func RepoChecks(s *store.Store, home string, now int64, repo string, ch RepoChange) (string, error) {
	if strings.TrimSpace(repo) == "" {
		return "", errors.New("repo is required: the path of a local git checkout")
	}
	root, err := devlane.RepoRoot(repo)
	if err != nil {
		return "", err
	}
	c := supervisor.Command{Checks: ch.Checks, NoChecks: ch.Off, Auto: ch.Auto,
		ReviewModels: ch.ReviewModels, ReviewRounds: ch.ReviewRounds, ReviewRoundsSet: ch.ReviewRoundsSet}
	set := len(ch.Checks) > 0 || ch.Off || ch.Auto
	if err := supervisor.VerifyOptions(&c, set); err != nil {
		return "", err
	}
	if ch.Review != "" && ch.Review != supervisor.ReviewOn && ch.Review != supervisor.ReviewOff {
		return "", fmt.Errorf("review is on or off, not %q", ch.Review)
	}
	if ch.TimeoutMinutes < 0 || ch.TimeoutMinutes > devlane.MaxTimeoutMinutes {
		return "", fmt.Errorf("timeout_minutes must be from 1 to %d", devlane.MaxTimeoutMinutes)
	}
	if ch.Follow != "" && ch.Follow != devlane.FollowOn && ch.Follow != devlane.FollowOff {
		return "", fmt.Errorf("follow is on or off, not %q", ch.Follow)
	}
	if ch.FollowRounds < 0 || ch.FollowRounds > devlane.MaxFollowRounds {
		return "", fmt.Errorf("follow_rounds must be from 1 to %d", devlane.MaxFollowRounds)
	}
	if len(ch.ReviewModels) > 0 || ch.ReviewRounds > 0 {
		if err := supervisor.ReviewRotationReady(s); err != nil {
			return "", err
		}
	}
	changed := set || ch.TimeoutMinutes > 0 || ch.Review != "" || ch.Follow != "" || ch.FollowRounds > 0 ||
		ch.ReviewHarness != nil || ch.ReviewModel != nil || ch.ReviewReasoningEffort != nil ||
		ch.ReviewModels != nil || ch.ReviewRounds > 0 || ch.ReviewRoundsSet
	var rc devlane.RepoConfig
	if changed {
		rc, err = devlane.UpdateRepoConfigChecked(s, now, root, func(rc *devlane.RepoConfig) error {
			switch {
			case c.Auto:
				rc.Checks, rc.NoChecks = nil, false
			case c.NoChecks:
				rc.Checks, rc.NoChecks = nil, true
			case len(c.Checks) > 0:
				rc.Checks, rc.NoChecks = c.Checks, false
			}
			if ch.TimeoutMinutes > 0 {
				rc.TimeoutMinutes = ch.TimeoutMinutes
			}
			if ch.Review != "" {
				rc.Review = ch.Review == supervisor.ReviewOn
			}
			if ch.ReviewHarness != nil {
				rc.ReviewHarness = *ch.ReviewHarness
			}
			if ch.ReviewModel != nil {
				rc.ReviewModel = *ch.ReviewModel
			}
			if ch.ReviewReasoningEffort != nil {
				rc.ReviewReasoningEffort = *ch.ReviewReasoningEffort
			}
			if err := supervisor.ValidateHarnessModel(rc.ReviewHarness, rc.ReviewModel); err != nil {
				return err
			}
			if err := supervisor.ValidateHarnessEffort(rc.ReviewHarness, rc.ReviewReasoningEffort); err != nil {
				return err
			}
			if ch.ReviewModels != nil {
				rc.ReviewModels = ch.ReviewModels
			}
			if ch.ReviewRoundsSet || ch.ReviewRounds > 0 {
				rc.ReviewRounds = ch.ReviewRounds
			}
			if ch.Follow != "" {
				rc.NoFollow = ch.Follow == devlane.FollowOff
			}
			if ch.FollowRounds > 0 {
				rc.FollowRounds = ch.FollowRounds
			}
			return nil
		})
	} else {
		rc, err = devlane.LoadRepoConfig(s.DB, root)
	}
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if r, err := store.RepoAt(s.DB, root); err == nil {
		fmt.Fprintf(&b, "repo %s (%s)\n", r.Name, root)
	} else {
		fmt.Fprintf(&b, "repo %s\n", root)
	}
	fmt.Fprintf(&b, "review harness: %s, model: %s, reasoning effort: %s\n", firstOf(rc.ReviewHarness, "worker harness"),
		firstOf(rc.ReviewModel, "harness default"), firstOf(rc.ReviewReasoningEffort, "harness default"))
	if len(rc.ReviewModels) > 0 || rc.ReviewRounds > 0 {
		fmt.Fprintf(&b, "review rotation: %+v; review rounds: %d (0 uses default 4)\n", rc.ReviewModels, rc.ReviewRounds)
	}
	switch {
	case rc.NoChecks:
		b.WriteString("saved setting: no checks\n")
	case len(rc.Checks) > 0:
		fmt.Fprintf(&b, "saved setting: run %s\n", strings.Join(rc.Checks, "; "))
	default:
		b.WriteString("saved setting: none; each lane's checks are detected in its worktree\n")
	}
	p := devlane.Resolve(rc, devlane.LaneChecks{}, root)
	fmt.Fprintf(&b, "a new lane runs: %s\n", p.Describe())
	if len(rc.Checks) == 0 && !rc.NoChecks {
		b.WriteString("  (detected in the repo checkout now; a lane looks again in its own worktree when it verifies)\n")
	}
	fmt.Fprintf(&b, "time limit: %s for all of one verification's checks\n", p.Timeout)
	if rc.Review {
		b.WriteString("review: on; a fresh worker reviews each lane's change after its checks pass\n")
	} else {
		b.WriteString("review: off, except for lanes that ask for one\n")
	}
	if rc.NoFollow {
		b.WriteString("follow: off; the kernel opens a PR lane's PR and stops there, except for lanes that ask\n")
	} else {
		fmt.Fprintf(&b, "follow: on; the kernel follows each PR it opens until it merges or closes, sending the worker "+
			"back for review comments, failing checks and conflicts, at most %d rounds a PR\n", rc.MaxFollowRounds())
	}
	if s.RepoFileErr != nil {
		fmt.Fprintf(&b, "warning: %v\n", s.RepoFileErr)
	}
	if changed {
		b.WriteString("saved. Lanes of this repo that verify from now on use it, unless the lane has its own setting " +
			"(set_lane_checks).\n")
		if why := supervisor.OldVerifyLeader(home); why != "" {
			b.WriteString("but not yet: " + why + "\n")
		}
	}
	return b.String(), nil
}
