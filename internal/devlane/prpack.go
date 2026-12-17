package devlane

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// PRPacker writes what a report lane reviewing a PR reads, so its worker
// needs no forge access of its own.
type PRPacker interface {
	// WritePRPack writes PR n of repo (host/owner/repo, origin's key) into
	// out. It is best-effort: what it could not read goes into
	// out/errors.txt, and only a failure to write out itself is returned.
	WritePRPack(ctx context.Context, dir, repo string, n int, out string) error
}

// PR pack file names, in the run dir's pr/.
const (
	PRPackDir        = "pr"
	PRPackView       = "pr.json"
	PRPackDiff       = "pr.diff"
	PRPackComments   = "review-comments.jsonl"
	PRPackErrors     = "errors.txt"
	prPackTimeout    = 2 * time.Minute
	prViewFields     = "number,url,title,body,state,author,baseRefName,headRefName,headRefOid,isDraft,labels,files,commits,comments,reviews,reviewDecision,statusCheckRollup,additions,deletions"
	prCommentsFields = `.[] | {path, line, original_line, side, author: .user.login, body, in_reply_to_id, commit_id, created_at}`
)

// FetchPR puts PR n's head (GitHub's refs/pull/N/head on origin) on branch,
// unless branch exists already, and returns the commit branch is on.
func FetchPR(ctx context.Context, repo, branch string, n int) (string, error) {
	ref := "refs/heads/" + branch
	ok, err := hasBranch(ctx, repo, branch)
	if err != nil {
		return "", err
	}
	if !ok {
		// Into the branch, not FETCH_HEAD, which other fetches in repo share.
		// Locked too: an origin fetch refspec may map refs/pull, which git then
		// updates as well.
		if err := fetching(ctx, repo, func() error {
			_, err := gitCtx(ctx, repo, "fetch", "--no-tags", "origin", fmt.Sprintf("refs/pull/%d/head:%s", n, ref))
			return err
		}); err != nil {
			return "", err
		}
	}
	return gitCtx(ctx, repo, "rev-parse", "--verify", ref+"^{commit}")
}

var sshBin = "ssh"

// GHRepo is origin's key (host/owner/repo) as gh names the repo. An SSH
// origin's host may be an alias in ssh's config, which gh has no login for,
// so it becomes the real hostname, as gh's own remote resolution does.
func GHRepo(originURL, key string) string {
	host, rest, ok := strings.Cut(key, "/")
	if !sshURL(originURL) || !ok {
		return key
	}
	return sshHostname(host) + "/" + rest
}

// sshURL reports whether a git URL is ssh, scp-like or ssh://.
func sshURL(u string) bool {
	return strings.HasPrefix(u, "ssh://") ||
		!strings.Contains(u, "://") && !filepath.IsAbs(u) && strings.Contains(u, ":")
}

// sshHostname is the hostname ssh's config gives host, host itself when it
// gives none.
func sshHostname(host string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, sshBin, "-G", host).Output()
	if err != nil {
		return host
	}
	for _, line := range strings.Split(string(out), "\n") {
		if h, ok := strings.CutPrefix(line, "hostname "); ok && strings.TrimSpace(h) != "" {
			return strings.ToLower(strings.TrimSpace(h))
		}
	}
	return host
}

func (g GH) WritePRPack(ctx context.Context, dir, repo string, n int, out string) error {
	ctx, cancel := context.WithTimeout(ctx, prPackTimeout)
	defer cancel()
	// A refused launch's retry reuses the run dir: its read-only files can't
	// be rewritten, and its errors.txt may no longer hold.
	if err := os.RemoveAll(out); err != nil {
		return err
	}
	if err := os.MkdirAll(out, 0o700); err != nil {
		return err
	}
	host, nwo, ok := strings.Cut(repo, "/")
	if !ok || host == "" || strings.Count(nwo, "/") != 1 {
		return writeReadOnly(filepath.Join(out, PRPackErrors), fmt.Sprintf("origin %q is not a GitHub repo\n", repo))
	}
	num := fmt.Sprint(n)
	var errs []string
	for _, f := range []struct {
		name string
		args []string
	}{
		{PRPackView, []string{"pr", "view", num, "-R", repo, "--json", prViewFields}},
		{PRPackDiff, []string{"pr", "diff", num, "-R", repo}},
		{PRPackComments, []string{"api", "--hostname", host, "--paginate", "--jq", prCommentsFields, "repos/" + nwo + "/pulls/" + num + "/comments"}},
	} {
		s, err := g.run(ctx, dir, f.args...)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", f.name, err))
			continue
		}
		if err := writeReadOnly(filepath.Join(out, f.name), s+"\n"); err != nil {
			return err
		}
	}
	if len(errs) > 0 {
		return writeReadOnly(filepath.Join(out, PRPackErrors), strings.Join(errs, "\n")+"\n")
	}
	return nil
}

// writeReadOnly writes a file the worker reads but should not change.
func writeReadOnly(path, s string) error {
	return os.WriteFile(path, []byte(s), 0o400)
}

// WritePRPackError records that no pack could be read, for a forge with no
// PRPacker.
func WritePRPackError(out, why string) error {
	if err := os.MkdirAll(out, 0o700); err != nil {
		return err
	}
	return writeReadOnly(filepath.Join(out, PRPackErrors), why+"\n")
}
