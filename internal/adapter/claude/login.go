package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"slices"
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
	if l.State == adapter.LoginOK && keyUnanswered(cmd.Env) {
		l = adapter.Login{State: adapter.LoginMissing, Detail: keyPromptDetail}
	}
	if l.State == adapter.LoginMissing {
		if names := a.LoginEnvNames(); len(names) > 0 {
			l.Detail += fmt.Sprintf(" (login variables set: %s)", strings.Join(names, " "))
		} else {
			l.Detail += " (no ANTHROPIC_* or provider variables set, and no stored claude login)"
		}
	}
	return l
}

// An interactive Claude Code asks once whether to use an ANTHROPIC_API_KEY it
// has no answer for, and a worker can't answer. The answer is kept in
// customApiKeyResponses under the key's last 20 characters.
const keyPrompt = "Detected a custom API key in your environment"

const keyPromptDetail = "Claude Code has no answer on record for this ANTHROPIC_API_KEY, so a worker would stop at " +
	`"Do you want to use this API key?". Run claude once in a shell with this key and answer it`

func keyUnanswered(env []string) bool {
	var key string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "ANTHROPIC_API_KEY="); ok {
			key = v
		}
	}
	if key == "" {
		return false
	}
	path, err := StorePath()
	if err != nil {
		return false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return os.IsNotExist(err)
	}
	var c struct {
		R struct{ Approved, Rejected []string } `json:"customApiKeyResponses"`
	}
	json.Unmarshal(b, &c)
	tail := key[max(0, len(key)-20):]
	return !slices.Contains(c.R.Approved, tail) && !slices.Contains(c.R.Rejected, tail)
}

// LoginScreen recognizes a worker stuck at a login prompt before any hook.
func (a *Adapter) LoginScreen(screen string) (string, bool) {
	if strings.Contains(screen, keyPrompt) {
		return "worker not logged in: " + keyPromptDetail, true
	}
	for _, line := range strings.Split(screen, "\n") {
		if loginText(line) {
			return "worker not logged in: " + clip(strings.TrimSpace(line), 200), true
		}
	}
	return "", false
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

// ProbeLogin sends one tiny prompt with the environment a worker would get,
// which also catches a key or token the API rejects. It costs one model call.
func (a *Adapter) ProbeLogin(timeout time.Duration) adapter.Login {
	dir, err := os.MkdirTemp("", "ak-login-probe-")
	if err != nil {
		return adapter.Login{State: adapter.LoginUnknown, Detail: err.Error()}
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, a.bin(), "-p", "--output-format", "json", "--strict-mcp-config",
		"--mcp-config", `{"mcpServers":{}}`, "--", "Reply with exactly: OK")
	cmd.Dir, cmd.Env = dir, a.authEnv()
	out, _ := cmd.Output()
	if ctx.Err() != nil {
		return adapter.Login{State: adapter.LoginUnknown, Detail: fmt.Sprintf("no answer within %s", timeout)}
	}
	return ParseProbe(out)
}

// ParseProbe reads the JSON result of `claude -p --output-format json`.
func ParseProbe(b []byte) adapter.Login {
	var r struct {
		IsError *bool  `json:"is_error"`
		Result  string `json:"result"`
	}
	if json.Unmarshal(b, &r) != nil || r.IsError == nil {
		return adapter.Login{State: adapter.LoginUnknown, Detail: "test prompt: " + clip(strings.TrimSpace(string(b)), 200)}
	}
	msg := clip(strings.TrimSpace(firstLine(r.Result)), 200)
	switch {
	case !*r.IsError:
		return adapter.Login{State: adapter.LoginOK, Detail: "a test prompt got an answer"}
	case loginText(r.Result):
		return adapter.Login{State: adapter.LoginMissing, Detail: msg}
	}
	return adapter.Login{State: adapter.LoginUnknown, Detail: "test prompt failed: " + msg}
}
