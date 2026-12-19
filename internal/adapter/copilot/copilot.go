// Package copilot is the adapter for GitHub Copilot CLI. Liveness comes from
// Copilot's plugin hooks, which a run loads from its run dir.
//
// Operating facts were observed on Copilot CLI 1.0.123-2 unless a comment
// cites its built-in help (copilot help environment, config, hooks).
package copilot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/adapter/term"
	"github.com/venkata91/agent-kernel/internal/session"
)

// Name is how a lane picks this adapter.
const Name = "copilot"

// VerifiedVersions are the Copilot CLI versions the operating facts were
// verified on. Others need AK_ALLOW_UNVERIFIED=1.
var VerifiedVersions = []string{"1.0.123-2"}

// DefaultPassEnv names the variables workers get from the supervisor.
// Copilot takes a token from COPILOT_GITHUB_TOKEN, GH_TOKEN or GITHUB_TOKEN, in
// that order, ahead of a stored login (copilot help environment). GH_TOKEN and
// GITHUB_TOKEN are usually a gh login that can push, so only Copilot's own
// variable is in the login set; AK_PASS_ENV adds more.
var DefaultPassEnv = []string{"COPILOT_GITHUB_TOKEN", "COPILOT_HOME", "COPILOT_CACHE_HOME", "COPILOT_GH_HOST", "GH_HOST",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy", "NODE_EXTRA_CA_CERTS"}

var (
	_ adapter.Adapter     = (*Adapter)(nil)
	_ adapter.LoginScreen = (*Adapter)(nil)
)

type Adapter struct {
	Backend session.Backend // new runs start here
	// Others host runs an earlier supervisor started on another backend.
	Others []session.Backend
	Bin    string // defaults to "copilot"
	// Pass names the variables workers get from the supervisor's
	// environment; nil means DefaultPassEnv.
	Pass []string
	// EnvTimeout bounds how long a launch waits for the session to read its
	// environment; zero means 20 seconds.
	EnvTimeout time.Duration
	// Home is AK_HOME, where the login check makes its scratch Copilot home;
	// "" makes it in the system temp dir.
	Home string

	login loginCache
}

func (a *Adapter) term() term.Host { return term.Host{Backend: a.Backend, Others: a.Others} }

func (a *Adapter) Name() string { return Name }

// Caps: --model picks the model, and --available-tools keeps only the tools
// it names, built-in or MCP, so a judge can run here. A skills pack loads
// with --plugin-dir in WorkerHome.
func (a *Adapter) Caps() adapter.Caps {
	return adapter.Caps{HookLiveness: true, CanResume: true, CanInterrupt: true, NeedsTrustPrep: true,
		PickModel: true, NoBuiltinTools: true, LoadSkills: true, PickReasoningEffort: true}
}

func (a *Adapter) bin() string {
	if a.Bin != "" {
		return a.Bin
	}
	return "copilot"
}

var checkTimeout = 15 * time.Second

// Version asks with auto-update off, as launches run: with it on, copilot
// may run a newer build from its package cache than the one it ships.
func (a *Adapter) Version() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
	defer cancel()
	cmd := term.Bounded(ctx, a.bin(), "--no-auto-update", "--version")
	cmd.Env = append(os.Environ(), "COPILOT_AUTO_UPDATE=false")
	out, err := cmd.Output()
	if err != nil && !(errors.Is(err, exec.ErrWaitDelay) && ParseVersion(out) != "") {
		return "", fmt.Errorf("%s --version: %w", a.bin(), err)
	}
	v := ParseVersion(out)
	if v == "" {
		return "", fmt.Errorf("%s --version printed no version", a.bin())
	}
	return v, nil
}

// ParseVersion reads "GitHub Copilot CLI 1.0.123-2.", which is followed by a
// line about copilot update.
func ParseVersion(out []byte) string {
	for _, line := range strings.Split(string(out), "\n") {
		if _, rest, ok := strings.Cut(line, "Copilot CLI "); ok {
			if f := strings.Fields(rest); len(f) > 0 {
				return strings.TrimSuffix(f[0], ".")
			}
		}
	}
	return ""
}

func (a *Adapter) Verified(v string) bool {
	for _, ok := range VerifiedVersions {
		if v == ok {
			return true
		}
	}
	return false
}

// HookKind maps a Copilot hook event name to a kernel hook kind. Copilot also
// fires Claude Code's names (Stop, PostToolUse), so the plugin registers only
// these, or each hook would arrive twice.
func HookKind(event string) (string, bool) {
	switch event {
	case "userPromptSubmitted":
		return adapter.HookBusy, true
	case "postToolUse":
		return adapter.HookActivity, true
	case "agentStop":
		return adapter.HookIdle, true
	case "sessionEnd":
		return adapter.HookExiting, true
	}
	return "", false
}

var hookEvents = []string{"userPromptSubmitted", "postToolUse", "agentStop", "sessionEnd"}

// hooksJSON is the plugin's hooks file. Copilot stops a hook after timeoutSec
// (default 30), so agentStop gets enough to wait out a supervisor restart.
func hooksJSON(akBin string) ([]byte, error) {
	hooks := map[string]any{}
	for _, ev := range hookEvents {
		timeout := 15
		if kind, _ := HookKind(ev); kind == adapter.HookIdle {
			timeout = int(adapter.HookWait/time.Second) + 15
		}
		hooks[ev] = []any{map[string]any{"type": "command", "bash": term.Shq(akBin) + " hook copilot " + ev, "timeoutSec": timeout}}
	}
	return json.MarshalIndent(map[string]any{"version": 1, "hooks": hooks}, "", "  ")
}

// mcpServer names the kernel's MCP server in the run's config.
const mcpServer = "ak"

func mcpJSON(s adapter.LaunchSpec) ([]byte, error) {
	return json.MarshalIndent(map[string]any{"mcpServers": map[string]any{mcpServer: map[string]any{
		"type": "local", "command": s.AKBin, "args": []string{"mcp"}, "tools": []string{"*"},
		"env": map[string]string{"AK_LANE": s.LaneID, "AK_TOKEN": s.Token, "AK_RUN_DIR": s.RunDir},
	}}}, "", "  ")
}

// pluginDir holds the run's hooks as a local plugin, which --plugin-dir loads
// for this session only.
const pluginDir = "plugin"

func (a *Adapter) launchScript(s adapter.LaunchSpec) string {
	flags := "--session-id " + term.Shq(s.HarnessSessionID)
	if s.Resume {
		flags = "--resume " + term.Shq(s.HarnessSessionID)
	}
	if s.Model != "" {
		flags += " --model " + term.Shq(s.Model)
	}
	if s.ReasoningEffort != "" {
		flags += " --reasoning-effort " + term.Shq(s.ReasoningEffort)
	}
	if s.NoTools {
		// Copilot names an MCP tool <server>-<tool>. The list also hides the
		// user's MCP servers' tools. It takes several values, so -i ends it.
		flags += " --available-tools"
		for _, t := range s.Tools {
			flags += " " + term.Shq(mcpServer+"-"+t)
		}
	}
	run := func(name string) string { return term.Shq(filepath.Join(s.RunDir, name)) }
	// A pinned run's home replaces the user's, after the login variables.
	home, plugins := "", ""
	if s.Skills != "" {
		home = "export COPILOT_HOME=" + term.Shq(WorkerHome(s.AKHome)) + "\n"
		plugins = "--plugin-dir " + term.Shq(s.Skills) + " "
	}
	// COPILOT_ALLOW_ALL=true, exactly, also skips the folder trust dialog,
	// which --yolo doesn't. COPILOT_AUTO_UPDATE=false keeps the pinned build:
	// --no-auto-update alone still updates plugins at session start.
	// agent-kernel is the plugin's captain server (and the name the setup docs
	// register it under by hand): a worker must not drive its own lane. The
	// user's other MCP servers stay, unless the run has a home of its own.
	return fmt.Sprintf(`#!/usr/bin/env bash
# Generated by agent-kernel for lane %s, run %d.
%s
# Login variables come only from the supervisor, which writes them into the
# pipe at launch; their values are never on disk.
%s
. %s || exit 1
%sexport COPILOT_ALLOW_ALL=true COPILOT_AUTO_UPDATE=false
export AK_HOME=%s AK_LANE=%s AK_TOKEN=%s AK_BIN=%s AK_RUN_DIR=%s
cd %s || exit 1
exec %s --no-auto-update --yolo --no-ask-user --disable-mcp-server agent-kernel %s--plugin-dir %s --additional-mcp-config @%s %s -i "$(cat %s)"
`, s.LaneID, s.Incarnation, term.DropLine(),
		term.UnsetScript(a.patterns()), run(term.EnvPipe), home, term.Shq(s.AKHome), term.Shq(s.LaneID), term.Shq(s.Token),
		term.Shq(s.AKBin), term.Shq(s.RunDir), term.Shq(s.Worktree), term.Shq(a.bin()), plugins, run(pluginDir), run("mcp.json"),
		flags, run("prompt.md"))
}

// Prepare writes the run's files. Trust needs no store: the launch script's
// COPILOT_ALLOW_ALL=true trusts the worktree for that session only.
func (a *Adapter) Prepare(s adapter.LaunchSpec) error {
	if err := os.MkdirAll(filepath.Join(s.RunDir, pluginDir, "hooks"), 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(s.RunDir, pluginDir, ".claude-plugin"), 0o700); err != nil {
		return err
	}
	hooks, err := hooksJSON(s.AKBin)
	if err != nil {
		return err
	}
	mcp, err := mcpJSON(s)
	if err != nil {
		return err
	}
	if s.NoTools {
		if len(s.Tools) == 0 {
			return errors.New("a run with no built-in tools names no kernel tools to keep")
		}
		if len(s.Prompt) > term.MaxArgPrompt {
			// A longer prompt goes to a file, which a run with no tools can't read.
			return fmt.Errorf("the prompt is %d bytes, over the %d a run with no tools can take", len(s.Prompt), term.MaxArgPrompt)
		}
		if _, err := term.RunWorkDir(s.AKHome, s.RunDir, s.Worktree); err != nil {
			return err
		}
	}
	if s.Skills != "" {
		if err := a.seedHome(WorkerHome(s.AKHome)); err != nil {
			return fmt.Errorf("worker home: %w", err)
		}
	}
	files := term.PromptFiles(s.RunDir, s.Prompt)
	files["mcp.json"], files["launch.sh"] = mcp, []byte(a.launchScript(s))
	files[filepath.Join(pluginDir, "hooks", "hooks.json")] = hooks
	files[filepath.Join(pluginDir, ".claude-plugin", "plugin.json")] =
		[]byte(`{"name": "ak-worker", "version": "0.0.1", "description": "agent-kernel worker hooks"}` + "\n")
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(s.RunDir, name), data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// Launch starts the session and hands it the login environment through a
// FIFO in the run dir, the same way on every backend.
func (a *Adapter) Launch(s adapter.LaunchSpec) (adapter.Handle, error) {
	h, err := term.Start(a.Backend, s.SessionName, s.Worktree, s.RunDir, filepath.Join(s.RunDir, "launch.sh"),
		a.loginEnv(), a.EnvTimeout)
	if err != nil {
		return adapter.Handle{}, err
	}
	h.Token = s.Token
	if h.PIDStart == "" {
		reason := fmt.Sprintf("copilot exited immediately (pid %d)", h.PID)
		if why, ok := a.LoginScreen(a.Capture(adapter.Handle{SessionName: s.SessionName})); ok {
			reason = why
		}
		a.Backend.Kill(s.SessionName)
		return adapter.Handle{}, errors.New(reason)
	}
	return h, nil
}

func (a *Adapter) Send(h adapter.Handle, text string) error { return a.term().Send(h, text) }

// Interrupt sends one Ctrl-C, which cancels a running turn; Escape doesn't.
// No agentStop hook follows. On an idle composer it only arms "ctrl+c again
// to exit", which times out.
func (a *Adapter) Interrupt(h adapter.Handle) error { return a.term().Keys(h, "C-c") }

// Exit ends the session; see term.Host.Exit.
func (a *Adapter) Exit(h adapter.Handle, timeout time.Duration) error {
	return a.term().Exit(h, timeout, "copilot")
}

func (a *Adapter) Capture(h adapter.Handle) string { return a.term().Capture(h, 80) }

func (a *Adapter) Sessions() ([]string, error) { return a.Backend.List() }

// What Copilot shows with no login, each as a whole line: the first at
// startup, the second for a prompt it won't send. No hook fires. The idle
// check reads the screen too, and a line that only contains one of them may
// be the worker's own output.
var loginLines = []string{"Please use /login to sign in to use Copilot", " ✗ You must be logged in to send messages. Please run /login"}

// What Copilot shows, as a whole line, for a model it can't use. No hook
// fires, the session stays up, and the footer names the model.
const modelLinePrefix, modelLineSuffix = ` ✗ Execution failed: Model "`, `" is not available.`

// What Copilot 1.0.128-2 shows, as whole lines, for a token GitHub rejects,
// with "GitHub returned: Bad credentials" on the next line. A network error
// gets the same first line. No hook fires and -i's prompt isn't sent.
const badTokenLine, badTokenWhy = "Authentication token found but could not be validated.", "Bad credentials"

// What `copilot -p` printed in CI when Copilot's model list didn't load with
// the login; on screen it is matched as a whole line.
const rejectedLine = "Your GitHub token may be invalid, expired, or lacking the required permissions."

// LoginScreen is read at launch grace, at each idle check and at a judge's
// deadline. It also reports a model Copilot can't use.
func (a *Adapter) LoginScreen(screen string) (string, bool) {
	lines := strings.Split(screen, "\n")
	for i, line := range lines {
		line = strings.TrimRight(line, " \t\r")
		for _, l := range loginLines {
			if line == l {
				return "worker not logged in: the screen says " + strconv.Quote(strings.TrimPrefix(l, " ✗ ")), true
			}
		}
		if line == badTokenLine && i+1 < len(lines) && strings.Contains(lines[i+1], badTokenWhy) {
			return "worker not logged in: the screen says " + strconv.Quote(strings.TrimSuffix(badTokenLine, ".")) +
				" and " + strconv.Quote(badTokenWhy) + "; " + tokenFix, true
		}
		if strings.TrimPrefix(line, " ✗ ") == rejectedLine {
			return "worker not logged in: the screen says " + strconv.Quote(rejectedLine) + "; " + loginFix, true
		}
		if m, ok := strings.CutPrefix(line, modelLinePrefix); ok {
			if m, ok = strings.CutSuffix(m, modelLineSuffix); ok && m != "" && len(m) <= 100 && !strings.ContainsAny(m, `"`) {
				return adapter.ModelUnavailable + ": the screen says " + strconv.Quote(strings.TrimPrefix(line, " ✗ ")), true
			}
		}
		if strings.HasPrefix(line, "error: ") || strings.HasPrefix(line, " ✗ Execution failed: ") {
			lower := strings.ToLower(line)
			if strings.Contains(lower, "reasoning-effort") || strings.Contains(lower, "reasoning effort") ||
				strings.Contains(lower, "reasoning_effort") || strings.Contains(lower, "reasoningeffort") {
				return adapter.EffortUnavailable + ": the screen says " + strconv.Quote(strings.TrimPrefix(line, " ✗ ")), true
			}
		}
	}
	return "", false
}

// Profile is $COPILOT_HOME (default ~/.copilot), which holds the stored login,
// settings, trusted folders and session state, plus the cache dir it writes as
// it runs (copilot help config and environment). A login copilot falls back to
// from the gh CLI is gh's, so it isn't here.
func (a *Adapter) Profile(env []string) (adapter.Profile, error) {
	p := adapter.Profile{ConfigEnv: "COPILOT_HOME", LoginVars: a.patterns()}
	home := adapter.Getenv(env, "HOME")
	dir := adapter.Getenv(env, "COPILOT_HOME")
	if dir == "" {
		if home == "" {
			return p, errors.New("neither COPILOT_HOME nor HOME is set")
		}
		dir = filepath.Join(home, ".copilot")
	}
	cache := adapter.Getenv(env, "COPILOT_CACHE_HOME")
	if cache == "" {
		if xdg := adapter.Getenv(env, "XDG_CACHE_HOME"); xdg != "" {
			cache = filepath.Join(xdg, "copilot")
		} else if home != "" {
			cache = filepath.Join(home, ".cache", "copilot")
		}
	}
	for _, d := range []string{dir, cache} {
		if d != "" && !filepath.IsAbs(d) {
			return p, fmt.Errorf("%q is relative, so where copilot keeps its state is ambiguous", d)
		}
	}
	p.ConfigPaths = []string{dir}
	if cache != "" {
		p.ConfigPaths = append(p.ConfigPaths, cache)
	}
	return p, nil
}

// PassPatterns is DefaultPassEnv plus the names in extra (comma or space
// separated, as in AK_PASS_ENV). It returns the entries it ignored.
func PassPatterns(extra string) (patterns, bad []string) { return term.Patterns(DefaultPassEnv, extra) }

func (a *Adapter) patterns() []string {
	if a.Pass != nil {
		return a.Pass
	}
	return DefaultPassEnv
}

func (a *Adapter) loginEnv() []string { return term.PassEnv(os.Environ(), a.patterns()) }

// LoginEnvNames lists the variables workers get, without values.
func (a *Adapter) LoginEnvNames() []string { return term.Names(a.loginEnv()) }
