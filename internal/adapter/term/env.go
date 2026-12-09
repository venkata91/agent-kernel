package term

import (
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/venkata91/agent-kernel/internal/gitenv"
)

// ParentSessionVars mark the Claude Code or Copilot CLI session the kernel was
// started from, if any. A worker that inherits CLAUDE_CODE_CHILD_SESSION has
// transcript saving turned off, so a later --resume finds no conversation; a
// claude that any other harness's worker runs would think itself that
// session's child. Copilot CLI 1.0.123-2 sets the COPILOT_ ones for its MCP
// servers, which is how a captain in Copilot starts the supervisor.
var ParentSessionVars = []string{"CLAUDECODE", "CLAUDE_CODE_CHILD_SESSION", "CLAUDE_CODE_SESSION_ID", "CLAUDE_PID",
	"CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_EXECPATH", "CLAUDE_CODE_SESSION_ATTENDED", "CLAUDE_CODE_CHILD_NOTES_DIR",
	"CLAUDE_CODE_MESSAGING_SOCKET", "CLAUDE_CODE_MESSAGING_TOKEN",
	"COPILOT_AGENT_SESSION_ID", "COPILOT_SESSION_CWD", "COPILOT_LOADER_PID", "COPILOT_CLI_PATH",
	"COPILOT_CLI_BINARY_VERSION", "COPILOT_CLI_RESOLVED_DIST_DIR"}

// MultiplexerVars would point a worker's own tmux or hc calls at the kernel's
// sessions, or at the captain's if the kernel was started inside one.
var MultiplexerVars = []string{"TMUX", "TMUX_PANE", "HC_SESSION", "HC_SOCKET", "HC_TERMINAL_ID", "HC_TERMINAL_SOCKET", "HC_SCOPE"}

// Dropped reports whether a launch script's DropLine unsets k. AK_PASS_ENV
// cannot put it back.
func Dropped(k string) bool {
	return slices.Contains(ParentSessionVars, k) || slices.Contains(MultiplexerVars, k) || slices.Contains(gitenv.RepoVars(), k)
}

// DropLine is the launch script line that unsets every Dropped variable.
func DropLine() string {
	return "unset " + strings.Join(ParentSessionVars, " ") + " " + strings.Join(MultiplexerVars, " ") + " " +
		strings.Join(gitenv.RepoVars(), " ")
}

var (
	envName    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	envPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\*?$`)
)

// Patterns is base plus the names in extra (comma or space separated, as in
// AK_PASS_ENV). A trailing * matches a prefix. It returns the entries it
// ignored.
func Patterns(base []string, extra string) (patterns, bad []string) {
	patterns = append(patterns, base...)
	for _, p := range strings.FieldsFunc(extra, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\t' }) {
		if !envPattern.MatchString(p) {
			bad = append(bad, p)
			continue
		}
		patterns = append(patterns, p)
	}
	return patterns, bad
}

// Matches reports whether patterns name the variable name.
func Matches(name string, patterns []string) bool {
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
// name, except Dropped ones.
func PassEnv(environ, patterns []string) []string {
	var out []string
	for _, kv := range environ {
		k, _, ok := strings.Cut(kv, "=")
		if ok && envName.MatchString(k) && Matches(k, patterns) && !Dropped(k) {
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
