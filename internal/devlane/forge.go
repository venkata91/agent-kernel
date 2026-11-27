package devlane

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

type PR struct {
	Number     int    `json:"number"`
	URL        string `json:"url"`
	State      string `json:"state"` // OPEN | MERGED | CLOSED
	HeadRefOid string `json:"headRefOid"`
}

// Forge is the code host. The kernel only looks up and creates PRs; it never
// merges.
type Forge interface {
	// FindPR returns the open (or else merged) PR whose head is branch, or nil.
	FindPR(dir, branch string) (*PR, error)
	CreatePR(dir, base, branch, title, body string) (*PR, error)
}

// GH is a Forge backed by the gh CLI, run inside the worktree so gh resolves
// the repository from its remote.
type GH struct {
	Bin string // defaults to "gh"
}

func (g GH) run(dir string, args ...string) (string, error) {
	bin := g.Bin
	if bin == "" {
		bin = "gh"
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GH_PROMPT_DISABLED=1", "NO_COLOR=1")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("gh %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

func (g GH) FindPR(dir, branch string) (*PR, error) {
	out, err := g.run(dir, "pr", "list", "--head", branch, "--state", "all",
		"--json", "number,url,state,headRefOid", "--limit", "20")
	if err != nil {
		return nil, err
	}
	var prs []PR
	if err := json.Unmarshal([]byte(out), &prs); err != nil {
		return nil, fmt.Errorf("parse gh pr list: %w", err)
	}
	return pickPR(prs), nil
}

func pickPR(prs []PR) *PR {
	for _, want := range []string{"OPEN", "MERGED"} {
		for i := range prs {
			if prs[i].State == want {
				return &prs[i]
			}
		}
	}
	return nil
}

func (g GH) CreatePR(dir, base, branch, title, body string) (*PR, error) {
	if _, err := g.run(dir, "pr", "create", "--base", base, "--head", branch, "--title", title, "--body", body); err != nil {
		return nil, err
	}
	pr, err := g.FindPR(dir, branch)
	if err == nil && pr == nil {
		err = fmt.Errorf("created a PR for %s but cannot find it", branch)
	}
	return pr, err
}
