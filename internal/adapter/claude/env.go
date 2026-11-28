package claude

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/venkata91/agent-kernel/internal/proc"
)

// DefaultPassEnv names the variables Claude Code takes its login and API
// route from. A trailing * matches a prefix. Workers get these from the
// supervisor's environment and from nowhere else.
var DefaultPassEnv = []string{
	"ANTHROPIC_*",       // API key, auth token, base URL, model and header overrides
	"CLAUDE_CODE_USE_*", // Bedrock, Vertex, Foundry
	"CLAUDE_CODE_SKIP_*",
	"CLAUDE_CODE_OAUTH_TOKEN",
	"CLAUDE_CODE_API_KEY_HELPER_TTL_MS",
	"CLAUDE_CONFIG_DIR", // where an OAuth login lives; Trust writes there too
	"AWS_*", "GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_CLOUD_PROJECT", "CLOUD_ML_REGION", "VERTEX_REGION_*",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy", "NODE_EXTRA_CA_CERTS",
}

var (
	envName    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	envPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\*?$`)
)

// PassPatterns is DefaultPassEnv plus the names in extra (comma or space
// separated, as in AK_PASS_ENV). It returns the entries it ignored.
func PassPatterns(extra string) (patterns, bad []string) {
	patterns = append(patterns, DefaultPassEnv...)
	for _, p := range strings.FieldsFunc(extra, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\t' }) {
		if !envPattern.MatchString(p) {
			bad = append(bad, p)
			continue
		}
		patterns = append(patterns, p)
	}
	return patterns, bad
}

func matches(name string, patterns []string) bool {
	for _, p := range patterns {
		if pre, ok := strings.CutSuffix(p, "*"); ok {
			if strings.HasPrefix(name, pre) {
				return true
			}
		} else if name == p {
			return true
		}
	}
	return false
}

// PassEnv picks the entries of environ ("K=V") that patterns name, sorted by
// name, except those the launch script drops.
func PassEnv(environ, patterns []string) []string {
	var out []string
	for _, kv := range environ {
		k, _, ok := strings.Cut(kv, "=")
		if ok && envName.MatchString(k) && matches(k, patterns) && !dropped(k) {
			out = append(out, kv)
		}
	}
	sort.Strings(out)
	return out
}

// Names returns the names of "K=V" entries, for logs that must not show
// values.
func Names(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		out = append(out, k)
	}
	return out
}

func (a *Adapter) patterns() []string {
	if a.Pass != nil {
		return a.Pass
	}
	return DefaultPassEnv
}

// loginEnv is what this supervisor passes to its workers.
func (a *Adapter) loginEnv() []string { return PassEnv(os.Environ(), a.patterns()) }

// LoginEnvNames lists the variables workers get, without values.
func (a *Adapter) LoginEnvNames() []string { return Names(a.loginEnv()) }

// unsetScript removes inherited variables that patterns name. A session
// server keeps the environment of whoever started it, which may be an older
// supervisor's or a shell's.
func unsetScript(patterns []string) string {
	return fmt.Sprintf(`for v in $(compgen -e); do case $v in %s) unset "$v" ;; esac; done`, strings.Join(patterns, "|"))
}

// exportScript is the shell text the launch script sources from the env
// pipe.
func exportScript(env []string) []byte {
	var b strings.Builder
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		fmt.Fprintf(&b, "export %s=%s\n", k, shq(v))
	}
	return []byte(b.String())
}

const envPipe = "env.pipe"

// sendEnv writes data to the FIFO at path once a reader opens it, so the
// values pass through the kernel's pipe buffer and never reach disk. It gives
// up when the reader's process is gone or timeout passes.
func sendEnv(path string, data []byte, pid int, timeout time.Duration) error {
	start := proc.StartTime(pid)
	deadline := time.Now().Add(timeout)
	for {
		f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			_, werr := f.Write(data)
			if cerr := f.Close(); werr == nil {
				werr = cerr
			}
			return werr
		}
		if !errors.Is(err, syscall.ENXIO) { // ENXIO: no reader yet
			return err
		}
		if !proc.Alive(pid, start) {
			return errors.New("the session exited before it read its environment")
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the session did not read its environment within %s", timeout)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
