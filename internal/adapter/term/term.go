// Package term is the session plumbing shared by adapters whose harness is a
// TUI in a session backend: routing a run to the backend it started on,
// handing login variables over a FIFO, ending the session, and checking that
// a directory is one the kernel may trust.
package term

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/gitenv"
	"github.com/venkata91/agent-kernel/internal/proc"
	"github.com/venkata91/agent-kernel/internal/session"
)

// Host is where an adapter's runs live: Backend for new runs, Others for runs
// an earlier supervisor started on another backend.
type Host struct {
	Backend session.Backend
	Others  []session.Backend
}

// For is the backend a handle's session lives on, or nil if unknown.
func (o Host) For(h adapter.Handle) session.Backend {
	if h.Backend == "" || h.Backend == o.Backend.Name() {
		return o.Backend
	}
	for _, b := range o.Others {
		if b.Name() == h.Backend {
			return b
		}
	}
	return nil
}

func (o Host) Of(h adapter.Handle) (session.Backend, error) {
	if b := o.For(h); b != nil {
		return b, nil
	}
	return nil, fmt.Errorf("session %s is on unknown backend %q", h.SessionName, h.Backend)
}

func (o Host) Send(h adapter.Handle, text string) error {
	b, err := o.Of(h)
	if err != nil {
		return err
	}
	return b.Send(h.SessionName, text)
}

func (o Host) Keys(h adapter.Handle, keys ...string) error {
	b, err := o.Of(h)
	if err != nil {
		return err
	}
	return b.Keys(h.SessionName, keys...)
}

func (o Host) Capture(h adapter.Handle, lines int) string {
	b, err := o.Of(h)
	if err != nil {
		return err.Error()
	}
	out, _ := b.Capture(h.SessionName, lines)
	return out
}

// Exit closes the session (SIGHUP to the pane), then escalates to SIGTERM and
// SIGKILL on the process group while the leader is verifiably the same
// process. A session on an unknown backend gets the signals only. With no
// recorded pid, a session on a known backend must be gone afterwards. Then it
// ends every process still carrying the run's token: Claude Code starts each
// Bash tool shell in a session of its own, so the pane's SIGHUP and the
// group signals miss anything a worker ran, as do setsid and nohup. what
// names the harness in errors.
func (o Host) Exit(h adapter.Handle, timeout time.Duration, what string) error {
	err := o.exitLeader(h, timeout, what)
	if h.Token != "" {
		left := proc.Kill(func() []proc.P { return proc.WithEnv(adapter.TokenEnv, h.Token) }, timeout/3)
		if len(left) > 0 {
			s := make([]string, len(left))
			for i, p := range left {
				s[i] = p.String()
			}
			err = errors.Join(err, fmt.Errorf("run processes still alive after SIGKILL: %s", strings.Join(s, ", ")))
		}
	}
	return err
}

func (o Host) exitLeader(h adapter.Handle, timeout time.Duration, what string) error {
	step := timeout / 3
	if b := o.For(h); b != nil {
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
	return fmt.Errorf("%s pid %d still alive after SIGKILL", what, h.PID)
}

// EnvPipe is the FIFO in a run dir that a launch script sources its login
// variables from.
const EnvPipe = "env.pipe"

// Start runs launchScript on b as session name in dir, and writes env (as
// "K=V") into the run dir's EnvPipe once the script opens it, so the values
// pass through the kernel's pipe buffer and never reach disk. On a failed
// handover the session is killed.
func Start(b session.Backend, name, dir, runDir, launchScript string, env []string, timeout time.Duration) (adapter.Handle, error) {
	pipe := filepath.Join(runDir, EnvPipe)
	os.Remove(pipe)
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		return adapter.Handle{}, fmt.Errorf("env pipe: %w", err)
	}
	defer os.Remove(pipe)
	pid, err := b.Start(session.Spec{Name: name, Dir: dir, Argv: []string{"bash", launchScript}})
	if err != nil {
		return adapter.Handle{}, err
	}
	if timeout == 0 {
		timeout = 20 * time.Second
	}
	if err := SendEnv(pipe, ExportScript(env), pid, timeout); err != nil {
		b.Kill(name)
		return adapter.Handle{}, err
	}
	return adapter.Handle{Backend: b.Name(), SessionName: name, PID: pid, PIDStart: proc.StartTime(pid)}, nil
}

// UnsetScript removes inherited variables that patterns name. A session
// server keeps the environment of whoever started it, which may be an older
// supervisor's or a shell's.
func UnsetScript(patterns []string) string {
	return fmt.Sprintf(`for v in $(compgen -e); do case $v in %s) unset "$v" ;; esac; done`, strings.Join(patterns, "|"))
}

// ExportScript is the shell text a launch script sources from the env pipe.
func ExportScript(env []string) []byte {
	var b strings.Builder
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		fmt.Fprintf(&b, "export %s=%s\n", k, Shq(v))
	}
	return []byte(b.String())
}

// SendEnv writes data to the FIFO at path once a reader opens it. It gives
// up when the reader's process is gone or timeout passes.
func SendEnv(path string, data []byte, pid int, timeout time.Duration) error {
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

// LinkedWorktree returns dir's resolved path if it is the top of a linked git
// worktree. Anything else (a primary checkout, a subdirectory, a plain
// directory) is refused, so the kernel only ever trusts the directories it
// created.
func LinkedWorktree(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	cmd := exec.Command("git", "-C", real, "rev-parse", "--show-toplevel", "--absolute-git-dir", "--git-common-dir")
	cmd.Env = gitenv.Without(os.Environ(), gitenv.RepoVars())
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s is not a git worktree: %w", real, err)
	}
	f := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(f) != 3 {
		return "", fmt.Errorf("unexpected rev-parse output for %s", real)
	}
	common := f[2]
	if !filepath.IsAbs(common) {
		common = filepath.Join(real, common)
	}
	top, _ := filepath.EvalSymlinks(f[0])
	gitDir, _ := filepath.EvalSymlinks(f[1])
	common, _ = filepath.EvalSymlinks(common)
	if top != real {
		return "", fmt.Errorf("%s is not the top of its worktree (%s)", real, top)
	}
	if gitDir == common {
		return "", fmt.Errorf("%s is a primary checkout, not a linked worktree", real)
	}
	return real, nil
}

// RunWorkDir returns dir's resolved path if it is the "work" dir of runDir,
// and runDir is under akHome/runs: the empty dir the kernel makes for a run
// that holds no worktree, a judge's.
func RunWorkDir(akHome, runDir, dir string) (string, error) {
	if akHome == "" {
		return "", fmt.Errorf("%s: no AK_HOME to check it against", dir)
	}
	resolve := func(p string) (string, error) {
		abs, err := filepath.Abs(p)
		if err != nil {
			return "", err
		}
		return filepath.EvalSymlinks(abs)
	}
	runs, err := resolve(filepath.Join(akHome, "runs"))
	if err != nil {
		return "", err
	}
	run, err := resolve(runDir)
	if err != nil {
		return "", err
	}
	real, err := resolve(dir)
	if err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(runs, run); err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("%s is not a run dir under %s", run, runs)
	}
	if real != filepath.Join(run, "work") {
		return "", fmt.Errorf("%s is not the work dir of run %s", real, run)
	}
	if fi, err := os.Stat(real); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("%s is not a directory", real)
	}
	return real, nil
}

// MaxArgPrompt is the longest prompt passed on the command line.
const MaxArgPrompt = 100 << 10

// PromptFiles returns the run-dir files for a brief passed as one argv string
// read from prompt.md. Linux refuses an argv string over 128 KiB
// (MAX_ARG_STRLEN): the exec fails and the session ends with no screen. So a
// longer brief goes in brief.md, and prompt.md points the worker at it.
func PromptFiles(runDir, prompt string) map[string][]byte {
	if len(prompt) <= MaxArgPrompt {
		return map[string][]byte{"prompt.md": []byte(prompt)}
	}
	brief := filepath.Join(runDir, "brief.md")
	return map[string][]byte{"brief.md": []byte(prompt), "prompt.md": []byte(fmt.Sprintf(
		"Your brief is too long for the command line, so it is in %s. "+
			"Read all of that file, in parts if it is too long for one read, before doing anything else: "+
			"it is your task and your instructions, exactly as if it were this message.", brief))}
}

// ResolveBin returns the absolute path of bin, a name on PATH or a path, so
// every launch runs that file whatever PATH the session has.
func ResolveBin(bin string) (string, error) {
	p, err := exec.LookPath(bin)
	if err != nil {
		return "", err
	}
	return filepath.Abs(p)
}

// Bounded makes a timeout kill cmd's whole process group and stop waiting for
// output. A launcher's children (installers, a login flow) hold stdout open,
// so killing only the direct child would leave Wait blocked on them.
func Bounded(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	return cmd
}

// Shq quotes s for a POSIX shell.
func Shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
