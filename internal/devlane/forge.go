package devlane

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
)

type PR struct {
	Number     int    `json:"number"`
	URL        string `json:"url"`
	State      string `json:"state"` // OPEN | MERGED | CLOSED
	HeadRefOid string `json:"headRefOid"`
	HeadOwner  struct {
		Login string `json:"login"`
	} `json:"headRepositoryOwner"`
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
	cmd.Env = env("GH_PROMPT_DISABLED=1", "NO_COLOR=1")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("gh %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// FindPR looks only at PRs from origin's owner: --head takes no owner, so a
// fork's PR from a branch of the same name matches too.
func (g GH) FindPR(dir, branch string) (*PR, error) {
	url, err := git(dir, "remote", "get-url", "origin")
	if err != nil {
		return nil, err
	}
	out, err := g.run(dir, "pr", "list", "--head", branch, "--state", "all",
		"--json", "number,url,state,headRefOid,headRepositoryOwner", "--limit", "20")
	if err != nil {
		return nil, err
	}
	var prs []PR
	if err := json.Unmarshal([]byte(out), &prs); err != nil {
		return nil, fmt.Errorf("parse gh pr list: %w", err)
	}
	return pickPR(prs, urlOwner(url)), nil
}

// pickPR returns the open, or else merged, PR from owner. An empty owner, on
// either side, matches any.
func pickPR(prs []PR, owner string) *PR {
	for _, want := range []string{"OPEN", "MERGED"} {
		for i := range prs {
			o := prs[i].HeadOwner.Login
			if prs[i].State == want && (owner == "" || o == "" || strings.EqualFold(o, owner)) {
				return &prs[i]
			}
		}
	}
	return nil
}

// urlOwner returns the owner in a remote URL such as
// https://host/owner/repo.git or git@host:owner/repo, or "" for a local one.
func urlOwner(url string) string {
	if strings.HasPrefix(url, "file:") {
		return ""
	}
	var path string
	if i := strings.Index(url, "://"); i >= 0 {
		rest := url[i+3:]
		j := strings.Index(rest, "/")
		if j < 0 {
			return ""
		}
		path = rest[j+1:]
	} else if i := strings.Index(url, ":"); i > 0 && !strings.Contains(url[:i], "/") {
		path = url[i+1:]
	} else {
		return ""
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) < 2 {
		return ""
	}
	return parts[len(parts)-2]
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
