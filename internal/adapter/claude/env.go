package claude

import (
	"os"

	"github.com/venkata91/agent-kernel/internal/adapter/term"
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
	"WRITE_LIKE_ME_RULES",
}

// PassPatterns is DefaultPassEnv plus the names in extra (comma or space
// separated, as in AK_PASS_ENV). It returns the entries it ignored.
func PassPatterns(extra string) (patterns, bad []string) { return term.Patterns(DefaultPassEnv, extra) }

// PassEnv picks the entries of environ ("K=V") that patterns name, sorted by
// name, except those the launch script drops.
func PassEnv(environ, patterns []string) []string { return term.PassEnv(environ, patterns) }

// Names returns the names of "K=V" entries, for logs that must not show
// values.
func Names(env []string) []string { return term.Names(env) }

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
