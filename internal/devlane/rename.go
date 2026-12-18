package devlane

import (
	"context"
	"strconv"
	"strings"

	"github.com/venkata91/agent-kernel/internal/store"
)

func githubSlug(origin string) string {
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

// SameRepository verifies both URLs with GitHub, using account rather than
// gh's active login when set. A failed lookup is not evidence of a rename.
func (g GH) SameRepository(ctx context.Context, dir, account, old, current string) bool {
	if githubSlug(old) == "" || githubSlug(current) == "" {
		return false
	}
	var auth *accountAuth
	if account != "" {
		bin := g.Bin
		if bin == "" {
			bin = "gh"
		}
		token, err := AccountToken(ctx, bin, account, "github.com")
		if err != nil {
			return false
		}
		auth = &accountAuth{"github.com", token}
	}
	id := func(origin string) string {
		out, err := g.runAuth(ctx, dir, auth, "api", "--hostname", "github.com", "--jq", ".id", "repos/"+githubSlug(origin))
		n, parseErr := strconv.ParseInt(out, 10, 64)
		if err != nil || parseErr != nil || n <= 0 {
			return ""
		}
		return strconv.FormatInt(n, 10)
	}
	a, b := id(old), id(current)
	return a != "" && a == b
}

// OriginRename returns the current remotes only when every changed origin
// URL names the same GitHub repository. The handoff remote stays strict.
// The caller must persist the change before delivering to the new URLs.
func (g GH) OriginRename(ctx context.Context, l *store.Lane) (fetch, push string, ok bool) {
	if l.OriginURL == "" {
		return "", "", false
	}
	fetch, push, err := Remotes(l.Repo)
	if err != nil || fetch == l.OriginURL && push == l.PushURL {
		return "", "", false
	}
	if l.HandoffURL != "" {
		u, err := HandoffURL(l.Repo)
		if err != nil || u != l.HandoffURL {
			return "", "", false
		}
	}
	account, _, err := repoAccount(l.Repo)
	if err != nil {
		return "", "", false
	}
	for _, pair := range [][2]string{{l.OriginURL, fetch}, {l.PushURL, push}} {
		if pair[0] != pair[1] && !g.SameRepository(ctx, l.Repo, account, pair[0], pair[1]) {
			return "", "", false
		}
	}
	return fetch, push, true
}
