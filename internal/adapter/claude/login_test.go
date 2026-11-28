package claude

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/adapter"
)

func TestLoginFailure(t *testing.T) {
	for _, c := range []struct {
		event, payload, want string
	}{
		// Payloads Claude Code 2.1.332 sent on this kernel's dev box.
		{"StopFailure", `{"hook_event_name":"StopFailure","error":"authentication_failed","last_assistant_message":"Not logged in · Please run /login"}`,
			"worker not logged in: Not logged in · Please run /login"},
		{"StopFailure", `{"error":"authentication_failed","last_assistant_message":"Invalid API key · Fix external API key"}`,
			"worker not logged in: Invalid API key · Fix external API key"},
		{"StopFailure", `{"error":"authentication_failed"}`, "worker not logged in: authentication_failed"},
		{"StopFailure", `{"error":"unknown","last_assistant_message":"OAuth token has expired. Please run /login"}`,
			"worker not logged in: OAuth token has expired. Please run /login"},
		{"StopFailure", `{"error":"rate_limit","last_assistant_message":"API Error: 429"}`, ""},
		{"StopFailure", `not json`, ""},
		// A finished turn that talks about keys is not a failure.
		{"Stop", `{"last_assistant_message":"Fixed the Invalid API key error handling"}`, ""},
	} {
		got, ok := LoginFailure(c.event, []byte(c.payload))
		if got != c.want || ok != (c.want != "") {
			t.Errorf("%s %s: got %q %v", c.event, c.payload, got, ok)
		}
	}
	long := `{"error":"authentication_failed","last_assistant_message":"` + strings.Repeat("x", 500) + `"}`
	if got, _ := LoginFailure("StopFailure", []byte(long)); len(got) > 250 {
		t.Errorf("not clipped: %d", len(got))
	}
}

func TestParseAuthStatus(t *testing.T) {
	for _, c := range []struct{ in, state, detail string }{
		{`{"loggedIn": true, "authMethod": "oauth_token", "apiProvider": "firstParty", "email": "x@y"}`,
			adapter.LoginOK, "logged in via oauth_token (firstParty)"},
		{`{"loggedIn": false, "authMethod": "none", "apiProvider": "firstParty"}`, adapter.LoginMissing, "claude reports no login"},
		{`error: unknown command auth`, adapter.LoginUnknown, "claude auth status gave no answer"},
		{`{}`, adapter.LoginUnknown, "claude auth status gave no answer"},
	} {
		if l := ParseAuthStatus([]byte(c.in)); l.State != c.state || l.Detail != c.detail {
			t.Errorf("%s: %+v", c.in, l)
		}
	}
}

// CheckLogin runs claude with what a worker would get: the login set from the
// supervisor, no parent-session variables.
func TestCheckLogin(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "claude")
	os.WriteFile(bin, []byte(`#!/bin/sh
[ "$1 $2 $3" = "auth status --json" ] || exit 9
if [ -n "$CLAUDECODE" ]; then echo '{}'; exit 1; fi
if [ -n "$ANTHROPIC_API_KEY" ]; then echo '{"loggedIn": true, "authMethod": "api_key"}'; exit 0; fi
echo '{"loggedIn": false, "authMethod": "none"}'; exit 1
`), 0o755)
	a := &Adapter{Bin: bin}
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("ANTHROPIC_API_KEY", "")
	os.Unsetenv("ANTHROPIC_API_KEY")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	os.Unsetenv("ANTHROPIC_AUTH_TOKEN")
	t.Setenv("CLAUDE_CONFIG_DIR", "/x")
	l := a.CheckLogin()
	if l.State != adapter.LoginMissing || !strings.HasPrefix(l.Detail, "claude reports no login (login variables set: ") ||
		!strings.Contains(l.Detail, "CLAUDE_CONFIG_DIR") {
		t.Fatalf("%+v", l)
	}
	t.Setenv("ANTHROPIC_API_KEY", "sk-secret")
	if l := a.CheckLogin(); l.State != adapter.LoginOK || strings.Contains(l.Detail, "sk-secret") {
		t.Fatalf("%+v", l)
	}
	a.Bin = filepath.Join(t.TempDir(), "missing")
	if l := a.CheckLogin(); l.State != adapter.LoginUnknown || !strings.Contains(l.Detail, "claude auth status:") {
		t.Fatalf("%+v", l)
	}
}

func TestParseProbe(t *testing.T) {
	for in, want := range map[string]adapter.Login{
		`{"is_error":false,"result":"OK"}`: {State: adapter.LoginOK, Detail: "a test prompt got an answer"},
		`{"is_error":true,"result":"Not logged in · Please run /login"}`: {State: adapter.LoginMissing,
			Detail: "Not logged in · Please run /login"},
		`{"is_error":true,"result":"Invalid API key · Fix external API key\nmore"}`: {State: adapter.LoginMissing,
			Detail: "Invalid API key · Fix external API key"},
		`{"is_error":true,"result":"Overloaded"}`: {State: adapter.LoginUnknown, Detail: "test prompt failed: Overloaded"},
		"crash\n": {State: adapter.LoginUnknown, Detail: "test prompt: crash"},
	} {
		if got := ParseProbe([]byte(in)); got != want {
			t.Errorf("%s: got %+v", in, got)
		}
	}
}
