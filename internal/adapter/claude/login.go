package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/adapter/term"
)

// LoginFailure reports whether a hook payload says the harness cannot
// authenticate, with a reason for the captain. Claude Code 2.1 sends
// StopFailure with error "authentication_failed" and the line it showed, for
// example "Not logged in · Please run /login", one of accountErrors, or
// model_not_found.
func LoginFailure(event string, payload []byte) (string, bool) {
	if event != "StopFailure" {
		return "", false
	}
	var p struct {
		Error   string `json:"error"`
		Message string `json:"last_assistant_message"`
	}
	json.Unmarshal(payload, &p)
	account, model := accountErrors[p.Error], p.Error == "model_not_found"
	if !account && !model && p.Error != "authentication_failed" {
		if !loginText(p.Message) {
			return "", false
		}
		// Without the harness's own error code, the message may not be its
		// text, so only the error it names reaches the reason.
		return "worker not logged in: the StopFailure hook said " + strconv.Quote(loginError(p.Message)), true
	}
	lead := "worker not logged in"
	switch {
	case account:
		lead = adapter.AccountUnusable
	case model:
		// The kernel never passes --model, so the user's or project's
		// settings or the ANTHROPIC_* variables chose it.
		lead = adapter.ModelUnavailable
	}
	// The worker can send this hook itself, so its message stays quoted.
	detail := strings.TrimSpace(firstLine(p.Message))
	if detail == "" {
		return lead + ": " + p.Error, true
	}
	return lead + ": the StopFailure hook said " + strconv.Quote(clip(detail, 200)), true
}

// accountErrors are the other StopFailure errors Claude Code 2.1.332, 2.1.349 and 2.1.351 stop on
// as auth, billing or verification failures, so a nudge would meet them
// again. It marks
// cloud_credential_error transient and tells the user to resend, so that one
// is left to the nudges.
var accountErrors = map[string]bool{"oauth_org_not_allowed": true, "account_on_hold": true,
	"billing_error": true, "verification_required": true}

var loginMarks = []string{"Not logged in", "Invalid API key", "Please run /login", "OAuth token has expired"}

func loginText(s string) bool {
	return slices.ContainsFunc(loginMarks, func(m string) bool { return strings.Contains(s, m) })
}

// screenEdge is what Claude Code draws around a line's text: indents, the
// no-break space after ⎿ and ❯, and box edges.
const screenEdge = " \t\u00a0⎿❯>│"

// rejectedKeyLine is the whole line Claude Code 2.1.335 to 2.1.351 shows under
// ⎿ when the API rejects its key. It has no "/login" hint.
const rejectedKeyLine = "Invalid API key · Fix external API key"

// loginLine is loginText for a screen line, which may be the worker's own
// words or a tool's output ("Not logged in to registry · run npm login"),
// drawn under ⎿ like the harness's own errors. So only the harness's forms
// count: a line ending in its "run /login" hint, or rejectedKeyLine.
func loginLine(line string) bool {
	t := strings.Trim(line, screenEdge)
	if strings.HasSuffix(t, "· Please run /login") || strings.HasSuffix(t, "· run /login") || t == rejectedKeyLine {
		return true
	}
	return strings.HasSuffix(t, "run /login") &&
		slices.ContainsFunc(loginMarks, func(m string) bool { return strings.HasPrefix(t, m) })
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(s, "\n")
	return l
}

// clip cuts s to at most n bytes on a rune boundary, so a reason stays valid
// UTF-8.
func clip(s string, n int) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "..."
}

// CheckLogin asks `claude auth status` whether a worker started from this
// supervisor's environment would be logged in. A key the API rejects still
// counts as logged in here; the StopFailure hook catches that at run time.
func (a *Adapter) CheckLogin() adapter.Login { return a.checkLogin(a.authEnv()) }

func (a *Adapter) checkLogin(env []string) adapter.Login {
	ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
	defer cancel()
	return a.checkLoginContext(ctx, env)
}

func (a *Adapter) checkLoginContext(ctx context.Context, env []string) adapter.Login {
	cmd := term.Bounded(ctx, a.bin(), "auth", "status", "--json")
	cmd.Env = env
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	l := ParseAuthStatus(out.Bytes())
	if l.State == adapter.LoginUnknown && err != nil {
		l.Detail = fmt.Sprintf("claude auth status: %v", err)
	}
	if l.State == adapter.LoginOK && a.keyUnanswered(cmd.Env) {
		l = adapter.Login{State: adapter.LoginMissing, Detail: a.keyPromptDetail()}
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

func (a *Adapter) keyPromptDetail() string {
	return "Claude Code has no answer on record for the ANTHROPIC_API_KEY workers get, so a worker would stop at " +
		`"Do you want to use this API key?". Run ` + filepath.Base(a.bin()) + " once in a shell with the same environment and answer it"
}

// Launcher is the maigent launcher: it sets ANTHROPIC_API_KEY to its proxy key,
// MAIGENT_API_KEY or else the one in its key file, which it mints if missing.
const Launcher = "maigent-claude"

// minted stands for a key a launcher will create, which has no answer yet.
const minted = "\x00minted"

// workerKey returns the ANTHROPIC_API_KEY a worker's Claude Code will see in
// env, and false if a launcher sets it out of view.
func (a *Adapter) workerKey(env []string) (string, bool) {
	get := func(k string) string {
		var v string
		for _, kv := range env {
			if x, ok := strings.CutPrefix(kv, k+"="); ok {
				v = x
			}
		}
		return v
	}
	switch filepath.Base(a.bin()) {
	case "claude":
		return get("ANTHROPIC_API_KEY"), true
	case Launcher:
		if k := get("MAIGENT_API_KEY"); k != "" {
			return k, true
		}
		dir := filepath.Join(get("HOME"), ".config")
		if x := get("XDG_CONFIG_HOME"); filepath.IsAbs(x) {
			dir = x
		}
		b, err := os.ReadFile(filepath.Join(dir, "maigent", "api-key"))
		if err != nil && !os.IsNotExist(err) {
			return "", false
		}
		if len(b) == 0 {
			return minted, true
		}
		return strings.TrimRight(string(b), "\n"), true // the launcher reads it with $(cat)
	}
	return "", false
}

func (a *Adapter) keyUnanswered(env []string) bool {
	key, ok := a.workerKey(env)
	if !ok || key == "" {
		return false
	}
	p, err := a.Profile(env)
	if err != nil {
		return false
	}
	b, err := os.ReadFile(p.TrustStore)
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
		return "worker not logged in: " + a.keyPromptDetail(), true
	}
	for _, line := range strings.Split(screen, "\n") {
		if loginLine(line) {
			return "worker not logged in: the screen says " + strconv.Quote(loginError(line)), true
		}
	}
	return "", false
}

// StallScreen recognizes the error Claude Code 2.1 shows when a Bedrock, Vertex
// or Foundry worker's credentials don't load: "API Error: Could not load AWS
// credentials · <why>. Check or refresh your AWS credentials and try again."
// The line starts with a message bullet, ∷ in 2.1.349 and 2.1.351, ● in 2.1.335, from
// a set of such glyphs Claude Code picks among. Claude Code marks that
// error transient, so the worker is nudged, not failed. A worker can print or
// read that line, so it counts only after a StopFailure hook with
// cloud_credential_error.
func (a *Adapter) StallScreen(screen, stopError string) (string, bool) {
	if stopError != cloudCredentialError {
		return "", false
	}
	for _, line := range strings.Split(screen, "\n") {
		t := strings.Trim(line, screenEdge)
		if r, n := utf8.DecodeRuneInString(t); unicode.IsSymbol(r) {
			t = strings.TrimLeft(t[n:], screenEdge)
		}
		for _, p := range cloudProviders {
			if strings.HasPrefix(t, "API Error: Could not load "+p+" credentials · ") {
				return adapter.CredentialsNotLoaded + ": the screen says " + strconv.Quote("Could not load "+p+" credentials"), true
			}
		}
	}
	return "", false
}

var cloudProviders = []string{"AWS", "Google Cloud", "Azure"}

// cloudCredentialError is the StopFailure error Claude Code 2.1.332, 2.1.349 and 2.1.351 give with
// "Could not load <provider> credentials".
const cloudCredentialError = "cloud_credential_error"

// StopError is the error code of a StopFailure hook, for the idle check. A
// worker can send the hook itself, so only a short code is kept.
func StopError(event string, payload []byte) string {
	if event != "StopFailure" {
		return ""
	}
	var p struct {
		Error string `json:"error"`
	}
	json.Unmarshal(payload, &p)
	if len(p.Error) > 40 || strings.Trim(p.Error, "abcdefghijklmnopqrstuvwxyz_") != "" {
		return ""
	}
	return p.Error
}

// loginErrors are what LoginScreen names, most specific first.
var loginErrors = []string{"Invalid API key", "OAuth token has expired", "Token expired", "Not logged in", "run /login"}

// loginError names the error a login line shows with the kernel's own words:
// the rest of the line may be text the worker printed or read.
func loginError(line string) string {
	for _, e := range loginErrors {
		if strings.Contains(line, e) {
			return e
		}
	}
	return "run /login"
}

// authEnv is what a worker would see: the supervisor's environment minus
// variables the launch script drops, plus the login set and the updater off.
func (a *Adapter) authEnv() []string {
	pats := a.patterns()
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if !term.Matches(k, pats) && !term.Dropped(k) {
			env = append(env, kv)
		}
	}
	return append(append(env, "DISABLE_AUTOUPDATER=1"), a.loginEnv()...)
}

// ParseAuthStatus reads `claude auth status --json`, keeping only fields that
// hold no secrets.
func ParseAuthStatus(b []byte) adapter.Login {
	var s struct {
		LoggedIn    *bool  `json:"loggedIn"`
		AuthMethod  string `json:"authMethod"`
		APIProvider string `json:"apiProvider"`
	}
	if json.Unmarshal(jsonPart(b), &s) != nil || s.LoggedIn == nil {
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
	cmd := term.Bounded(ctx, a.bin(), "-p", "--output-format", "json", "--strict-mcp-config",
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
	if json.Unmarshal(jsonPart(b), &r) != nil || r.IsError == nil {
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

// jsonPart skips lines a launcher prints before Claude Code's JSON.
func jsonPart(b []byte) []byte {
	for i := 0; i < len(b); {
		if b[i] == '{' {
			return b[i:]
		}
		j := bytes.IndexByte(b[i:], '\n')
		if j < 0 {
			break
		}
		i += j + 1
	}
	return b
}
