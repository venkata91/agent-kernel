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
	"strings"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/adapter/term"
	"github.com/venkata91/agent-kernel/internal/session"
)

// VerifiedVersions are the Claude Code versions this adapter was run against
// (flags, hook names, trust store layout). Others need AK_ALLOW_UNVERIFIED=1.
var VerifiedVersions = []string{"2.1.332", "2.1.349", "2.1.351"}

// The supervisor finds the optional interfaces by type assertion, and its
// tests run on the stub, so only these catch a changed signature.
var (
	_ adapter.Adapter      = (*Adapter)(nil)
	_ adapter.LoginChecker = (*Adapter)(nil)
	_ adapter.LoginScreen  = (*Adapter)(nil)
	_ adapter.StallScreen  = (*Adapter)(nil)
)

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

func (a *Adapter) term() term.Host { return term.Host{Backend: a.Backend, Others: a.Others} }

func (a *Adapter) Name() string { return "claude-code" }

// Caps: a skills pack loads with --plugin-dir in WorkerHome.
func (a *Adapter) Caps() adapter.Caps {
	return adapter.Caps{HookLiveness: true, CanResume: true, CanInterrupt: true, NeedsTrustPrep: true, PickModel: true,
		NoBuiltinTools: true, LoadSkills: true, PickReasoningEffort: true}
}

// Binary is the claude the adapter launches.
func (a *Adapter) Binary() string { return a.bin() }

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
func ResolveBin(bin string) (string, error) { return term.ResolveBin(bin) }

// checkTimeout bounds the version and login checks.
var checkTimeout = 15 * time.Second

func (a *Adapter) Version() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
	defer cancel()
	out, err := term.Bounded(ctx, a.bin(), "--version").Output()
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
		// Stop and StopFailure wait out a supervisor restart.
		timeout := 15
		if kind, _ := HookKind(ev); kind == adapter.HookIdle {
			timeout = int(adapter.HookWait/time.Second) + 15
		}
		entry := map[string]any{"hooks": []any{map[string]any{
			"type": "command", "command": shq(akBin) + " hook claude " + ev, "timeout": timeout,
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
		"env": map[string]string{"AK_LANE": s.LaneID, "AK_TOKEN": s.Token, "AK_RUN_DIR": s.RunDir},
	}}}, "", "  ")
}

func (a *Adapter) launchScript(s adapter.LaunchSpec) string {
	sessionFlag := "--session-id " + shq(s.HarnessSessionID)
	if s.Resume {
		sessionFlag = "--resume " + shq(s.HarnessSessionID)
	}
	if s.Model != "" {
		sessionFlag += " --model " + shq(s.Model)
	}
	if s.ReasoningEffort != "" {
		sessionFlag += " --effort " + shq(s.ReasoningEffort)
	}
	if s.NoTools {
		// --tools sets which built-in tools exist, not which are approved,
		// so it holds under --dangerously-skip-permissions. Variadic too.
		sessionFlag += " --tools ''"
	}
	run := func(name string) string { return shq(filepath.Join(s.RunDir, name)) }
	// A pinned run's config dir replaces the user's, after the login
	// variables. Settings come from it and the run's --settings alone, so a
	// worktree's .claude settings and skills stay out.
	home, pack := "", ""
	if s.Skills != "" {
		home = "export " + ConfigEnv + "=" + shq(WorkerHome(s.AKHome)) + "\n"
		pack = "--setting-sources user --plugin-dir " + shq(s.Skills) + " "
	}
	// --mcp-config is variadic, so the prompt must not follow it directly;
	// --settings takes one value and sits last.
	return fmt.Sprintf(`#!/usr/bin/env bash
# Generated by agent-kernel for lane %s, run %d.
%s
# Login variables come only from the supervisor, which writes them into the
# pipe at launch; their values are never on disk.
%s
. %s || exit 1
%s# A worker's environment may point XDG at a lab or container, and an update
# there re-points the user's shared claude install.
export CLAUDE_CODE_ENABLE_PROMPT_SUGGESTION=false CLAUDE_CODE_SEND_FEEDBACK=0 DISABLE_AUTOUPDATER=1
export AK_HOME=%s AK_LANE=%s AK_TOKEN=%s AK_BIN=%s AK_RUN_DIR=%s
cd %s || exit 1
exec %s %s--mcp-config %s --strict-mcp-config %s --dangerously-skip-permissions --settings %s "$(cat %s)"
`, s.LaneID, s.Incarnation, term.DropLine(),
		term.UnsetScript(a.patterns()), run(term.EnvPipe), home, shq(s.AKHome), shq(s.LaneID), shq(s.Token), shq(s.AKBin), shq(s.RunDir),
		shq(s.Worktree), shq(a.bin()), pack, run("mcp.json"), sessionFlag, run("settings.json"), run("prompt.md"))
}

// Prepare writes the run's config files and records workspace trust for the
// worktree, or for a judge's work dir. A refusal here fails the launch before
// any process starts.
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
	if s.NoTools && len(s.Prompt) > term.MaxArgPrompt {
		// A longer prompt goes to a file, which a run with no tools can't read.
		return fmt.Errorf("the prompt is %d bytes, over the %d a run with no tools can take", len(s.Prompt), term.MaxArgPrompt)
	}
	files := term.PromptFiles(s.RunDir, s.Prompt)
	files["settings.json"], files["mcp.json"], files["launch.sh"] = settings, mcp, []byte(a.launchScript(s))
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(s.RunDir, name), data, 0o600); err != nil {
			return err
		}
	}
	p, err := a.Profile(os.Environ())
	if err != nil {
		return err
	}
	if s.Skills != "" {
		if err := a.seedHome(WorkerHome(s.AKHome)); err != nil {
			return fmt.Errorf("worker home: %w", err)
		}
		p.TrustStore = filepath.Join(WorkerHome(s.AKHome), ".claude.json")
	}
	if s.NoTools {
		return TrustRun(p.TrustStore, s)
	}
	return Trust(p.TrustStore, s.Worktree)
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
		a.Backend.Kill(s.SessionName)
		return adapter.Handle{}, fmt.Errorf("claude exited immediately (pid %d)", h.PID)
	}
	return h, nil
}

func (a *Adapter) Send(h adapter.Handle, text string) error { return a.term().Send(h, text) }

func (a *Adapter) Interrupt(h adapter.Handle) error { return a.term().Keys(h, "Escape") }

// Exit ends the session; see term.Host.Exit.
func (a *Adapter) Exit(h adapter.Handle, timeout time.Duration) error {
	return a.term().Exit(h, timeout, "claude")
}

func (a *Adapter) Capture(h adapter.Handle) string { return a.term().Capture(h, 80) }

func (a *Adapter) Sessions() ([]string, error) { return a.Backend.List() }

// shq quotes s for a POSIX shell.
func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
