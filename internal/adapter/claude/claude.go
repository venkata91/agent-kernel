// Package claude is the Claude Code adapter. Liveness comes from Claude Code
// hooks plus process checks, never from asking the model.
package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/gitenv"
	"github.com/venkata91/agent-kernel/internal/proc"
	"github.com/venkata91/agent-kernel/internal/session"
)

// VerifiedVersions are the Claude Code versions this adapter was run against
// (flags, hook names, trust store layout). Others need AK_ALLOW_UNVERIFIED=1.
var VerifiedVersions = []string{"2.1.332"}

var _ adapter.Adapter = (*Adapter)(nil)

type Adapter struct {
	Backend session.Backend // new runs start here
	// Others host runs an earlier supervisor started on another backend.
	Others []session.Backend
	Bin    string // defaults to "claude"
	// Pass names the login variables workers get from the supervisor's
	// environment; nil means DefaultPassEnv.
	Pass []string
	// EnvTimeout bounds how long a launch waits for the session to read its
	// environment; zero means 20 seconds.
	EnvTimeout time.Duration
}

// host is the backend a handle's session lives on, or nil if unknown.
func (a *Adapter) host(h adapter.Handle) session.Backend {
	if h.Backend == "" || h.Backend == a.Backend.Name() {
		return a.Backend
	}
	for _, b := range a.Others {
		if b.Name() == h.Backend {
			return b
		}
	}
	return nil
}

func (a *Adapter) hostOf(h adapter.Handle) (session.Backend, error) {
	if b := a.host(h); b != nil {
		return b, nil
	}
	return nil, fmt.Errorf("session %s is on unknown backend %q", h.SessionName, h.Backend)
}

func (a *Adapter) Name() string { return "claude-code" }

func (a *Adapter) Caps() adapter.Caps {
	return adapter.Caps{HookLiveness: true, CanResume: true, CanInterrupt: true, NeedsTrustPrep: true}
}

func (a *Adapter) bin() string {
	if a.Bin != "" {
		return a.Bin
	}
	return "claude"
}

// ResolveBin returns the absolute path of bin, a name on PATH or a path. The
// supervisor resolves it once so every launch runs that file, whatever PATH
// the session has. A launcher still picks, and may update, the claude it
// execs; DISABLE_AUTOUPDATER and this path cover only claude's own updater.
func ResolveBin(bin string) (string, error) {
	p, err := exec.LookPath(bin)
	if err != nil {
		return "", err
	}
	return filepath.Abs(p)
}

// checkTimeout bounds the version and login checks.
var checkTimeout = 15 * time.Second

// bounded makes a timeout kill cmd's whole process group and stop waiting for
// output. A launcher's children (installers, a login flow) hold stdout open,
// so killing only the direct child would leave Wait blocked on them.
func bounded(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	return cmd
}

func (a *Adapter) Version() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
	defer cancel()
	out, err := bounded(ctx, a.bin(), "--version").Output()
	// ErrWaitDelay: the launcher exited 0 but left a child holding stdout.
	if err != nil && !(errors.Is(err, exec.ErrWaitDelay) && ParseVersion(out) != "") {
		return "", fmt.Errorf("%s --version: %w", a.bin(), err)
	}
	v := ParseVersion(out)
	if v == "" {
		return "", fmt.Errorf("%s --version printed nothing", a.bin())
	}
	return v, nil
}

// ParseVersion reads "2.1.332 (Claude Code)". A launcher such as
// maigent-claude may print its own lines first.
func ParseVersion(out []byte) string {
	var last string
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if strings.Contains(line, "(Claude Code)") {
			return f[0]
		}
		last = f[0]
	}
	return last
}

func (a *Adapter) Verified(v string) bool {
	for _, ok := range VerifiedVersions {
		if v == ok {
			return true
		}
	}
	return false
}

// HookKind maps a Claude Code hook event name to a kernel hook kind.
func HookKind(event string) (string, bool) {
	switch event {
	case "UserPromptSubmit":
		return adapter.HookBusy, true
	case "PostToolUse":
		return adapter.HookActivity, true
	case "Stop", "StopFailure":
		return adapter.HookIdle, true
	case "SessionEnd":
		return adapter.HookExiting, true
	}
	return "", false
}

var hookEvents = []string{"UserPromptSubmit", "PostToolUse", "Stop", "StopFailure", "SessionEnd"}

func settingsJSON(akBin string) ([]byte, error) {
	hooks := map[string]any{}
	for _, ev := range hookEvents {
		entry := map[string]any{"hooks": []any{map[string]any{
			"type": "command", "command": shq(akBin) + " hook claude " + ev, "timeout": 15,
		}}}
		if ev == "PostToolUse" {
			entry["matcher"] = "*"
		}
		hooks[ev] = []any{entry}
	}
	return json.MarshalIndent(map[string]any{
		"hooks":          hooks,
		"feedbackDrafts": "off",
		// Commits and PRs are the user's; no harness attribution lines.
		"attribution": map[string]any{"commit": "", "pr": "", "sessionUrl": false},
	}, "", "  ")
}

func mcpJSON(s adapter.LaunchSpec) ([]byte, error) {
	return json.MarshalIndent(map[string]any{"mcpServers": map[string]any{"ak": map[string]any{
		"type": "stdio", "command": s.AKBin, "args": []string{"mcp"},
		"env": map[string]string{"AK_HOME": s.AKHome, "AK_LANE": s.LaneID, "AK_TOKEN": s.Token},
	}}}, "", "  ")
}

// parentSessionVars mark the Claude Code session the kernel was started from,
// if any. A worker that inherits CLAUDE_CODE_CHILD_SESSION has transcript
// saving turned off, so a later --resume finds no conversation.
var parentSessionVars = []string{"CLAUDECODE", "CLAUDE_CODE_CHILD_SESSION", "CLAUDE_CODE_SESSION_ID", "CLAUDE_PID",
	"CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_EXECPATH", "CLAUDE_CODE_SESSION_ATTENDED", "CLAUDE_CODE_CHILD_NOTES_DIR",
	"CLAUDE_CODE_MESSAGING_SOCKET", "CLAUDE_CODE_MESSAGING_TOKEN"}

// multiplexerVars would point a worker's own tmux or hc calls at the kernel's
// sessions, or at the captain's if the kernel was started inside one.
var multiplexerVars = []string{"TMUX", "TMUX_PANE", "HC_SESSION", "HC_SOCKET", "HC_TERMINAL_ID", "HC_TERMINAL_SOCKET", "HC_SCOPE"}

// dropped reports whether the launch script unsets k. AK_PASS_ENV cannot put
// it back.
func dropped(k string) bool {
	return slices.Contains(parentSessionVars, k) || slices.Contains(multiplexerVars, k) || slices.Contains(gitenv.RepoVars(), k)
}

func (a *Adapter) launchScript(s adapter.LaunchSpec) string {
	sessionFlag := "--session-id " + shq(s.HarnessSessionID)
	if s.Resume {
		sessionFlag = "--resume " + shq(s.HarnessSessionID)
	}
	run := func(name string) string { return shq(filepath.Join(s.RunDir, name)) }
	// --mcp-config is variadic, so the prompt must not follow it directly;
	// --settings takes one value and sits last.
	return fmt.Sprintf(`#!/usr/bin/env bash
# Generated by agent-kernel for lane %s, run %d.
unset %s %s %s
# Login variables come only from the supervisor, which writes them into the
# pipe at launch; their values are never on disk.
%s
. %s || exit 1
# A worker's environment may point XDG at a lab or container, and an update
# there re-points the user's shared claude install.
export CLAUDE_CODE_ENABLE_PROMPT_SUGGESTION=false CLAUDE_CODE_SEND_FEEDBACK=0 DISABLE_AUTOUPDATER=1
export AK_HOME=%s AK_LANE=%s AK_TOKEN=%s AK_BIN=%s AK_RUN_DIR=%s
cd %s || exit 1
exec %s --mcp-config %s --strict-mcp-config %s --dangerously-skip-permissions --settings %s "$(cat %s)"
`, s.LaneID, s.Incarnation, strings.Join(parentSessionVars, " "), strings.Join(multiplexerVars, " "),
		strings.Join(gitenv.RepoVars(), " "),
		unsetScript(a.patterns()), run(envPipe), shq(s.AKHome), shq(s.LaneID), shq(s.Token), shq(s.AKBin), shq(s.RunDir),
		shq(s.Worktree), shq(a.bin()), run("mcp.json"), sessionFlag, run("settings.json"), run("prompt.md"))
}

const maxArgPrompt = 100 << 10

// Prepare writes the run's config files and records workspace trust for the
// worktree. A refusal here fails the launch before any process starts.
func (a *Adapter) Prepare(s adapter.LaunchSpec) error {
	if err := os.MkdirAll(s.RunDir, 0o700); err != nil {
		return err
	}
	settings, err := settingsJSON(s.AKBin)
	if err != nil {
		return err
	}
	mcp, err := mcpJSON(s)
	if err != nil {
		return err
	}
	files := map[string][]byte{
		"settings.json": settings,
		"mcp.json":      mcp,
		"prompt.md":     []byte(s.Prompt),
		"launch.sh":     []byte(a.launchScript(s)),
	}
	// The prompt is one argv string, and Linux refuses one over 128 KiB
	// (MAX_ARG_STRLEN): the exec fails and the session ends with no screen.
	if len(s.Prompt) > maxArgPrompt {
		brief := filepath.Join(s.RunDir, "brief.md")
		files["brief.md"] = []byte(s.Prompt)
		files["prompt.md"] = []byte(fmt.Sprintf("Your brief is too long for the command line, so it is in %s. "+
			"Read all of that file, in parts if it is too long for one read, before doing anything else: "+
			"it is your task and your instructions, "+
			"exactly as if it were this message.", brief))
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(s.RunDir, name), data, 0o600); err != nil {
			return err
		}
	}
	return Trust(s.Worktree)
}

// Launch starts the session and hands it the login environment through a
// FIFO in the run dir, the same way on every backend.
func (a *Adapter) Launch(s adapter.LaunchSpec) (adapter.Handle, error) {
	pipe := filepath.Join(s.RunDir, envPipe)
	os.Remove(pipe)
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		return adapter.Handle{}, fmt.Errorf("env pipe: %w", err)
	}
	defer os.Remove(pipe)
	pid, err := a.Backend.Start(session.Spec{Name: s.SessionName, Dir: s.Worktree,
		Argv: []string{"bash", filepath.Join(s.RunDir, "launch.sh")}})
	if err != nil {
		return adapter.Handle{}, err
	}
	timeout := a.EnvTimeout
	if timeout == 0 {
		timeout = 20 * time.Second
	}
	if err := sendEnv(pipe, exportScript(a.loginEnv()), pid, timeout); err != nil {
		a.Backend.Kill(s.SessionName)
		return adapter.Handle{}, err
	}
	h := adapter.Handle{Backend: a.Backend.Name(), SessionName: s.SessionName, PID: pid, PIDStart: proc.StartTime(pid),
		Token: s.Token}
	if h.PIDStart == "" {
		a.Backend.Kill(s.SessionName)
		return adapter.Handle{}, fmt.Errorf("claude exited immediately (pid %d)", pid)
	}
	return h, nil
}

func (a *Adapter) Send(h adapter.Handle, text string) error {
	b, err := a.hostOf(h)
	if err != nil {
		return err
	}
	return b.Send(h.SessionName, text)
}

func (a *Adapter) Interrupt(h adapter.Handle) error {
	b, err := a.hostOf(h)
	if err != nil {
		return err
	}
	return b.Keys(h.SessionName, "Escape")
}

// Exit closes the session (SIGHUP to the pane), then escalates to SIGTERM and
// SIGKILL on the process group while the leader is verifiably the same
// process. A session on an unknown backend gets the signals only. With no
// recorded pid, a session on a known backend must be gone afterwards. Then it
// ends every process still carrying the run's token: Claude Code starts each
// Bash tool shell in a session of its own, so the pane's SIGHUP and the
// group signals miss anything a worker ran, as do setsid and nohup.
func (a *Adapter) Exit(h adapter.Handle, timeout time.Duration) error {
	err := exitLeader(a.host(h), h, timeout)
	if h.Token != "" {
		left := proc.Kill(func() []proc.P { return proc.WithEnv(adapter.TokenEnv, h.Token) }, timeout/3)
		if len(left) > 0 {
			err = errors.Join(err, fmt.Errorf("run processes still alive after SIGKILL: %s", procList(left)))
		}
	}
	return err
}

func exitLeader(b session.Backend, h adapter.Handle, timeout time.Duration) error {
	step := timeout / 3
	if b != nil {
		err := b.Kill(h.SessionName)
		if h.PIDStart == "" {
			// Both backends' Has reads a failed probe as gone, so this
			// is only as sure as that probe.
			if b.Has(h.SessionName) {
				if err == nil {
					err = errors.New("kill reported success")
				}
				return fmt.Errorf("session %s still exists after kill: %w", h.SessionName, err)
			}
			return nil
		}
		if err != nil && proc.Alive(h.PID, h.PIDStart) {
			return err
		}
	}
	if proc.WaitGone(h.PID, h.PIDStart, step) {
		return nil
	}
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		if proc.Alive(h.PID, h.PIDStart) {
			syscall.Kill(-h.PID, sig)
			proc.Signal(h.PID, h.PIDStart, sig)
		}
		if proc.WaitGone(h.PID, h.PIDStart, step) {
			return nil
		}
	}
	return fmt.Errorf("claude pid %d still alive after SIGKILL", h.PID)
}

func procList(ps []proc.P) string {
	s := make([]string, len(ps))
	for i, p := range ps {
		s[i] = p.String()
	}
	return strings.Join(s, ", ")
}

func (a *Adapter) Capture(h adapter.Handle) string {
	b, err := a.hostOf(h)
	if err != nil {
		return err.Error()
	}
	out, _ := b.Capture(h.SessionName, 80)
	return out
}

func (a *Adapter) Sessions() ([]string, error) { return a.Backend.List() }

// shq quotes s for a POSIX shell.
func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
