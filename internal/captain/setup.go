package captain

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/supervisor"
)

// Harness is what setup checks need from the worker harness's adapter.
type Harness interface {
	Name() string
	Version() (string, error)
	Verified(v string) bool
	adapter.LoginChecker
}

// Setup checks that this machine can run lanes: the binaries, the kernel
// home, the harness and, most of all, whether a worker would be logged in.
type Setup struct {
	Home    string
	Bin     string // this ak binary
	Harness Harness
	// HarnessBin is what AK_CLAUDE names, empty for the default. Launcher is
	// a launcher that may log workers in, suggested when it is on PATH and
	// HarnessBin is empty.
	HarnessBin, Launcher string
	// AllowUnverified is AK_ALLOW_UNVERIFIED=1 here, which a supervisor
	// started from this environment inherits. A running supervisor's own
	// recorded setting takes its place.
	AllowUnverified bool
	// Probe sends the harness one test prompt; nil skips the live check.
	Probe func() adapter.Login
	// Tools are other binaries lanes need, by what they are for.
	Tools []Tool
	// Launched says how the plugin's launcher found or built this binary
	// (its AK_LAUNCHER), empty when something else started it.
	Launched string
	// LaunchWarn is a launcher problem as "detail|fix" (its AK_LAUNCH_WARN).
	LaunchWarn string
	// LaunchBuild is the status file of a build the launcher started in the
	// background for the next session (its AK_LAUNCH_BUILD).
	LaunchBuild string
	// GHAuth checks the GitHub CLI's login; nil skips the check.
	GHAuth func() error
	// GH is the gh binary; a submit uses it to check a repo's account can
	// push. "" skips that check.
	GH string
	// VerifiedVersions names the verified harness versions in the fix.
	VerifiedVersions []string
	// Config is an environment setting a supervisor started from here would
	// exit on, such as a bad AK_MAX_LIVE.
	Config error
	// Pinned reports whether a skills pack is pinned, so new workers load it
	// in a config dir of their own. nil means none is.
	Pinned func() bool
}

// Tool is a binary lanes need. Scope is a Check scope.
type Tool struct{ Name, Bin, Fix, Scope string }

// Check statuses.
const (
	Pass = "ok"
	Warn = "warn"
	Fail = "FAIL"
)

type Check struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
	// Scope says which submits the check matters to: ScopeAll, ScopePR (dev
	// lanes delivered as a PR, and reports on a PR) or ScopeInfo (none).
	Scope string `json:"-"`
}

const (
	ScopeAll  = ""
	ScopePR   = "pr"
	ScopeInfo = "info"
)

// skillsLoginCheck is the check of the login a lane with the skills pack uses.
const skillsLoginCheck = "worker login (skills)"

const skillsLoginFix = "a lane with the skills pack runs Claude Code in a config dir of its own, which a login stored " +
	"by `claude /login` doesn't reach. Give workers a login in variables instead: CLAUDE_CODE_OAUTH_TOKEN from " +
	"`claude setup-token`, ANTHROPIC_API_KEY, the ANTHROPIC_BASE_URL/ANTHROPIC_AUTH_TOKEN your proxy uses, " +
	"a cloud provider's CLAUDE_CODE_USE_* variables, or a launcher that sets one (AK_CLAUDE=maigent-claude). " +
	"Or unpin the skills pack (`ak skills unpin`, or pin_skills with unpin from chat), so new lanes launch with no pack and your stored login. " +
	"See docs/skills.md."

const loginFix = "give the front end (or the shell that runs `ak supervise`) a Claude login: run `claude /login`, " +
	"or export ANTHROPIC_API_KEY, or the ANTHROPIC_BASE_URL/ANTHROPIC_AUTH_TOKEN your proxy uses, " +
	"or start workers through a launcher that logs in (AK_CLAUDE=maigent-claude). " +
	"Variables outside the Claude set (a proxy port, say) need AK_PASS_ENV."

// Run returns every check, in a fixed order. live also sends one test prompt.
func (s *Setup) Run(live bool) []Check { return s.run(live, true, true) }

// run skips gh's login check, which can take seconds, unless pr, and the
// skills login check, which can take as long, unless pack.
func (s *Setup) run(live, pr, pack bool) []Check {
	var cs []Check
	add := func(name, status, detail, fix string) { cs = append(cs, Check{name, status, detail, fix, ScopeAll}) }
	info := func(name, status, detail, fix string) { cs = append(cs, Check{name, status, detail, fix, ScopeInfo}) }

	// The supervisor and workers run this binary by its absolute path, so
	// PATH matters only to an MCP registration that names plain `ak`.
	onPath, err := exec.LookPath("ak")
	var built string
	if s.LaunchBuild != "" {
		b, _ := os.ReadFile(s.LaunchBuild)
		built = strings.TrimSpace(string(b))
	}
	switch self, _ := filepath.EvalSymlinks(s.Bin); {
	case built == "ok":
		how, _, _ := strings.Cut(s.Launched, ";")
		if how == "" {
			how = "an older build"
		}
		info("ak", Pass, s.Bin+" ("+how+". A new build from the plugin's source is ready for the next session)", "")
	case strings.HasPrefix(built, "failed"):
		info("ak", Warn, fmt.Sprintf("%s: the background build of ak for the next session failed (%s), so sessions keep running this one", s.Bin, built),
			"read "+filepath.Join(filepath.Dir(s.LaunchBuild), "build.log")+". An old Go (go.mod needs 1.26) or no network are the usual causes. "+
				"If a newer Go is installed elsewhere, set AK_GO to it in the environment that starts the assistant. Then restart the session to retry")
	case s.LaunchWarn != "":
		detail, fix, _ := strings.Cut(s.LaunchWarn, "|")
		info("ak", Warn, s.Bin+": "+detail, fix)
	case s.Launched != "":
		info("ak", Pass, s.Bin+" ("+s.Launched+")", "")
	case err != nil:
		info("ak", Warn, s.Bin+"; no ak on PATH",
			"the agent-kernel plugin finds or builds ak itself; an MCP server registered by hand as `ak mcp-captain` needs this binary on PATH "+
				"(cp "+devlane.ShellQuote(s.Bin)+" ~/.local/bin/ak), or register it with its absolute path")
	case resolve(onPath) != self:
		info("ak", Warn, fmt.Sprintf("%s, but PATH's ak is %s", s.Bin, onPath), "make PATH's ak the same build, or register the absolute path")
	default:
		info("ak", Pass, s.Bin, "")
	}

	switch fi, err := os.Stat(s.Home); {
	case os.IsNotExist(err):
		add("home", Pass, s.Home+" (created on first use)", "")
	case err != nil:
		add("home", Fail, err.Error(), "set AK_HOME to a writable directory")
	case !fi.IsDir():
		add("home", Fail, s.Home+" is not a directory", "set AK_HOME to a writable directory")
	default:
		add("home", Pass, s.Home, "")
	}
	if s.Config != nil {
		add("config", Fail, s.Config.Error(), "fix it where you start the assistant, then restart the assistant")
	}

	for _, t := range s.Tools {
		if p, err := exec.LookPath(t.Bin); err != nil {
			cs = append(cs, Check{t.Name, Fail, t.Bin + " not found", t.Fix, t.Scope})
		} else {
			cs = append(cs, Check{t.Name, Pass, p, "", t.Scope})
			if t.Name == "gh" && s.GHAuth != nil && pr {
				// A warning: gh's own check can fail for reasons that
				// leave pushing and PRs working (one bad host entry, no network).
				if err := s.GHAuth(); err != nil {
					cs = append(cs, Check{"gh login", Warn, err.Error(),
						"run `gh auth login` (or export GH_TOKEN); pr lanes open their PR with gh, and reports on a PR read it with gh. push and local lanes and other reports don't need it", ScopePR})
				} else {
					cs = append(cs, Check{"gh login", Pass, "logged in", "", ScopePR})
				}
			}
		}
	}

	harnessOK := false
	allow, decided, supVer := s.unverifiedPolicy()
	switch v, err := s.Harness.Version(); {
	case err != nil:
		add(s.Harness.Name(), Fail, err.Error(), "install it, or point AK_CLAUDE at it")
	case !s.Harness.Verified(v) && allow:
		harnessOK = true
		// Info: the user opted in, so a submit need not repeat it.
		info(s.Harness.Name(), Warn, v+" is outside the verified range. "+decided+" allows unverified versions, so workers run it"+sawVersion(supVer, v), "")
	case !s.Harness.Verified(v):
		harnessOK = true
		fix := "install a verified version" + verifiedList(s.VerifiedVersions) + ", or set AK_ALLOW_UNVERIFIED=1 where the supervisor starts " +
			"(for the plugin, the shell that starts the front end) to run this one anyway"
		if Leader(s.Home) != nil {
			fix += ". The running supervisor keeps the setting it started with, so it must be restarted from there. " +
				"Ask the user before stopping it."
		}
		add(s.Harness.Name(), Fail, v+" is outside the verified range and "+decided+
			" does not allow unverified versions, so workers are refused at launch"+sawVersion(supVer, v), fix)
	default:
		harnessOK = true
		if s.HarnessBin != "" {
			v += " via " + s.HarnessBin
		}
		add(s.Harness.Name(), Pass, v, "")
	}
	if s.HarnessBin == "" && s.Launcher != "" {
		if p, err := exec.LookPath(s.Launcher); err == nil {
			fix := fmt.Sprintf("if workers should log in through it, start the supervisor with AK_CLAUDE=%[1]s: "+
				"`claude mcp add -s user -e AK_CLAUDE=%[1]s agent-kernel -- ak mcp-captain`, "+
				"or export AK_CLAUDE in the shell that starts the front end", s.Launcher)
			if s.Launched != "" {
				// The plugin's registration takes its environment from the front end.
				fix = fmt.Sprintf("if workers should log in through it, add `export AK_CLAUDE=%s` to the shell profile "+
					"that starts the front end, then restart the front end (and the supervisor, if one is running)", s.Launcher)
			}
			info("launcher", Warn, fmt.Sprintf("%s is on PATH, but workers start claude directly", p), fix)
		}
	}

	leader := Leader(s.Home)
	if leader != nil {
		info("supervisor", Pass, fmt.Sprintf("running (pid %d)", leader.PID), "")
	} else {
		info("supervisor", Pass, "not running; the captain's MCP server starts one with its environment "+
			"(unless -no-autostart), or run `ak supervise`", "")
	}

	if harnessOK {
		l, src := WorkerLogin(s.Home, s.Harness.CheckLogin)
		cs = append(cs, loginCheck("worker login", l, src, leader != nil))
		if sc, ok := s.Harness.(adapter.SkillsLoginChecker); ok && pack && s.Pinned != nil && s.Pinned() {
			c := loginCheck(skillsLoginCheck, sc.CheckSkillsLogin(), "this environment", leader != nil)
			if c.Status == Fail {
				c.Fix = skillsLoginFix + strings.TrimPrefix(c.Fix, loginFix)
			}
			cs = append(cs, c)
		}
		if live && s.Probe != nil {
			src := "test prompt from this environment"
			if leader != nil {
				src += "; the running supervisor's may differ"
			}
			cs = append(cs, loginCheck("worker login (live)", s.Probe(), src, false))
		}
	}
	return cs
}

func resolve(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

func loginCheck(name string, l adapter.Login, src string, running bool) Check {
	c := Check{Name: name, Detail: fmt.Sprintf("%s: %s", src, l.Detail)}
	switch l.State {
	case adapter.LoginOK:
		c.Status = Pass
	case adapter.LoginMissing:
		c.Status, c.Fix = Fail, loginFix
		if running {
			c.Fix += " The running supervisor keeps the environment it started with, so it must be restarted " +
				"from one that has the login; ask the user before stopping it."
		}
	default:
		c.Status = Warn
	}
	return c
}

// WorkerLogin says whether workers would be logged in, and where that answer
// comes from: the running supervisor's last check if it made one, else own,
// a check with this process's environment (which a supervisor started from
// here would inherit).
func WorkerLogin(home string, own func() adapter.Login) (adapter.Login, string) {
	o := Leader(home)
	if o != nil {
		if rec, err := supervisor.ReadLogin(home); err == nil && rec.PID == o.PID && rec.PIDStart == o.PIDStart {
			return rec.Login, fmt.Sprintf("running supervisor (pid %d), checked %s",
				o.PID, time.Unix(rec.CheckedAt, 0).Format(time.RFC3339))
		}
		return own(), fmt.Sprintf("this environment; the running supervisor (pid %d) recorded no login check, so its workers may differ", o.PID)
	}
	return own(), "this environment"
}

// unverifiedPolicy says whether workers may run a harness version outside
// the verified range, and whose setting decides: the running supervisor's
// record when it wrote one, else this environment's AK_ALLOW_UNVERIFIED,
// which a supervisor started from here would inherit.
// version is the harness version that supervisor read when it started, ""
// if none.
func (s *Setup) unverifiedPolicy() (allow bool, decided, version string) {
	o := Leader(s.Home)
	if o == nil {
		return s.AllowUnverified, "this environment's AK_ALLOW_UNVERIFIED", ""
	}
	if rec, err := supervisor.ReadVersion(s.Home); err == nil && rec.PID == o.PID && rec.PIDStart == o.PIDStart &&
		rec.Harness == s.Harness.Name() {
		return rec.AllowUnverified, fmt.Sprintf("the running supervisor (pid %d)", o.PID), rec.Version
	}
	return s.AllowUnverified, fmt.Sprintf("this environment's AK_ALLOW_UNVERIFIED (the running supervisor, pid %d, recorded no setting)", o.PID), ""
}

// sawVersion notes a version the running supervisor read at start that
// differs from the one read here. Launches read it again, so the one here is
// what they will see if both run the same binary.
func sawVersion(sup, here string) string {
	if sup == "" || sup == here {
		return ""
	}
	return " (the running supervisor read " + sup + " when it started)"
}

// Healthy reports whether no check failed.
func Healthy(cs []Check) bool {
	for _, c := range cs {
		if c.Status == Fail {
			return false
		}
	}
	return true
}

func FormatChecks(cs []Check) string {
	var b strings.Builder
	for _, c := range cs {
		fmt.Fprintf(&b, "%-4s  %-20s %s\n", c.Status, c.Name, c.Detail)
		if c.Fix != "" {
			fmt.Fprintf(&b, "      %-20s fix: %s\n", "", c.Fix)
		}
	}
	return b.String()
}

func verifiedList(vs []string) string {
	if len(vs) == 0 {
		return ""
	}
	return " (" + strings.Join(vs, ", ") + ")"
}
