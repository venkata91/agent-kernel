package captain

import (
	"errors"
	"fmt"
	"strings"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/supervisor"
)

// RepoChange changes a repo's check settings; the zero value changes nothing.
type RepoChange struct {
	Checks         []string // the commands to run, in order
	Auto           bool     // drop saved commands and the off switch: detect again
	Off            bool     // run no checks
	TimeoutMinutes int      // the time limit, when positive
	Review         string   // on or off, or "" to leave it
}

// RepoChecks shows a repo's check settings, after applying ch. The settings
// live in AK_HOME, keyed by the repo's top-level path, and apply to each lane
// that verifies from then on unless the lane has its own.
func RepoChecks(home, repo string, ch RepoChange) (string, error) {
	if strings.TrimSpace(repo) == "" {
		return "", errors.New("repo is required: the path of a local git checkout")
	}
	root, err := devlane.RepoRoot(repo)
	if err != nil {
		return "", err
	}
	c := supervisor.Command{Checks: ch.Checks, NoChecks: ch.Off, Auto: ch.Auto}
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
	changed := set || ch.TimeoutMinutes > 0 || ch.Review != ""
	var rc devlane.RepoConfig
	if changed {
		rc, err = devlane.UpdateRepoConfig(home, root, func(rc *devlane.RepoConfig) {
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
		})
	} else {
		rc, err = devlane.LoadRepoConfig(home, root)
	}
	if err != nil {
		return "", err
	}

	var b strings.Builder
	fmt.Fprintf(&b, "repo %s\n", root)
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
	fmt.Fprintf(&b, "settings file: %s\n", devlane.RepoConfigPath(home))
	if changed {
		b.WriteString("saved. Lanes of this repo that verify from now on use it, unless the lane has its own setting " +
			"(set_lane_checks).\n")
		if why := supervisor.OldVerifyLeader(home); why != "" {
			b.WriteString("but not yet: " + why + "\n")
		}
	}
	return b.String(), nil
}
