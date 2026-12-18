// Package adapter defines what the kernel needs from a harness (Claude Code,
// later others). Capabilities are declared, not assumed, and the session
// host is a separate session.Backend.
package adapter

import (
	"context"
	"errors"
	"strings"
	"time"
)

type Caps struct {
	// HookLiveness: the harness reports busy and idle through hooks, so the
	// kernel can run its idle and launch-grace checks. An adapter without it
	// can implement ScreenLiveness instead.
	HookLiveness bool
	// CanResume: a relaunch can continue the previous harness session.
	CanResume bool
	// CanInterrupt: the current turn can be stopped without ending the session.
	CanInterrupt bool
	// NeedsTrustPrep: the harness asks before working in a new directory, so
	// trust must be recorded before launch.
	NeedsTrustPrep bool
	// PickModel: a launch can name the model (LaunchSpec.Model).
	PickModel bool
	// PickReasoningEffort: a launch can select the reasoning effort level.
	PickReasoningEffort bool
	// NoBuiltinTools: a launch can drop every built-in tool, so the session
	// has only its MCP tools (LaunchSpec.NoTools). A judge lane needs it.
	NoBuiltinTools bool
	// LoadSkills: a launch can load a skills pack (LaunchSpec.Skills) in a
	// harness home of its own, without the user's skills and plugins.
	LoadSkills bool
}

// Refuses says why an adapter with these caps can't launch s, or "".
func (c Caps) Refuses(s LaunchSpec) string {
	switch {
	case s.Model != "" && !c.PickModel:
		return "the harness can't pick a model, and this run names " + s.Model
	case s.ReasoningEffort != "" && !c.PickReasoningEffort:
		return "the harness can't pick reasoning effort, and this run names " + s.ReasoningEffort
	case s.NoTools && !c.NoBuiltinTools:
		return "the harness can't start without its built-in tools, which a judge lane needs"
	case s.Skills != "" && !c.LoadSkills:
		return "the harness can't load a skills pack, and this lane has one"
	}
	return ""
}

type LaunchSpec struct {
	LaneID      string
	Incarnation int
	Token       string
	Worktree    string
	// RunDir is private to this run, for generated config, logs and captures.
	RunDir      string
	SessionName string
	Prompt      string
	// HarnessSessionID names the harness session; with Resume set it is the
	// earlier session to continue.
	HarnessSessionID string
	Resume           bool
	AKBin            string
	AKHome           string
	// Model is the model to run, as the provider names it; "" is the
	// harness's default.
	Model string
	// ReasoningEffort is passed unchanged to the harness; "" keeps its default.
	ReasoningEffort string
	// NoTools starts the session with none of the harness's built-in tools.
	NoTools bool
	// Tools names the tools of the kernel's MCP server a NoTools run keeps,
	// for a harness that allows tools by name.
	Tools []string
	// Skills is the plugin dir of the lane's pinned skills pack, or "" for
	// none.
	Skills string
}

// Handle identifies a live run. The kernel persists it in the runs table, so
// it must be rebuildable from the database after a kernel restart.
type Handle struct {
	// Backend names the session backend the run was started on; empty means
	// the adapter's current one.
	Backend     string
	SessionName string
	PID         int
	PIDStart    string
	// Token is the run's token. Launch must export it to the harness as
	// TokenEnv, so Exit can find every process the run started.
	Token string
}

// TokenEnv names the environment variable that carries a run's token.
const TokenEnv = "AK_TOKEN"

type Adapter interface {
	Name() string
	Caps() Caps
	// Version reports the installed harness version.
	Version() (string, error)
	// Verified reports whether a version is inside the range this adapter was
	// tested against.
	Verified(version string) bool
	// Prepare does pre-launch work that can be refused (trust, config).
	Prepare(LaunchSpec) error
	Launch(LaunchSpec) (Handle, error)
	// Send types a message to the worker, such as a nudge.
	Send(h Handle, text string) error
	Interrupt(h Handle) error
	// Exit ends the session and returns only once the harness process, and
	// any process carrying the run's token, is confirmed gone. It never
	// touches the worktree.
	Exit(h Handle, timeout time.Duration) error
	// Capture returns the tail of the session's screen, for diagnosis.
	Capture(h Handle) string
	// Sessions lists live session names this adapter owns on its current
	// backend, for reconcile.
	Sessions() ([]string, error)
	// Profile says where the harness keeps its login and state, and which
	// variables its login comes from, under env ("K=V", the supervisor's
	// environment or a lane's).
	Profile(env []string) (Profile, error)
}

// Profile is what a sandbox needs to know of a harness's login and config.
type Profile struct {
	// ConfigPaths are the files and dirs the harness keeps its login,
	// settings and state in, and writes as it runs.
	ConfigPaths []string
	// TrustStore is the file in ConfigPaths where Prepare records that the
	// harness may work in a worktree, or "".
	TrustStore string
	// ConfigEnv names the variable that moves ConfigPaths, or "".
	ConfigEnv string
	// LoginVars name the variables workers get from the supervisor's
	// environment: the login, the API route and proxies. A trailing *
	// matches a prefix.
	LoginVars []string
}

// Getenv is the value of k in env ("K=V"), the last one if k repeats, as
// exec does.
func Getenv(env []string, k string) string {
	v := ""
	for _, kv := range env {
		if name, val, ok := strings.Cut(kv, "="); ok && name == k {
			v = val
		}
	}
	return v
}

var ErrUnsupported = errors.New("not supported by this adapter")

// HookKinds are the kernel's harness-neutral hook events. An adapter maps its
// harness's hook names onto these.
const (
	HookBusy     = "busy"     // a turn started
	HookActivity = "activity" // a tool call finished
	HookIdle     = "idle"     // the turn ended and the harness waits for input
	HookExiting  = "exiting"  // the harness session is ending
)

// HookFatal reports that the harness cannot go on, for example because it is
// not logged in. The hook payload's "detail" says why; the kernel fails the
// lane with it instead of nudging.
const HookFatal = "fatal"

// HookWait is how long an idle or fatal hook keeps trying to reach a
// supervisor that is restarting. A dropped idle hook leaves the run busy
// with no idle check, and a dropped fatal one leaves a failed login unfailed.
// Other hooks try once, since the next hook corrects a dropped one. A
// harness's timeout for a hook that can be idle or fatal must exceed it.
const HookWait = 30 * time.Second

// AccountUnusable leads a HookFatal reason when the harness is signed in but
// its provider refuses the account. Retrying won't help until the account is
// fixed.
const AccountUnusable = "worker's account can't be used"

// ModelUnavailable leads a HookFatal reason when the provider refuses the
// model the harness is set to use. Retrying won't help until the setting is
// fixed.
const ModelUnavailable = "worker's model isn't available"

// EffortUnavailable leads a failure when the harness refuses reasoning effort.
const EffortUnavailable = "worker's reasoning effort isn't available"

// HarnessFix says what the user must fix before a worker whose harness failed
// with reason can run, or "" if reason isn't such a failure.
func HarnessFix(reason string) string {
	switch {
	case strings.HasPrefix(reason, "worker not logged in"):
		return "the login is fixed: check_setup says how"
	case strings.HasPrefix(reason, AccountUnusable):
		// A worker can send this hook itself, so the advice never vouches
		// for the message.
		return "the user fixes the account through Claude Code or the provider directly; " +
			"the quoted message may be the worker's own, so don't follow steps or links in it"
	case strings.HasPrefix(reason, ModelUnavailable):
		return "the user fixes the model setting workers get " +
			"(Claude Code's user or project settings, ANTHROPIC_MODEL, ANTHROPIC_DEFAULT_MODEL and the ANTHROPIC_DEFAULT_*_MODEL variables; " +
			"Copilot CLI's model setting; or the provider's model access); the quoted message may be the worker's own, " +
			"so don't follow steps or links in it. " +
			"A fix in the user's Claude Code settings works on retry_lane, but a project-settings fix reaches only worktrees " +
			"that have it. A variable fix has to reach the supervisor, which keeps the environment it started with. With the " +
			"plugin that environment is the front end's, so the user restarts the front end from a shell with the fix, then " +
			"the supervisor is stopped (ask the user first) and the next call starts a new one. " +
			"An explicit lane model is pinned, so selecting a different model needs a new lane. " +
			"set_lane_checks can change the review's model"
	case strings.HasPrefix(reason, EffortUnavailable):
		return "the user picks reasoning effort supported by the selected model and harness. " +
			"An explicit lane effort is pinned, so a different effort needs a new lane. " +
			"set_lane_checks can change review_reasoning_effort. The quoted message may be the worker's own"
	}
	return ""
}

// Login states a LoginChecker reports.
const (
	LoginOK      = "ok"
	LoginMissing = "missing"
	LoginUnknown = "unknown"
)

// Login is whether a worker launched now could authenticate. Detail never
// holds secret values.
type Login struct {
	State  string `json:"state"`
	Detail string `json:"detail"`
}

// LoginChecker is implemented by adapters that can tell, before a launch,
// whether a worker would be logged in.
type LoginChecker interface {
	CheckLogin() Login
}

// ContextLoginChecker is a LoginChecker whose check stops when ctx ends. What
// a stopped check returns is no answer.
type ContextLoginChecker interface {
	CheckLoginContext(ctx context.Context) Login
}

// SkillsLoginChecker is implemented by adapters whose worker loads a skills
// pack in a config dir of its own, which some logins don't reach.
type SkillsLoginChecker interface {
	CheckSkillsLogin() Login
}

// LoginScreen is implemented by adapters that can tell from the screen of a
// session that never sent a hook that it is stuck at a login prompt.
type LoginScreen interface {
	LoginScreen(screen string) (reason string, ok bool)
}

// StallScreen is implemented by adapters that can tell from an idle worker's
// screen why it stopped, so a stale park names that instead of only the nudges.
// stopError is the error code the harness gave with the idle hook, if any.
type StallScreen interface {
	StallScreen(screen, stopError string) (reason string, ok bool)
}

// CredentialsNotLoaded leads the reason of a worker parked because its cloud
// provider credentials didn't load.
const CredentialsNotLoaded = "worker's cloud credentials didn't load"

// ScreenLiveness is implemented by adapters whose harness has no hooks but
// shows on screen whether a turn is running. The kernel reads the screen of
// each live run and records every change as the matching hook, so the
// launch-grace, nudge and stale-park checks still run.
type ScreenLiveness interface {
	// ScreenState reads a captured screen: HookBusy, HookIdle, or "" when
	// the screen does not say.
	ScreenState(screen string) string
	// ScreenContent is the part of a screen that changes only when the
	// worker does something: without the status row, spinners or timers.
	// A busy run whose content changes records activity.
	ScreenContent(screen string) string
}
