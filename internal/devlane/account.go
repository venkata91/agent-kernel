package devlane

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"

	"github.com/venkata91/agent-kernel/internal/gitenv"
	"github.com/venkata91/agent-kernel/internal/store"
)

// A repo's account is the gh login the kernel's own GitHub calls for it run
// as, for a repo gh's active account can't reach. Its token is read from gh
// for each call and handed only to that call's process: never to a worker,
// and never stored.

// accountRe is a GitHub login, or an Enterprise Managed User's, which ends
// in _ and the enterprise's short code.
var accountRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}(?:_[A-Za-z0-9]{1,39})?$`)

// ValidAccount reports whether name can be a GitHub login.
func ValidAccount(name string) bool { return accountRe.MatchString(name) }

type accountSource struct {
	q  store.Q
	gh string
}

var accounts atomic.Pointer[accountSource]

// UseAccounts makes the kernel's gh calls, and its git fetches and pushes, in
// a registered repo with an account run as that account, reading the
// registry from q and tokens from the gh binary gh. Until it is called they
// run as gh's active account and git's own credentials; a nil q puts them
// back.
func UseAccounts(q store.Q, gh string) {
	if q == nil {
		accounts.Store(nil)
		return
	}
	if gh == "" {
		gh = "gh"
	}
	accounts.Store(&accountSource{q, gh})
}

// AccountsGH is the gh binary UseAccounts set, or "" before it is called.
func AccountsGH() string {
	if a := accounts.Load(); a != nil {
		return a.gh
	}
	return ""
}

// tokenVars are the variables gh and git-credential helpers take a token
// from. The kernel drops them where it reads a login's own token.
var tokenVars = []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"}

// gitTokenVar carries the token to the credential helper gitAuth sets, and
// gitHostVar the one host it answers for, in the git call's environment only.
const gitTokenVar, gitHostVar = "AK_GIT_TOKEN", "AK_GIT_HOST"

// credHelper answers git's credential get with the token in gitTokenVar, but
// only for https on gitHostVar: a worker can plant a url.insteadOf in the
// repo's config that sends the kernel's push to another host.
const credHelper = `!f() { [ "$1" = get ] || return 0; h=; p=; while IFS= read -r l && [ -n "$l" ]; do ` +
	`case "$l" in host=*) h="${l#host=}";; protocol=*) p="${l#protocol=}";; esac; done; ` +
	`[ "$p" = https ] && [ -n "$h" ] && [ "$h" = "$` + gitHostVar + `" ] || return 0; ` +
	`echo username=x-access-token; echo "password=$` + gitTokenVar + `"; }; f`

type accountAuth struct {
	host, token string
}

// ghEnv is the environment gh reads the token from.
func (a *accountAuth) ghEnv() []string {
	if a == nil {
		return nil
	}
	if ghEnterprise(a.host) {
		return []string{"GH_ENTERPRISE_TOKEN=" + a.token}
	}
	return []string{"GH_TOKEN=" + a.token}
}

// ghEnterprise reports whether gh reads host's token from
// GH_ENTERPRISE_TOKEN rather than GH_TOKEN: every host but github.com, a
// *.ghe.com tenancy and github.localhost, as go-gh's auth.IsEnterprise.
func ghEnterprise(host string) bool {
	h := strings.ToLower(host)
	switch {
	case h == "github.com" || strings.HasSuffix(h, ".github.com"):
		return false
	case h == "github.localhost" || strings.HasSuffix(h, ".github.localhost"):
		return false
	case strings.HasSuffix(h, ".ghe.com"):
		return false
	}
	return true
}

// gitAuth is the config and environment that make one git call authenticate
// over https with the token.
func (a *accountAuth) gitAuth() (set [][2]string, env []string) {
	if a == nil {
		return nil, nil
	}
	// The empty helper drops your own helpers, gh's included, for the call.
	// Ours is keyed to the host, which git matches after any insteadOf
	// rewrite, so a rewritten URL gets no helper at all.
	return [][2]string{{"credential.helper", ""}, {"credential.https://" + a.host + ".helper", credHelper}},
		[]string{gitTokenVar + "=" + a.token, gitHostVar + "=" + a.host}
}

// repoAccount returns the account the registry sets for the repo whose
// checkout, or a lane worktree of it, is dir, and the repo's origin. ""
// means none, or UseAccounts was never called. A lane worktree is found by
// the lane that made it, so its repo is the one the lane was registered
// with, whatever git says, even if the worktree was registered as a repo of
// its own as well.
func repoAccount(dir string) (account, origin string, err error) {
	src := accounts.Load()
	if src == nil || dir == "" {
		return "", "", nil
	}
	of, err := store.ResolveRepo(src.q, dir)
	if err != nil {
		return "", "", fmt.Errorf("reading the repo's account: %w", err)
	}
	r := of.Owner()
	if r == nil {
		return "", "", nil
	}
	rc, err := ParseRepoConfig(r)
	if err != nil || rc.Account == "" {
		return "", "", err
	}
	return rc.Account, r.Origin, nil
}

// ghHost is the host gh knows a git URL's GitHub repo by, github.com when it
// names none. An ssh URL's host may be an alias in ssh's config, which gh
// has no login for, so it becomes the real hostname, as GHRepo does.
func ghHost(u string) string {
	h, _ := splitOrigin(u)
	if h == "" {
		return "github.com"
	}
	if sshURL(u) {
		return sshHostname(h)
	}
	return h
}

// splitOrigin splits a git URL, https or scp-like, into its host and the
// owner/repo path, without .git.
func splitOrigin(u string) (host, slug string) {
	if p, err := url.Parse(u); err == nil && p.Host != "" {
		host, slug = p.Hostname(), p.Path
	} else if i := strings.Index(u, ":"); i > 0 && !strings.Contains(u[:i], "/") {
		host, slug = u[:i], u[i+1:]
		if j := strings.LastIndex(host, "@"); j >= 0 {
			host = host[j+1:]
		}
	}
	slug = strings.TrimSuffix(strings.Trim(slug, "/"), ".git")
	return strings.ToLower(host), slug
}

// ghAuthFor returns the call-scoped auth for a gh call in dir, nil when its
// repo has no account.
func ghAuthFor(ctx context.Context, dir string) (*accountAuth, error) {
	account, origin, err := repoAccount(dir)
	if err != nil || account == "" {
		return nil, err
	}
	host := ghHost(origin)
	token, err := AccountToken(ctx, accounts.Load().gh, account, host)
	if err != nil {
		return nil, err
	}
	return &accountAuth{host, token}, nil
}

// gitAuthFor returns the config and environment for git call args in dir,
// which talks to a remote, when dir's repo has an account. Only an https
// remote gets the token. Any other, an ssh one or a path, needs none, and
// gets git's credential helpers dropped all the same: an https rewrite of
// it then fails rather than run as your own login.
func gitAuthFor(ctx context.Context, dir string, args []string) (set [][2]string, env []string, err error) {
	account, origin, err := repoAccount(dir)
	if err != nil || account == "" {
		return nil, nil, err
	}
	u := remoteArg(args)
	if !gitURL(u) {
		u = origin // a remote name: the kernel names only origin
	}
	return urlAuth(ctx, accounts.Load().gh, account, u)
}

// urlAuth is the config and environment that make a git call to remote URL
// u run as account, reading its token from the gh binary gh.
func urlAuth(ctx context.Context, gh, account, u string) (set [][2]string, env []string, err error) {
	if !strings.HasPrefix(strings.ToLower(u), "https://") {
		return [][2]string{{"credential.helper", ""}}, nil, nil
	}
	p, err := url.Parse(u)
	if err != nil || p.Hostname() == "" {
		return nil, nil, fmt.Errorf("remote %q has no host", u)
	}
	token, err := AccountToken(ctx, gh, account, strings.ToLower(p.Hostname()))
	if err != nil {
		return nil, nil, err
	}
	// git keys credentials by host and any port.
	set, env = (&accountAuth{strings.ToLower(p.Host), token}).gitAuth()
	return set, env, nil
}

// remoteArg is the remote a git call that talks to one names: its first
// argument that isn't a flag. "" for none, which is origin to git.
func remoteArg(args []string) string {
	rest := args[1:]
	if args[0] == "lfs" {
		rest = args[2:]
	}
	for _, a := range rest {
		if !strings.HasPrefix(a, "-") {
			return a
		}
	}
	return ""
}

// gitURL reports whether a git remote argument is a URL or path rather than
// a remote's name.
func gitURL(u string) bool {
	if strings.Contains(u, "://") || filepath.IsAbs(u) {
		return true
	}
	i := strings.Index(u, ":")
	return i > 0 && !strings.Contains(u[:i], "/")
}

// AccountToken returns gh's token for its login account on host.
func AccountToken(ctx context.Context, gh, account, host string) (string, error) {
	cmd := command(ctx, gh, "auth", "token", "--hostname", host, "--user", account)
	cmd.Env = append(gitenv.Without(env(), tokenVars), "GH_PROMPT_DISABLED=1", "NO_COLOR=1")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := runCmd(ctx, cmd); err != nil {
		if unanswered(ctx, err) {
			return "", fmt.Errorf("%w: gh auth token --user %s on %s: %v", ErrAccountUnchecked, account, host, err)
		}
		return "", fmt.Errorf("no gh login for account %s on %s (%v: %s); fix: gh auth login --hostname %s, "+
			"as %s, or set the repo's account with add_repo", account, host, err, strings.TrimSpace(errb.String()),
			host, account)
	}
	token := strings.TrimSpace(out.String())
	if token == "" || strings.ContainsAny(token, " \n") {
		return "", fmt.Errorf("gh auth token --user %s gave no token", account)
	}
	return token, nil
}

// ErrAccountUnchecked marks a CheckAccount failure that is no answer about
// the account, such as a timeout, a gh that didn't run, or a server error,
// so trying again may pass.
var ErrAccountUnchecked = errors.New("the account could not be checked")

// deniedRe matches the statuses gh api reports when the login can't see the
// repo: bad credentials, forbidden, or not found.
var deniedRe = regexp.MustCompile(`\(HTTP 40[134]\)`)

// unanswered reports whether a gh run's error says nothing about the
// account: it timed out, or gh didn't run or exit on its own.
func unanswered(ctx context.Context, err error) bool {
	var exit *exec.ExitError
	return ctx.Err() != nil || !errors.As(err, &exit) || !exit.Exited()
}

// CheckAccount refuses an account that can't push to the GitHub repo at
// origin: no gh login for it, or a login without push access.
func CheckAccount(ctx context.Context, gh, account, origin string) error {
	host, slug := splitOrigin(origin)
	if host == "" || strings.Count(slug, "/") != 1 {
		return fmt.Errorf("account %s: origin %s is not a GitHub repo URL", account, origin)
	}
	host = ghHost(origin)
	token, err := AccountToken(ctx, gh, account, host)
	if err != nil {
		return err
	}
	cmd := command(ctx, gh, "api", "--hostname", host, "repos/"+slug, "--jq", ".permissions.push")
	cmd.Env = append(gitenv.Without(env(), tokenVars), "GH_PROMPT_DISABLED=1", "NO_COLOR=1")
	cmd.Env = append(cmd.Env, (&accountAuth{host, token}).ghEnv()...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := runCmd(ctx, cmd); err != nil {
		if unanswered(ctx, err) || !deniedRe.MatchString(errb.String()) {
			return fmt.Errorf("%w: gh api repos/%s as %s: %v: %s", ErrAccountUnchecked, slug, account, err,
				strings.TrimSpace(errb.String()))
		}
		return fmt.Errorf("account %s cannot read %s (%v: %s); fix: give %s access to %s, or change the repo's "+
			"account with add_repo", account, slug, err, strings.TrimSpace(errb.String()), account, slug)
	}
	if strings.TrimSpace(out.String()) != "true" {
		return fmt.Errorf("account %s cannot push to %s; fix: give %s write access to %s, or change the repo's "+
			"account with add_repo", account, slug, account, slug)
	}
	return nil
}

// isRemoteCall reports whether git args talk to a remote, which is where a
// repo's account applies.
func isRemoteCall(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "push", "fetch", "ls-remote", "pull":
		return true
	case "lfs":
		return len(args) > 1 && (args[1] == "push" || args[1] == "fetch")
	}
	return false
}
