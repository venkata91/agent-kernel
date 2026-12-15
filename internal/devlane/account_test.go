package devlane

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	// The push gets the helper and token; a local call such as rev-parse doesn't.
	var pushLines []string
	for _, call := range strings.Split(gitCalls, "\n") {
		if strings.HasPrefix(call, "-c ") && strings.Contains(call, " push ") {
			pushLines = append(pushLines, call)
		}
	}
	if len(pushLines) == 0 || !strings.Contains(gitCalls, "AK_GIT_TOKEN="+token) ||
		!strings.Contains(gitCalls, "=credential.helper") || strings.Contains(strings.Join(pushLines, "\n"), token) {
		t.Fatalf("push without the account's credential, or with the token in its arguments:\n%s", gitCalls)
	}
	if n := strings.Count(gitCalls, "AK_GIT_TOKEN="); n != 1 {
		t.Fatalf("%d git calls got the token, want only the push:\n%s", n, gitCalls)
	}
	tokens, _ := os.ReadFile(filepath.Join(ghDir, "tokens.log"))
	if !strings.HasPrefix(string(tokens), token+" pr list --head ak/acct") {
		t.Fatalf("gh pr list, run in the lane worktree, did not get the token: %q", tokens)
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

	// A login gh doesn't have fails the call with the fix, before git runs.
	if _, err := UpdateRepoConfig(s, 2, f.repo, func(rc *RepoConfig) { rc.Account = "bob" }); err != nil {
		t.Fatal(err)
	}
	err = push(t.Context(), f.wt(wt), f.origin, "ak/acct", sha, "")
	if err == nil || !strings.Contains(err.Error(), "no gh login for account bob") ||
		!strings.Contains(err.Error(), "gh auth login") {
		t.Fatalf("push as a missing login: %v", err)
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
