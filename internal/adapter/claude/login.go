package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter"
)

// LoginFailure reports whether a hook payload says the harness cannot
// authenticate, with a reason for the captain. Claude Code 2.1 sends
// StopFailure with error "authentication_failed" and the line it showed, for
// example "Not logged in · Please run /login".
func LoginFailure(event string, payload []byte) (string, bool) {
	if event != "StopFailure" {
		return "", false
	}
	var p struct {
		Error   string `json:"error"`
		Message string `json:"last_assistant_message"`
	}
	json.Unmarshal(payload, &p)
	if p.Error != "authentication_failed" && !loginText(p.Message) {
		return "", false
	}
	detail := strings.TrimSpace(firstLine(p.Message))
	if detail == "" {
		detail = p.Error
	}
	return "worker not logged in: " + clip(detail, 200), true
}

func loginText(s string) bool {
	for _, m := range []string{"Not logged in", "Invalid API key", "Please run /login", "OAuth token has expired"} {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(s, "\n")
	return l
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// CheckLogin asks `claude auth status` whether a worker started from this
// supervisor's environment would be logged in. A key the API rejects still
// counts as logged in here; the StopFailure hook catches that at run time.
func (a *Adapter) CheckLogin() adapter.Login {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, a.bin(), "auth", "status", "--json")
	cmd.Env = a.authEnv()
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	l := ParseAuthStatus(out.Bytes())
	if l.State == adapter.LoginUnknown && err != nil {
		l.Detail = fmt.Sprintf("claude auth status: %v", err)
	}
	if l.State == adapter.LoginMissing {
		if names := a.LoginEnvNames(); len(names) > 0 {
			l.Detail += fmt.Sprintf(" (the supervisor has %s)", strings.Join(names, " "))
		} else {
			l.Detail += " (the supervisor has no ANTHROPIC_* or provider variables and claude has no stored login)"
		}
	}
	return l
}

// authEnv is what a worker would see: the supervisor's environment minus
// variables the launch script drops, plus the login set.
func (a *Adapter) authEnv() []string {
	pats := a.patterns()
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if !matches(k, pats) && !matches(k, parentSessionVars) && !matches(k, multiplexerVars) {
			env = append(env, kv)
		}
	}
	return append(env, a.loginEnv()...)
}

// ParseAuthStatus reads `claude auth status --json`, keeping only fields that
// hold no secrets.
func ParseAuthStatus(b []byte) adapter.Login {
	var s struct {
		LoggedIn    *bool  `json:"loggedIn"`
		AuthMethod  string `json:"authMethod"`
		APIProvider string `json:"apiProvider"`
	}
	if json.Unmarshal(b, &s) != nil || s.LoggedIn == nil {
		return adapter.Login{State: adapter.LoginUnknown, Detail: "claude auth status gave no answer"}
	}
	if !*s.LoggedIn {
		return adapter.Login{State: adapter.LoginMissing, Detail: "claude reports no login"}
	}
	d := "logged in"
	if s.AuthMethod != "" {
		d += " via " + s.AuthMethod
	}
	if s.APIProvider != "" {
		d += " (" + s.APIProvider + ")"
	}
	return adapter.Login{State: adapter.LoginOK, Detail: d}
}
