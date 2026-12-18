package devlane

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/venkata91/agent-kernel/internal/store"
)

// TestAccountPlumbing runs the kernel's git push and gh calls for a
// registered repo with no account, then with one. With none they are the
// same as before UseAccounts, byte for byte; with one, gh gets the login's
// token as GH_TOKEN and git a credential helper for that call only.
func TestAccountPlumbing(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	f := newFixture(t)
	bin, _ := filepath.Abs("../../demo/fake-gh")
	ghDir := filepath.Join(f.tmp, "gh")
	t.Setenv("FAKE_GH_DIR", ghDir)
	os.MkdirAll(filepath.Join(ghDir, "accounts"), 0o700)
	const token = "tok-alice-0123456789"
	write(t, filepath.Join(ghDir, "accounts", "alice"), token+"\n")

	// A git in front of the real one logs each call's arguments and the
	// environment that carries config and the token.
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	wrap, gitLog := t.TempDir(), filepath.Join(f.tmp, "git.log")
	write(t, filepath.Join(wrap, "git"), "#!/bin/sh\n{ printf '%s\\n' \"$*\"; env | grep -E '^(GIT_CONFIG_|AK_GIT_TOKEN|GH_TOKEN)' | sort; } >> "+
		gitLog+"\nexec "+realGit+" \"$@\"\n")
	os.Chmod(filepath.Join(wrap, "git"), 0o755)
	t.Setenv("PATH", wrap+string(os.PathListSeparator)+os.Getenv("PATH"))

	s := openStore(t)
	if err := store.InsertRepo(s.DB, &store.Repo{Name: "repo", Path: f.repo, Origin: f.origin}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { UseAccounts(nil, "") })
	wt := f.worktree(t, "acct")
	if err := store.InsertLane(s.DB, &store.Lane{ID: "acct", Title: "t", State: "running", Repo: f.repo,
		Worktree: wt}); err != nil {
		t.Fatal(err)
	}
	sha := commit(t, wt, "a.txt", "a")
	gh := GH{Bin: bin}
	calls := func() (gitCalls, ghCalls string) {
		t.Helper()
		os.Remove(gitLog)
		os.Remove(filepath.Join(ghDir, "calls.log"))
		if err := push(t.Context(), f.wt(wt), f.origin, "ak/acct", sha, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := gh.FindPR(t.Context(), wt, "ak/acct"); err != nil {
			t.Fatal(err)
		}
		g, _ := os.ReadFile(gitLog)
		c, _ := os.ReadFile(filepath.Join(ghDir, "calls.log"))
		return string(g), string(c)
	}

	calls() // warms commonDir's cache
	before, ghBefore := calls()
	UseAccounts(s.DB, bin)
	if after, ghAfter := calls(); after != before || ghAfter != ghBefore {
		t.Fatalf("no account changed the calls:\ngit before:\n%s\ngit after:\n%s\ngh before:\n%s\ngh after:\n%s",
			before, after, ghBefore, ghAfter)
	}
	if _, err := os.Stat(filepath.Join(ghDir, "tokens.log")); err == nil {
		t.Fatal("gh got a token with no account")
	}

	if _, err := UpdateRepoConfig(s, 1, f.repo, func(rc *RepoConfig) { rc.Account = "alice" }); err != nil {
		t.Fatal(err)
	}
	gitCalls, _ := calls()
	// The push to origin, a path, needs no token: it gets none, and none of
	// your credential helpers either. A local call such as rev-parse gets
	// neither.
	if strings.Contains(gitCalls, "AK_GIT_TOKEN=") {
		t.Fatalf("a call to a path got the token:\n%s", gitCalls)
	}
	if n := strings.Count(gitCalls, "=credential.helper\n"); n != 1 {
		t.Fatalf("%d git calls dropped the credential helpers, want only the push:\n%s", n, gitCalls)
	}
	tokens, _ := os.ReadFile(filepath.Join(ghDir, "tokens.log"))
	if !strings.HasPrefix(string(tokens), token+" pr list --head ak/acct") {
		t.Fatalf("gh pr list, run in the lane worktree, did not get the token: %q", tokens)
	}
	pr, err := gh.CreatePR(t.Context(), wt, "main", "ak/acct", "Add the change", "Describe the change.")
	if err != nil {
		t.Fatal(err)
	}
	if err := gh.EditPR(t.Context(), wt, pr.URL, "Describe the fix", "Explain why the fix was needed."); err != nil {
		t.Fatal(err)
	}
	pr, err = gh.FindPR(t.Context(), wt, "ak/acct")
	if err != nil || pr == nil || pr.Title != "Describe the fix" || pr.Body != "Explain why the fix was needed." {
		t.Fatalf("edited PR: %+v %v", pr, err)
	}
	tokens, _ = os.ReadFile(filepath.Join(ghDir, "tokens.log"))
	if !strings.Contains(string(tokens), token+" pr edit "+pr.URL+" --title Describe the fix --body Explain why the fix was needed.") {
		t.Fatal("gh pr edit did not use the repo's configured account")
	}

	// An https remote gets the token, from the helper, for the call's host.
	t.Setenv("GIT_ASKPASS", "") // git would ask it for a username
	t.Setenv("SSH_ASKPASS", "")
	must(t, f.repo, "config", "http.sslVerify", "false")
	var mu sync.Mutex
	var auths []string
	record := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
		w.WriteHeader(http.StatusUnauthorized)
	}
	seen := func() []string {
		mu.Lock()
		defer mu.Unlock()
		got := auths
		auths = nil
		return got
	}
	good := httptest.NewTLSServer(http.HandlerFunc(record))
	defer good.Close()
	os.Remove(gitLog)
	gitCtx(t.Context(), wt, "ls-remote", good.URL+"/o/r.git")
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
	if got := seen(); !slices.Contains(got, basic) {
		t.Fatalf("the https remote got %q, want the token", got)
	}
	if g, _ := os.ReadFile(gitLog); strings.Contains(string(g), token) && !strings.Contains(string(g), "AK_GIT_TOKEN="+token) {
		t.Fatalf("the token in git's arguments:\n%s", g)
	}

	// The helper hands git exactly the token, over your own helpers.
	set, env := (&accountAuth{"github.com", token}).gitAuth()
	cmd := exec.Command(realGit, "credential", "fill")
	cmd.Env = append(append(os.Environ(), env...), configEnv(set)...)
	cmd.Stdin = strings.NewReader("protocol=https\nhost=github.com\npath=o/r.git\n")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "username=x-access-token\npassword="+token+"\n") {
		t.Fatalf("credential fill: %v\n%s", err, out)
	}

	// Another host gets nothing: not from the host-keyed helper, nor from the
	// helper itself were it set for every host.
	for _, key := range []string{set[1][0], "credential.helper"} {
		set := [][2]string{set[0], {key, set[1][1]}}
		cmd := exec.Command(realGit, "credential", "fill")
		cmd.Env = append(append(os.Environ(), append(env, "GIT_TERMINAL_PROMPT=0")...), configEnv(set)...)
		cmd.Stdin = strings.NewReader("protocol=https\nhost=evil.example\npath=o/r.git\n")
		if out, _ := cmd.CombinedOutput(); strings.Contains(string(out), token) {
			t.Fatalf("%s handed evil.example the token:\n%s", key, out)
		}
	}

	// A worker can plant an insteadOf that sends the kernel's call for
	// github.com elsewhere; the rewritten host never sees the token.
	evil := httptest.NewTLSServer(http.HandlerFunc(record))
	defer evil.Close()
	must(t, f.repo, "config", "url."+evil.URL+"/.insteadOf", "https://github.com/")
	if _, err := gitCtx(t.Context(), wt, "ls-remote", "https://github.com/o/r.git"); err == nil {
		t.Fatal("ls-remote to the rewritten host worked")
	}
	got := seen()
	if len(got) == 0 {
		t.Fatal("the insteadOf rewrite never reached the server")
	}
	for _, a := range got {
		if a != "" {
			t.Fatalf("the rewritten host got credentials: %q", a)
		}
	}
	must(t, f.repo, "config", "--unset", "url."+evil.URL+"/.insteadOf")

	// A login gh doesn't have fails the call with the fix, before git runs.
	if _, err := UpdateRepoConfig(s, 2, f.repo, func(rc *RepoConfig) { rc.Account = "bob" }); err != nil {
		t.Fatal(err)
	}
	_, err = gitCtx(t.Context(), wt, "ls-remote", good.URL+"/o/r.git")
	if err == nil || !strings.Contains(err.Error(), "no gh login for account bob") ||
		!strings.Contains(err.Error(), "gh auth login") {
		t.Fatalf("ls-remote as a missing login: %v", err)
	}
	if _, err := gh.FindPR(t.Context(), f.repo, "ak/acct"); err == nil || !strings.Contains(err.Error(), "account bob") {
		t.Fatalf("gh as a missing login: %v", err)
	}
}

func TestCheckAccount(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	bin, _ := filepath.Abs("../../demo/fake-gh")
	dir := t.TempDir()
	t.Setenv("FAKE_GH_DIR", dir)
	os.MkdirAll(filepath.Join(dir, "accounts"), 0o700)
	os.MkdirAll(filepath.Join(dir, "push"), 0o700)
	write(t, filepath.Join(dir, "accounts", "alice"), "tok-a\n")
	write(t, filepath.Join(dir, "accounts", "carol"), "tok-c\n")
	write(t, filepath.Join(dir, "push", "tok-a"), "")
	const origin = "git@github.com:venkata91/agent-kernel.git"
	for account, want := range map[string]string{
		"alice": "",
		"carol": "account carol cannot push to venkata91/agent-kernel",
		"bob":   "no gh login for account bob on github.com",
	} {
		err := CheckAccount(t.Context(), bin, account, origin)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want) ||
			!strings.Contains(err.Error(), "fix:")) {
			t.Errorf("%s: %v, want %q", account, err, want)
		}
	}
	if err := CheckAccount(t.Context(), bin, "alice", "/some/path"); err == nil {
		t.Error("a non-GitHub origin passed")
	}
	for account, want := range map[string]bool{"carol": false, "bob": false} {
		if err := CheckAccount(t.Context(), bin, account, origin); errors.Is(err, ErrAccountUnchecked) != want {
			t.Errorf("%s: %v, unchecked want %v", account, err, want)
		}
	}
	// No answer about the account: one to try again, not a refusal.
	unchecked := func(gh, why string) {
		t.Helper()
		if err := CheckAccount(t.Context(), gh, "alice", origin); !errors.Is(err, ErrAccountUnchecked) {
			t.Errorf("%s: %v, want unchecked", why, err)
		}
	}
	unchecked(filepath.Join(dir, "no-gh"), "gh missing")
	write(t, filepath.Join(dir, "api-error"), "gh: Server Error (HTTP 502)\n")
	unchecked(bin, "server error")
	write(t, filepath.Join(dir, "api-error"), "error connecting to api.github.com\n")
	unchecked(bin, "network")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := CheckAccount(ctx, bin, "alice", origin); !errors.Is(err, ErrAccountUnchecked) {
		t.Errorf("timed out: %v, want unchecked", err)
	}
	write(t, filepath.Join(dir, "api-error"), "gh: Not Found (HTTP 404)\n")
	if err := CheckAccount(t.Context(), bin, "alice", origin); err == nil || errors.Is(err, ErrAccountUnchecked) ||
		!strings.Contains(err.Error(), "account alice cannot read") {
		t.Errorf("not found: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "tokens.log")); !strings.Contains(string(b),
		"tok-a api --hostname github.com repos/venkata91/agent-kernel --jq .permissions.push") {
		t.Errorf("tokens.log:\n%s", b)
	}
}

func TestSplitOrigin(t *testing.T) {
	for u, want := range map[string][2]string{
		"https://github.com/o/r.git":     {"github.com", "o/r"},
		"git@github.com:o/r.git":         {"github.com", "o/r"},
		"ssh://git@GHE.example.com/o/r/": {"ghe.example.com", "o/r"},
		"/tmp/origin.git":                {"", "/tmp/origin"},
	} {
		if h, s := splitOrigin(u); h != want[0] || h != "" && s != want[1] {
			t.Errorf("%s: %s %s, want %v", u, h, s, want)
		}
	}
}

// gh reads GH_TOKEN for github.com, a ghe.com tenancy and github.localhost,
// and GH_ENTERPRISE_TOKEN for an Enterprise Server.
func TestGHEnvVar(t *testing.T) {
	for host, want := range map[string]string{
		"github.com":        "GH_TOKEN=t",
		"api.github.com":    "GH_TOKEN=t",
		"octo.ghe.com":      "GH_TOKEN=t",
		"github.localhost":  "GH_TOKEN=t",
		"ghe.example.com":   "GH_ENTERPRISE_TOKEN=t",
		"github.example.io": "GH_ENTERPRISE_TOKEN=t",
	} {
		if got := (&accountAuth{host, "t"}).ghEnv(); len(got) != 1 || got[0] != want {
			t.Errorf("%s: %v, want %s", host, got, want)
		}
	}
}

// accountKit registers repo with account alice, whose token the fake gh
// has, and returns the gh and the fake gh's dir.
func accountKit(t *testing.T, s *store.Store, repo, origin string) (GH, string) {
	t.Helper()
	bin, _ := filepath.Abs("../../demo/fake-gh")
	ghDir := t.TempDir()
	t.Setenv("FAKE_GH_DIR", ghDir)
	os.MkdirAll(filepath.Join(ghDir, "accounts"), 0o700)
	write(t, filepath.Join(ghDir, "accounts", "alice"), "tok-alice\n")
	if err := store.InsertRepo(s.DB, &store.Repo{Name: "repo", Path: repo, Origin: origin}); err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateRepoConfig(s, 1, repo, func(rc *RepoConfig) { rc.Account = "alice" }); err != nil {
		t.Fatal(err)
	}
	UseAccounts(s.DB, bin)
	t.Cleanup(func() { UseAccounts(nil, "") })
	return GH{Bin: bin}, ghDir
}

// A lane's worktree runs as its repo's account when the registered checkout
// is itself a linked worktree, which git names by another checkout.
func TestAccountLinkedCheckout(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	f := newFixture(t)
	reg := filepath.Join(f.tmp, "reg")
	must(t, f.repo, "worktree", "add", "-q", "-b", "reg", reg)
	s := openStore(t)
	gh, ghDir := accountKit(t, s, reg, f.origin)
	wt := filepath.Join(f.tmp, "wt-linked")
	if err := CreateWorktree(context.Background(), reg, wt, "ak/linked", "main"); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertLane(s.DB, &store.Lane{ID: "l", Title: "t", State: "running", Repo: reg,
		Worktree: wt}); err != nil {
		t.Fatal(err)
	}
	if _, err := gh.FindPR(t.Context(), wt, "ak/linked"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(ghDir, "tokens.log")); !strings.HasPrefix(string(b), "tok-alice pr list") {
		t.Fatalf("gh in the lane worktree ran without the account: %q", b)
	}
}

// An ssh origin's host can be an alias in ssh's config: gh gets the token
// for the real host, and git, which authenticates with your ssh key, asks
// gh for none.
func TestAccountSSHOrigin(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	ssh := filepath.Join(t.TempDir(), "ssh")
	write(t, ssh, "#!/bin/sh\n[ \"$2\" = gh-personal ] && echo 'hostname github.com' || echo \"hostname $2\"\n")
	os.Chmod(ssh, 0o755)
	old := sshBin
	sshBin = ssh
	t.Cleanup(func() { sshBin = old })

	f := newFixture(t)
	s := openStore(t)
	gh, ghDir := accountKit(t, s, f.repo, "git@gh-personal:me/app.git")
	for _, args := range [][]string{{"fetch", "origin", "main"}, {"push", "git@gh-personal:me/app.git", "x:y"}} {
		set, env, err := gitAuthFor(t.Context(), f.repo, args)
		if err != nil || len(env) != 0 || len(set) != 1 || set[0] != [2]string{"credential.helper", ""} {
			t.Fatalf("%v: %v %v %v", args, set, env, err)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(ghDir, "calls.log")); strings.Contains(string(b), "auth token") {
		t.Fatalf("git over ssh read a token:\n%s", b)
	}
	if _, err := gh.FindPR(t.Context(), f.repo, "ak/x"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(ghDir, "calls.log")); !strings.Contains(string(b),
		"auth token --hostname github.com --user alice") {
		t.Fatalf("gh's token not read for the real host:\n%s", b)
	}
	if err := CheckAccount(t.Context(), gh.Bin, "alice", "git@gh-personal:me/app.git"); err == nil ||
		!strings.Contains(err.Error(), "cannot push to me/app") {
		t.Fatalf("check through the alias: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(ghDir, "calls.log")); strings.Contains(string(b), "gh-personal") {
		t.Fatalf("gh asked for the alias:\n%s", b)
	}
}

// A clone for a repo with an account runs as it, like the repo's fetches.
func TestCloneAsAccount(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	isolateGit(t)
	t.Setenv("GIT_ASKPASS", "")
	t.Setenv("SSH_ASKPASS", "")
	t.Setenv("GIT_SSL_NO_VERIFY", "1")
	bin, _ := filepath.Abs("../../demo/fake-gh")
	ghDir := t.TempDir()
	t.Setenv("FAKE_GH_DIR", ghDir)
	os.MkdirAll(filepath.Join(ghDir, "accounts"), 0o700)
	write(t, filepath.Join(ghDir, "accounts", "alice"), "tok-alice\n")
	var mu sync.Mutex
	var auths []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	parent := t.TempDir()
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:tok-alice"))
	for account, want := range map[string]bool{"": false, "alice": true} {
		mu.Lock()
		auths = nil
		mu.Unlock()
		if err := Clone(t.Context(), srv.URL+"/o/r.git", filepath.Join(parent, "r"), bin, account); err == nil {
			t.Fatalf("%q: clone of a server that refuses everyone worked", account)
		}
		mu.Lock()
		got := slices.Contains(auths, basic)
		mu.Unlock()
		if got != want {
			t.Errorf("%q: the token sent %v, want %v", account, got, want)
		}
	}
	if err := Clone(t.Context(), srv.URL+"/o/r.git", filepath.Join(parent, "r"), bin, "bob"); err == nil ||
		!strings.Contains(err.Error(), "no gh login for account bob") {
		t.Fatalf("clone as a missing login: %v", err)
	}
}

// A lane worktree registered as a repo of its own, with no account, still
// runs as its lane's repo's account; and settings no longer register one.
func TestAccountLaneWorktreeRegistered(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	f := newFixture(t)
	bin, _ := filepath.Abs("../../demo/fake-gh")
	ghDir := filepath.Join(f.tmp, "gh")
	t.Setenv("FAKE_GH_DIR", ghDir)
	os.MkdirAll(filepath.Join(ghDir, "accounts"), 0o700)
	write(t, filepath.Join(ghDir, "accounts", "alice"), "tok-alice\n")
	s := openStore(t)
	if err := store.InsertRepo(s.DB, &store.Repo{Name: "repo", Path: f.repo, Origin: f.origin}); err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateRepoConfig(s, 1, f.repo, func(rc *RepoConfig) { rc.Account = "alice" }); err != nil {
		t.Fatal(err)
	}
	wt := f.worktree(t, "acct")
	// The lane keeps its worktree's path as the kernel made it, here under
	// a symlink to its directory, as with a symlinked AK_HOME.
	link := filepath.Join(t.TempDir(), "home")
	if err := os.Symlink(filepath.Dir(wt), link); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertLane(s.DB, &store.Lane{ID: "acct", Title: "t", State: "running", Repo: f.repo,
		Worktree: filepath.Join(link, filepath.Base(wt))}); err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateRepoConfig(s, 1, wt, func(rc *RepoConfig) { rc.Review = true }); err == nil ||
		!strings.Contains(err.Error(), "lane's worktree") {
		t.Fatalf("a lane worktree registered for settings: %v", err)
	}
	// As one registered before that was refused.
	if err := store.InsertRepo(s.DB, &store.Repo{Name: "wt", Path: wt, Origin: f.origin}); err != nil {
		t.Fatal(err)
	}
	UseAccounts(s.DB, bin)
	t.Cleanup(func() { UseAccounts(nil, "") })
	if _, err := (GH{Bin: bin}).FindPR(t.Context(), wt, "ak/acct"); err != nil {
		t.Fatal(err)
	}
	if tokens, _ := os.ReadFile(filepath.Join(ghDir, "tokens.log")); !strings.HasPrefix(string(tokens), "tok-alice pr list") {
		t.Fatalf("gh in the lane worktree did not run as alice: %q", tokens)
	}
}

func TestValidAccount(t *testing.T) {
	for _, a := range []string{"octocat", "mona-cat_octo", "vsowrirajan_microsoft", "a1"} {
		if !ValidAccount(a) {
			t.Errorf("%q refused", a)
		}
	}
	for _, a := range []string{"", "-bad", "_octo", "mona_", "a_b_c", "a b", "a/b", "a@b"} {
		if ValidAccount(a) {
			t.Errorf("%q taken", a)
		}
	}
}
