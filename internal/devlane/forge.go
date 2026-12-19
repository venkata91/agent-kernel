package devlane

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

type PR struct {
	Title      string `json:"title"`
	Body       string `json:"body"`
	Number     int    `json:"number"`
	URL        string `json:"url"`
	State      string `json:"state"` // OPEN | MERGED | CLOSED
	HeadRefOid string `json:"headRefOid"`
	// CrossRepo is set for a PR from a fork. GitHub computes it, so it
	// survives an origin URL that still names a renamed or transferred owner.
	CrossRepo bool `json:"isCrossRepository"`
}

// Forge is the code host. The kernel looks up, creates and edits its PRs.
type Forge interface {
	// FindPR returns the open (or else merged) PR whose head is branch in the
	// repository itself (not a fork), or nil.
	FindPR(ctx context.Context, dir, branch string) (*PR, error)
	CreatePR(ctx context.Context, dir, base, branch, title, body string) (*PR, error)
	EditPR(ctx context.Context, dir, url, title, body string) error
}

// GH is a Forge backed by the gh CLI, run inside the worktree so gh resolves
// the repository from its remote.
type GH struct {
	Bin string // defaults to "gh"
}

// GHBinary applies the default for a configured gh executable.
func GHBinary(bin string) string {
	if bin == "" {
		return "gh"
	}
	return bin
}

func (g GH) run(ctx context.Context, dir string, args ...string) (string, error) {
	return g.runInput(ctx, dir, nil, args...)
}

func (g GH) runInput(ctx context.Context, dir string, input io.Reader, args ...string) (string, error) {
	a, err := ghAuthFor(ctx, dir)
	if err != nil {
		return "", fmt.Errorf("gh %s: %w", args[0], err)
	}
	return g.runAuthInput(ctx, dir, a, input, args...)
}

func (g GH) runAuth(ctx context.Context, dir string, a *accountAuth, args ...string) (string, error) {
	return g.runAuthInput(ctx, dir, a, nil, args...)
}

func (g GH) runAuthInput(ctx context.Context, dir string, a *accountAuth, input io.Reader, args ...string) (string, error) {
	cmd := command(ctx, GHBinary(g.Bin), args...)
	cmd.Dir = dir
	cmd.Stdin = input
	cmd.Env = env(append([]string{"GH_PROMPT_DISABLED=1", "NO_COLOR=1"}, a.ghEnv()...)...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := runCmd(ctx, cmd); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		// Only the subcommand: flag values hold the worker's PR body, and
		// the error reaches the captain unquoted when delivery goes dead.
		sub := args
		for i, a := range args {
			if strings.HasPrefix(a, "-") {
				sub = args[:i]
				break
			}
		}
		return "", fmt.Errorf("gh %s: %w: %s", strings.Join(sub, " "), err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// FindPR skips fork PRs: --head takes no owner, so a fork's PR from a branch
// of the same name matches too.
func (g GH) FindPR(ctx context.Context, dir, branch string) (*PR, error) {
	out, err := g.run(ctx, dir, "pr", "list", "--head", branch, "--state", "all",
		"--json", "number,url,state,headRefOid,isCrossRepository,title,body", "--limit", "20")
	if err != nil {
		return nil, err
	}
	var prs []PR
	if err := json.Unmarshal([]byte(out), &prs); err != nil {
		return nil, fmt.Errorf("parse gh pr list: %w", err)
	}
	return pickPR(prs), nil
}

// pickPR returns the open, or else merged, PR that is not from a fork.
func pickPR(prs []PR) *PR {
	for _, want := range []string{"OPEN", "MERGED"} {
		for i := range prs {
			if prs[i].State == want && !prs[i].CrossRepo {
				return &prs[i]
			}
		}
	}
	return nil
}

func (g GH) CreatePR(ctx context.Context, dir, base, branch, title, body string) (*PR, error) {
	if _, err := g.runInput(ctx, dir, strings.NewReader(body), "pr", "create", "--base", base, "--head", branch, "--title", title, "--body-file", "-"); err != nil {
		return nil, err
	}
	pr, err := g.FindPR(ctx, dir, branch)
	// Until gh lists the new PR, FindPR can return an older merged one.
	if err == nil && (pr == nil || pr.State != "OPEN") {
		err = fmt.Errorf("created a PR for %s but cannot find it", branch)
	}
	return pr, err
}

func (g GH) EditPR(ctx context.Context, dir, url, title, body string) error {
	_, err := g.runInput(ctx, dir, strings.NewReader(body), "pr", "edit", url, "--title", title, "--body-file", "-")
	return err
}
