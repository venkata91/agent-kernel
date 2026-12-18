package devlane

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/venkata91/agent-kernel/internal/store"
)

func githubSlug(origin string) string {
	if strings.Contains(origin, "://") {
		u, err := url.Parse(origin)
		if err != nil || u.Scheme != "https" && u.Scheme != "http" && u.Scheme != "ssh" && u.Scheme != "git" {
			return ""
		}
	}
	host, slug := splitOrigin(origin)
	parts := strings.Split(slug, "/")
	if host != "github.com" || len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return ""
	}
	for _, part := range parts {
		for _, r := range part {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
				r == '-' || r == '_' || r == '.') {
				return ""
			}
		}
		if part == "." || part == ".." {
			return ""
		}
	}
	return slug
}

func (g GH) repositoryAuth(ctx context.Context, account string) (*accountAuth, error) {
	if account != "" {
		token, err := AccountToken(ctx, g.Bin, account, "github.com")
		if err != nil {
			return nil, err
		}
		return &accountAuth{"github.com", token}, nil
	}
	return nil, nil
}

var ErrRepositoryGone = errors.New("GitHub repository not found")
var repositoryGoneRE = regexp.MustCompile(`\(HTTP (404|410)\)`)

func (g GH) repositoryID(ctx context.Context, dir, origin string, auth *accountAuth) (string, error) {
	out, err := g.runAuth(ctx, dir, auth, "api", "--hostname", "github.com", "--jq", ".id", "repos/"+githubSlug(origin))
	if err != nil {
		if ctx.Err() == nil && repositoryGoneRE.MatchString(err.Error()) {
			return "", fmt.Errorf("%w: %v", ErrRepositoryGone, err)
		}
		return "", err
	}
	n, err := strconv.ParseInt(out, 10, 64)
	if err != nil || n <= 0 {
		return "", fmt.Errorf("GitHub returned no repository id for %s", origin)
	}
	return strconv.FormatInt(n, 10), nil
}

// RepositoryID verifies the identity behind a GitHub origin, with its configured account.
func (g GH) RepositoryID(ctx context.Context, dir, account, origin string) (string, error) {
	if githubSlug(origin) == "" {
		return "", fmt.Errorf("origin %s is not a github.com repository URL", origin)
	}
	auth, err := g.repositoryAuth(ctx, account)
	if err != nil {
		return "", err
	}
	return g.repositoryID(ctx, dir, origin, auth)
}

// RepositoryRename returns the shared GitHub id, or no id when the repos
// differ or either name no longer exists. Other lookup failures are errors.
func (g GH) RepositoryRename(ctx context.Context, dir, account, old, current string) (string, error) {
	if githubSlug(old) == "" || githubSlug(current) == "" {
		return "", nil
	}
	auth, err := g.repositoryAuth(ctx, account)
	if err != nil {
		return "", err
	}
	a, err := g.repositoryID(ctx, dir, old, auth)
	if errors.Is(err, ErrRepositoryGone) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	b, err := g.repositoryID(ctx, dir, current, auth)
	if errors.Is(err, ErrRepositoryGone) || err == nil && a != b {
		return "", nil
	}
	return b, err
}

// AliasRepositoryID checks only origins with aliases, so ordinary local
// registration and submission need no forge call.
func (g GH) AliasRepositoryID(ctx context.Context, q store.Q, dir, account, origin string) (string, error) {
	slug := githubSlug(origin)
	if slug == "" {
		return "", nil
	}
	has, err := store.HasRepoAliases(q, "github.com/"+slug)
	if err != nil || !has {
		return "", err
	}
	return g.RepositoryID(ctx, dir, account, origin)
}

// OriginRename returns the current remotes only when every changed origin
// URL names the same GitHub repository. The handoff remote stays strict.
// The caller must persist the change before delivering to the new URLs.
func (g GH) OriginRename(ctx context.Context, l *store.Lane) (fetch, push, githubID string, ok bool) {
	if l.OriginURL == "" {
		return "", "", "", false
	}
	fetch, push, err := Remotes(l.Repo)
	if err != nil || githubSlug(l.OriginURL) == "" || githubSlug(fetch) == "" ||
		fetch == l.OriginURL && push == l.PushURL {
		return "", "", "", false
	}
	if l.HandoffURL != "" {
		u, err := HandoffURL(l.Repo)
		if err != nil || u != l.HandoffURL {
			return "", "", "", false
		}
	}
	account, _, err := repoAccount(l.Repo)
	if err != nil {
		return "", "", "", false
	}
	for i, pair := range [][2]string{{l.OriginURL, fetch}, {l.PushURL, push}} {
		if pair[0] != pair[1] {
			id, err := g.RepositoryRename(ctx, l.Repo, account, pair[0], pair[1])
			if err != nil || id == "" {
				return "", "", "", false
			}
			if i == 0 {
				githubID = id
			}
		}
	}
	if githubID == "" {
		githubID, err = g.RepositoryID(ctx, l.Repo, account, fetch)
		if err != nil {
			return "", "", "", false
		}
	}
	return fetch, push, githubID, true
}
