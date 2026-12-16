package copilot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter"
)

func TestParseProbe(t *testing.T) {
	for _, c := range []struct {
		out    string
		exited bool
		state  string
		detail []string
	}{
		{"Execution failed: Model \"ak-login-probe\" is not available.\n\nAI Credits 0 (2s)\n", false, adapter.LoginOK,
			[]string{"copilot loaded its models"}},
		{"OK\n", true, adapter.LoginOK, []string{"a test prompt got an answer"}},
		// What CI saw from a token Copilot rejected: its model list didn't load.
		{"Error: Authentication failed\n\nYour GitHub token may be invalid, expired, or lacking the required permissions.\n", false,
			adapter.LoginMissing, []string{`"Error: Authentication failed"`, "Copilot Requests", "plan", "/login"}},
		{"Error: The provided personal access token (PAT) does not have Copilot Requests permission.\n", false,
			adapter.LoginMissing, []string{"lacks the Copilot Requests permission"}},
		{"Error: You are not licensed to use Copilot.\n", false, adapter.LoginMissing, []string{`"not licensed to use Copilot"`, "plan"}},
		{"Error: No authentication information found.\n\nCopilot can be authenticated...\n", false, adapter.LoginMissing,
			[]string{"no login", "/login", "COPILOT_GITHUB_TOKEN"}},
		{"Error: Classic Personal Access Tokens (ghp_) are not supported by Copilot.\n", false, adapter.LoginMissing,
			[]string{"classic ghp_ tokens", "Copilot Requests"}},
		{"Error: Authentication token found but could not be validated.\n\n  Failed to fetch PAT user login (401): GitHub returned: Bad credentials\n",
			false, adapter.LoginMissing, []string{"Bad credentials", "/login"}},
		// The same header with a network error says nothing about the login.
		{"Error: Authentication token found but could not be validated.\n\n  error sending request\n", false, adapter.LoginUnknown,
			[]string{"test prompt failed: Error: Authentication token found but could not be validated."}},
		{"Error: Failed to load models\n\nError: Failed native model HTTP request: error sending request\n", false, adapter.LoginUnknown,
			[]string{"test prompt failed: Error: Failed to load models"}},
		{"", false, adapter.LoginUnknown, []string{"test prompt failed: no output"}},
	} {
		l := ParseProbe([]byte(c.out), c.exited)
		if l.State != c.state {
			t.Errorf("%q: state %s (%s), want %s", c.out, l.State, l.Detail, c.state)
		}
		for _, d := range c.detail {
			if !strings.Contains(l.Detail, d) {
				t.Errorf("%q: detail %q lacks %q", c.out, l.Detail, d)
			}
		}
	}
}

// CheckLogin sends a test prompt for a model no Copilot has from a home seeded
// with the user's stored login, so it costs no model request and touches
// none of the user's sessions. A pass stands until the login changes.
func TestCheckLogin(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	bin := filepath.Join(dir, "copilot")
	os.WriteFile(bin, []byte(`#!/bin/sh
echo "$COPILOT_HOME|$*" >> `+calls+`
[ "$COPILOT_AUTO_UPDATE" = false ] && [ -z "${TMUX+x}" ] || { echo "bad env"; exit 9; }
case " $* " in *" --model ak-login-probe -p "*) ;; *) echo "bad args"; exit 9;; esac
case ${COPILOT_GITHUB_TOKEN:-} in
rejected) printf 'Error: Authentication failed\n\nYour GitHub token may be invalid, expired, or lacking the required permissions.\n'; exit 1;;
slow) sleep 5;;
"") grep -q '"authTokens"' "$COPILOT_HOME/config.json" || { echo "Error: No authentication information found."; exit 1; };;
esac
echo 'Execution failed: Model "ak-login-probe" is not available.' >&2
exit 1
`), 0o755)
	user, akHome := t.TempDir(), t.TempDir()
	t.Setenv("COPILOT_HOME", user)
	t.Setenv("TMUX", "/elsewhere,1,0")
	for _, k := range []string{"COPILOT_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	stored := `{"authTokens": {"https://github.com:me": "gho_stored"}, "loggedInUsers": [{"host": "https://github.com", "login": "me"}]}`
	os.WriteFile(filepath.Join(user, "config.json"), []byte(stored), 0o600)
	a := &Adapter{Bin: bin, Home: akHome}
	probes := func() []string {
		b, _ := os.ReadFile(calls)
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}

	if l := a.CheckLogin(); l.State != adapter.LoginOK {
		t.Fatalf("stored login: %+v", l)
	}
	home, _, _ := strings.Cut(probes()[0], "|")
	if filepath.Dir(home) != filepath.Join(akHome, "worker-home") {
		t.Fatalf("probe ran in COPILOT_HOME %s", home)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("probe home left behind: %v", err)
	}
	if l := a.CheckLogin(); l.State != adapter.LoginOK || len(probes()) != 1 {
		t.Fatalf("a pass for the same login is not kept: %+v, %d probes", l, len(probes()))
	}
	// A pass expires, in case the token is revoked.
	defer func(f func() time.Time) { now = f }(now)
	later := time.Now().Add(2 * time.Hour)
	now = func() time.Time { return later }
	if a.CheckLogin(); len(probes()) != 2 {
		t.Fatalf("an old pass is kept: %d probes", len(probes()))
	}

	t.Setenv("COPILOT_GITHUB_TOKEN", "rejected")
	l := a.CheckLogin()
	if l.State != adapter.LoginMissing || !strings.Contains(l.Detail, "Copilot Requests") ||
		!strings.Contains(l.Detail, "COPILOT_GITHUB_TOKEN") || len(probes()) != 3 {
		t.Fatalf("rejected token: %+v, %d probes", l, len(probes()))
	}
	// A refusal fails the lane, so a fix must count at the next launch.
	if a.CheckLogin(); len(probes()) != 4 {
		t.Fatalf("a refusal is kept: %d probes", len(probes()))
	}

	os.Unsetenv("COPILOT_GITHUB_TOKEN")
	a.CheckLogin()
	os.WriteFile(filepath.Join(user, "config.json"), []byte(`{}`), 0o600)
	if l := a.CheckLogin(); l.State != adapter.LoginMissing || len(probes()) != 6 {
		t.Fatalf("a changed stored login is not probed again: %+v, %d probes", l, len(probes()))
	}

	defer func(d time.Duration) { probeTimeout = d }(probeTimeout)
	probeTimeout = 500 * time.Millisecond
	t.Setenv("COPILOT_GITHUB_TOKEN", "slow")
	if l := a.CheckLogin(); l.State != adapter.LoginUnknown || !strings.Contains(l.Detail, "no answer within") {
		t.Fatalf("slow probe: %+v", l)
	}

	// The supervisor's shutdown stops a probe at once, and what it stopped
	// isn't kept, so the next supervisor asks again.
	probeTimeout = 30 * time.Second
	t.Setenv("HTTPS_PROXY", "http://proxy.invalid")
	n := len(probes())
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if l := a.CheckLoginContext(ctx); l.State != adapter.LoginUnknown || !strings.Contains(l.Detail, "stopped") ||
		time.Since(start) > 3*time.Second || len(probes()) != n+1 {
		t.Fatalf("stopped probe: %+v after %s, %d probes", l, time.Since(start), len(probes())-n)
	}
	probeTimeout = 500 * time.Millisecond
	if l := a.CheckLogin(); l.State != adapter.LoginUnknown || !strings.Contains(l.Detail, "no answer within") ||
		len(probes()) != n+2 {
		t.Fatalf("a stopped probe was kept: %+v, %d probes", l, len(probes())-n)
	}
}
