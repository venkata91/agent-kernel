package copilot

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/adapter/term"
)

var (
	_ adapter.LoginChecker        = (*Adapter)(nil)
	_ adapter.ContextLoginChecker = (*Adapter)(nil)
)

// probeModel is a model no Copilot offers. Copilot loads its model list from
// the Copilot API with the worker's login before it checks --model, so a test
// prompt naming this one meets the same login failure a worker would and
// otherwise stops at "Model ... is not available" with no model request
// (0 AI credits on 1.0.128-2).
const probeModel = "ak-login-probe"

var (
	// probeTimeout bounds a test prompt. Copilot retries a model list it
	// can't reach for over a minute, and that is no answer.
	probeTimeout = 30 * time.Second
	now          = time.Now
)

// How long a probe's answer stands for the same login. A refusal is never
// kept: it fails the lane, so a fix must count at the next launch.
const (
	okFor      = time.Hour
	unknownFor = 2 * time.Minute
)

// loginCache keeps the last probe's answer and the login it was for.
type loginCache struct {
	mu    sync.Mutex
	key   [32]byte
	login adapter.Login
	until time.Time
}

// What the kernel tells the user to fix, after what Copilot said.
const (
	loginFix = "give the token the Copilot Requests permission (a fine-grained token; classic ghp_ tokens don't work), " +
		"check that the account's Copilot plan includes Copilot CLI, or run copilot and /login"
	tokenFix = "set a valid fine-grained token with the Copilot Requests permission, or run copilot and /login"
	planFix  = "the account's Copilot plan or its organization's policy doesn't allow Copilot CLI; " +
		"fix the plan or policy, or run copilot and /login with another account"
)

// CheckLogin asks Copilot whether a worker launched now could use its login.
// It sends a test prompt for probeModel with the environment a worker would
// get, from a home seeded with the user's stored login as a pinned worker's
// is, so no MCP server, plugin or session of the user's is touched. It runs
// again when that environment or the stored login changes.
func (a *Adapter) CheckLogin() adapter.Login { return a.CheckLoginContext(context.Background()) }

// CheckLoginContext is CheckLogin, stopped when ctx ends. A stopped check is
// unknown and isn't kept.
func (a *Adapter) CheckLoginContext(ctx context.Context) adapter.Login {
	env := a.authEnv()
	_, login, set, err := a.userSeed()
	if err != nil {
		return adapter.Login{State: adapter.LoginUnknown, Detail: err.Error()}
	}
	b, _ := json.Marshal([]any{env, login, set})
	key := sha256.Sum256(b)
	c := &a.login
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.key == key && now().Before(c.until) {
		return c.login
	}
	l := a.probe(ctx, env)
	if ctx.Err() != nil {
		return adapter.Login{State: adapter.LoginUnknown, Detail: "login check stopped: " + ctx.Err().Error()}
	}
	c.key, c.login, c.until = key, l, time.Time{}
	switch l.State {
	case adapter.LoginOK:
		c.until = now().Add(okFor)
	case adapter.LoginUnknown:
		c.until = now().Add(unknownFor)
	case adapter.LoginMissing:
		l.Detail += " (" + loginSource(env, len(login) > 0) + ")"
		c.login = l
	}
	return l
}

func (a *Adapter) probe(ctx context.Context, env []string) adapter.Login {
	parent := os.TempDir()
	if a.Home != "" {
		parent = filepath.Join(a.Home, "worker-home")
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return adapter.Login{State: adapter.LoginUnknown, Detail: err.Error()}
		}
	}
	dir, err := os.MkdirTemp(parent, "copilot-login-")
	if err != nil {
		return adapter.Login{State: adapter.LoginUnknown, Detail: err.Error()}
	}
	defer os.RemoveAll(dir)
	if err := a.seedHome(dir); err != nil {
		return adapter.Login{State: adapter.LoginUnknown, Detail: "login check home: " + err.Error()}
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	cmd := term.Bounded(ctx, a.bin(), "--no-auto-update", "--no-ask-user", "--disable-builtin-mcps",
		"--model", probeModel, "-p", "Reply with exactly: OK")
	cmd.Dir = dir
	cmd.Env = append(slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "COPILOT_HOME=") }),
		"COPILOT_HOME="+dir)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return adapter.Login{State: adapter.LoginUnknown, Detail: fmt.Sprintf("no answer within %s", probeTimeout)}
	}
	return ParseProbe(out, err == nil)
}

// ParseProbe reads what a test prompt for probeModel printed; exited is
// whether copilot exited 0. The strings are Copilot 1.0.123-2's and
// 1.0.128-2's.
func ParseProbe(out []byte, exited bool) adapter.Login {
	s := string(out)
	has := func(m string) bool { return strings.Contains(s, m) }
	missing := func(d string) adapter.Login { return adapter.Login{State: adapter.LoginMissing, Detail: d} }
	switch {
	case has(`Model "` + probeModel + `" is not available`):
		return adapter.Login{State: adapter.LoginOK, Detail: "copilot loaded its models with this login"}
	case has("does not have Copilot Requests"):
		return missing("Copilot says the token lacks the Copilot Requests permission; " + tokenFix)
	}
	for _, m := range []string{"not licensed to use Copilot", "not authorized to use this Copilot feature",
		"Access denied by policy settings", "trials have been temporarily paused", "Copilot Pro trial paused"} {
		if has(m) {
			return missing("Copilot says " + strconv.Quote(m) + "; " + planFix)
		}
	}
	switch {
	case has("Error: Authentication failed"), has("Your GitHub token may be invalid"):
		// Copilot's model list didn't load with the login.
		return missing(`Copilot rejected the login when it loaded its models ("Error: Authentication failed"); ` + loginFix)
	case has("Error: No authentication information found."):
		return missing("copilot found no login; run copilot and /login, or set COPILOT_GITHUB_TOKEN to a fine-grained token " +
			"with the Copilot Requests permission")
	case has("Classic Personal Access Tokens (ghp_) are not supported"):
		return missing("Copilot doesn't take classic ghp_ tokens; " + tokenFix)
	case has("could not be validated") && (has("Bad credentials") || has("(401)")):
		return missing(`GitHub rejected the token ("Bad credentials"); ` + tokenFix)
	case exited:
		// A build that runs the prompt despite the model got an answer.
		return adapter.Login{State: adapter.LoginOK, Detail: "a test prompt got an answer"}
	}
	first := "no output"
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			first = clip(line, 200)
			break
		}
	}
	return adapter.Login{State: adapter.LoginUnknown, Detail: "test prompt failed: " + first}
}

// loginSource names where a worker's copilot takes its login from. Copilot
// 1.0.128 uses a stored login ahead of a token in env.
func loginSource(env []string, stored bool) string {
	for _, k := range []string{"COPILOT_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN"} {
		if adapter.Getenv(env, k) != "" {
			if stored {
				return "login from copilot's stored login, then " + k
			}
			return "login from " + k
		}
	}
	return "no COPILOT_GITHUB_TOKEN, GH_TOKEN or GITHUB_TOKEN, so copilot's stored login or gh's"
}

// authEnv is what a worker would see: the supervisor's environment minus what
// the launch script drops, plus the login set and the updater off.
func (a *Adapter) authEnv() []string {
	pats := a.patterns()
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if !term.Matches(k, pats) && !term.Dropped(k) {
			env = append(env, kv)
		}
	}
	return append(append(env, "COPILOT_ALLOW_ALL=true", "COPILOT_AUTO_UPDATE=false"), a.loginEnv()...)
}

// clip cuts s to at most n bytes on a rune boundary.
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
