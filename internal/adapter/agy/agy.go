// Package agy is the adapter for Google Antigravity's agy TUI. agy 1.2.x has
// no hooks, so liveness comes from its pinned status row (ScreenState).
//
// Operating facts (launch flags, status rows, trust dialog and store, exit,
// interrupt, resume limits) are from firstmate's verification of agy 1.2.0
// and 1.2.1, recorded in the firstmate repo's docs/verification/agy.md and
// .agents/skills/harness-adapters/references/harness/agy.md.
package agy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/adapter/term"
	"github.com/venkata91/agent-kernel/internal/session"
)

// Name is how a lane picks this adapter.
const Name = "agy"

// VerifiedVersions are the agy versions the operating facts were verified on.
// Others need AK_ALLOW_UNVERIFIED=1.
var VerifiedVersions = []string{"1.2.0", "1.2.1"}

// DefaultPassEnv names the variables workers get from the supervisor. A
// signed-in agy needs no exported key, and no login variable was verified, so
// only proxy settings and the writing-rules path pass by default; AK_PASS_ENV adds more.
var DefaultPassEnv = []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
	"WRITE_LIKE_ME_RULES"}

var (
	_ adapter.Adapter        = (*Adapter)(nil)
	_ adapter.ScreenLiveness = (*Adapter)(nil)
)

type Adapter struct {
	Backend session.Backend // new runs start here
	// Others host runs an earlier supervisor started on another backend.
	Others []session.Backend
	Bin    string // defaults to "agy"
	// Pass names the variables workers get from the supervisor's
	// environment; nil means DefaultPassEnv.
	Pass []string
	// EnvTimeout bounds how long a launch waits for the session to read its
	// environment; zero means 20 seconds.
	EnvTimeout time.Duration
	// TrustWait bounds how long a launch watches for the trust dialog before
	// handing the run to the kernel's liveness checks; zero means 15 seconds.
	TrustWait time.Duration
}

func (a *Adapter) term() term.Host { return term.Host{Backend: a.Backend, Others: a.Others} }

func (a *Adapter) Name() string { return Name }

// Caps: no hooks on 1.2.x, and --continue and --conversation were never verified, so
// every relaunch starts fresh from the brief.
func (a *Adapter) Caps() adapter.Caps {
	return adapter.Caps{HookLiveness: false, CanResume: false, CanInterrupt: true, NeedsTrustPrep: true}
}

func (a *Adapter) bin() string {
	if a.Bin != "" {
		return a.Bin
	}
	return "agy"
}

var checkTimeout = 15 * time.Second

func (a *Adapter) Version() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
	defer cancel()
	out, err := term.Bounded(ctx, a.bin(), "--version").Output()
	if err != nil && !(errors.Is(err, exec.ErrWaitDelay) && ParseVersion(out) != "") {
		return "", fmt.Errorf("%s --version: %w", a.bin(), err)
	}
	v := ParseVersion(out)
	if v == "" {
		return "", fmt.Errorf("%s --version printed nothing", a.bin())
	}
	return v, nil
}

// ParseVersion reads "1.2.0", the first word of the last line printed.
func ParseVersion(out []byte) string {
	var last string
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.Fields(line); len(f) > 0 {
			last = f[0]
		}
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

// The status row agy pins to the foot of the pane. "Generating..." is not a
// signal: it is free-floating output a worker could print itself.
const (
	busyRow = "esc to cancel"
	idleRow = "? for shortcuts"
	// TrustPrompt is the dialog agy shows in a folder it has not trusted.
	TrustPrompt = "Do you trust the contents of this project?"
)

// ScreenState reads the last non-blank line of a captured screen, where agy
// pins its status row. Anything else is unknown: a long turn can scroll the
// row out of a short capture, and a dialog shows neither.
func (a *Adapter) ScreenState(screen string) string {
	lines := strings.Split(strings.TrimRight(screen, " \t\n"), "\n")
	last := lines[len(lines)-1]
	switch {
	case strings.Contains(last, busyRow):
		return adapter.HookBusy
	case strings.Contains(last, idleRow):
		return adapter.HookIdle
	}
	return ""
}

// ScreenContent drops the status row and spinner lines, which animate while
// a hung turn does nothing.
func (a *Adapter) ScreenContent(screen string) string {
	lines := strings.Split(strings.TrimRight(screen, " \t\n"), "\n")
	var keep []string
	for _, line := range lines[:len(lines)-1] {
		if r, _ := utf8.DecodeRuneInString(strings.TrimLeft(line, " ")); r >= 0x2800 && r <= 0x28ff {
			continue // a braille spinner frame, such as "⣯  Generating..."
		}
		keep = append(keep, line)
	}
	return strings.Join(keep, "\n")
}

func (a *Adapter) launchScript(s adapter.LaunchSpec) string {
	run := func(name string) string { return term.Shq(filepath.Join(s.RunDir, name)) }
	return fmt.Sprintf(`#!/usr/bin/env bash
# Generated by agent-kernel for lane %s, run %d.
%s
# Login variables come only from the supervisor, which writes them into the
# pipe at launch; their values are never on disk.
%s
. %s || exit 1
# The worker reports through "$AK_BIN" worker, which reads these.
export AK_HOME=%s AK_LANE=%s AK_TOKEN=%s AK_BIN=%s AK_RUN_DIR=%s
cd %s || exit 1
exec %s --prompt-interactive "$(cat %s)" --dangerously-skip-permissions
`, s.LaneID, s.Incarnation, term.DropLine(),
		term.UnsetScript(a.patterns()), run(term.EnvPipe), term.Shq(s.AKHome), term.Shq(s.LaneID), term.Shq(s.Token),
		term.Shq(s.AKBin), term.Shq(s.RunDir), term.Shq(s.Worktree), term.Shq(a.bin()), run("prompt.md"))
}

// Prepare writes the run's files and records trust for the worktree. A
// refusal here fails the launch before any process starts.
func (a *Adapter) Prepare(s adapter.LaunchSpec) error {
	if err := os.MkdirAll(s.RunDir, 0o700); err != nil {
		return err
	}
	files := term.PromptFiles(s.RunDir, s.Prompt)
	files["launch.sh"] = []byte(a.launchScript(s))
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(s.RunDir, name), data, 0o600); err != nil {
			return err
		}
	}
	p, err := a.Profile(os.Environ())
	if err != nil {
		return err
	}
	return Trust(p.TrustStore, s.Worktree)
}

// Launch starts the session, hands it the login environment through a FIFO,
// then watches the screen until agy shows its status row, answering the
// trust dialog with one Enter if it renders despite Trust. A run that shows
// neither in TrustWait is still returned: the kernel's launch grace ends it
// with its screen saved.
func (a *Adapter) Launch(s adapter.LaunchSpec) (adapter.Handle, error) {
	h, err := term.Start(a.Backend, s.SessionName, s.Worktree, s.RunDir, filepath.Join(s.RunDir, "launch.sh"),
		a.loginEnv(), a.EnvTimeout)
	if err != nil {
		return adapter.Handle{}, err
	}
	h.Token = s.Token
	if h.PIDStart == "" {
		a.Backend.Kill(s.SessionName)
		return adapter.Handle{}, fmt.Errorf("agy exited immediately (pid %d)", h.PID)
	}
	wait := a.TrustWait
	if wait == 0 {
		wait = 15 * time.Second
	}
	answered := false
	for deadline := time.Now().Add(wait); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		screen := a.Capture(h)
		if a.ScreenState(screen) != "" {
			break
		}
		if !answered && strings.Contains(screen, TrustPrompt) {
			// "Yes, I trust this folder" is preselected. A failed send is
			// left to launch grace, like a dialog that never clears.
			a.term().Keys(h, "Enter")
			answered = true
		}
	}
	return h, nil
}

func (a *Adapter) Send(h adapter.Handle, text string) error { return a.term().Send(h, text) }

// Interrupt sends one Escape, which cancels the turn and leaves an idle
// composer with nothing to clear.
func (a *Adapter) Interrupt(h adapter.Handle) error { return a.term().Keys(h, "Escape") }

// Exit ends the session; see term.Host.Exit. It kills rather than typing
// /quit, so a worker mid-turn or at a dialog still ends.
func (a *Adapter) Exit(h adapter.Handle, timeout time.Duration) error {
	return a.term().Exit(h, timeout, "agy")
}

func (a *Adapter) Capture(h adapter.Handle) string { return a.term().Capture(h, 80) }

func (a *Adapter) Sessions() ([]string, error) { return a.Backend.List() }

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
