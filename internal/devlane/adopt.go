package devlane

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

type ExistingPR struct {
	PR
	Title  string `json:"title"`
	Body   string `json:"body"`
	Branch string `json:"headRefName"`
	Base   string `json:"baseRefName"`
}

type PRAdopter interface {
	ReadPR(context.Context, string, int) (*ExistingPR, error)
}

func (g GH) ReadPR(ctx context.Context, dir string, n int) (*ExistingPR, error) {
	out, err := g.run(ctx, dir, "pr", "view", strconv.Itoa(n), "--json",
		"number,url,state,headRefOid,isCrossRepository,title,body,headRefName,baseRefName")
	if err != nil {
		return nil, err
	}
	var pr ExistingPR
	if err := json.Unmarshal([]byte(out), &pr); err != nil {
		return nil, fmt.Errorf("read PR: %w", err)
	}
	return &pr, nil
}

// BranchWorktree includes user-owned checkouts and stale Git registrations.
// The boolean reports whether Git considers the registration prunable.
func BranchWorktree(ctx context.Context, repo, branch string) (string, bool, error) {
	out, err := gitCtx(ctx, repo, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return "", false, err
	}
	for _, record := range strings.Split(out, "\x00\x00") {
		var path, ref string
		var prunable bool
		for _, field := range strings.Split(record, "\x00") {
			switch {
			case strings.HasPrefix(field, "worktree "):
				path = strings.TrimPrefix(field, "worktree ")
			case strings.HasPrefix(field, "branch "):
				ref = strings.TrimPrefix(field, "branch ")
			case field == "prunable" || strings.HasPrefix(field, "prunable "):
				prunable = true
			}
		}
		if ref == "refs/heads/"+branch {
			if path == "" {
				return "", false, fmt.Errorf("Git worktree registration for branch %s has no path", branch)
			}
			return path, prunable, nil
		}
	}
	return "", false, nil
}

// AdoptWorktree never resets an existing local branch.
func AdoptWorktree(ctx context.Context, repo, path, branch, head string) error {
	if !ValidBranch(branch) || head == "" {
		return fmt.Errorf("PR has no valid head branch or commit")
	}
	if err := fetching(ctx, repo, func() error {
		_, err := gitCtx(ctx, repo, "fetch", "--no-tags", "origin", "refs/heads/"+branch)
		return err
	}); err != nil {
		return err
	}
	if exists, err := hasBranch(ctx, repo, branch); err != nil {
		return err
	} else if exists {
		got, err := gitCtx(ctx, repo, "rev-parse", "refs/heads/"+branch)
		if err != nil {
			return err
		}
		if got != head {
			return fmt.Errorf("local branch %s is at %s, not PR head %s. Reconcile it before adopting", branch, got, head)
		}
	}
	return EnsureWorktree(ctx, repo, path, branch, "", head)
}
