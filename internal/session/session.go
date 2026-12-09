// Package session hosts harness processes. Adapters launch harnesses through a
// Backend, so the harness (what runs) and the host (where it runs) vary
// independently. Backends are tmux and Herdr Core (hc).
package session

import (
	"bytes"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

type Spec struct {
	Name string
	Dir  string
	Argv []string
}

type Backend interface {
	Name() string
	// Start runs Argv in a new detached session and returns the pid of its
	// top process.
	Start(Spec) (pid int, err error)
	Has(name string) bool
	List() ([]string, error)
	// Send types text and presses Enter. Newlines are flattened, because a
	// newline in a TUI composer may submit early.
	Send(name, text string) error
	Keys(name string, keys ...string) error
	Capture(name string, lines int) (string, error)
	Kill(name string) error
	// Attach is a shell command a person can run to watch or take over the
	// session.
	Attach(name string) string
}

// Tmux runs sessions on a private tmux server (tmux -L Socket), so the kernel
// never touches the user's own tmux sessions.
type Tmux struct {
	Socket string
	// Settle is the pause between typing and Enter; TUIs can drop an Enter
	// that arrives in the same read as pasted text.
	Settle time.Duration
}

func (t Tmux) Name() string { return "tmux" }

func (t Tmux) run(args ...string) (string, error) {
	cmd := exec.Command("tmux", append([]string{"-L", t.Socket}, args...)...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("tmux %s: %v: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimRight(out.String(), "\n"), nil
}

func (t Tmux) Start(s Spec) (int, error) {
	if len(s.Argv) == 0 {
		return 0, errors.New("empty command")
	}
	// remain-on-exit keeps a pane whose process exited, so the kernel can
	// still capture why it exited; Kill removes it. The options are set in
	// the same queue as new-session, so even an instant exit is kept.
	// An empty remain-on-exit-format (tmux 3.3+) stops tmux writing its
	// "Pane is dead" line on the pane's bottom row, far below a short screen's
	// last lines; -q lets older tmux go on without it.
	args := []string{"start-server", ";", "set-option", "-g", "remain-on-exit", "on", ";",
		"set-option", "-gq", "remain-on-exit-format", "", ";",
		"new-session", "-d", "-s", s.Name, "-x", "200", "-y", "50", "-P", "-F", "#{pane_pid}"}
	if s.Dir != "" {
		// tmux expands formats in -c, so #(...) in a path would run.
		args = append(args, "-c", strings.ReplaceAll(s.Dir, "#", "##"))
	}
	out, err := t.run(append(append(args, "--"), s.Argv...)...)
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		return 0, fmt.Errorf("tmux printed %q for the pane pid", out)
	}
	return pid, nil
}

// target pins an exact session name; a bare name is a prefix match in tmux.
func target(name string) string { return "=" + name + ":" }

// Has and List include sessions whose process exited: they stay until Kill,
// so reconcile still finds and kills a dead session no run owns.
func (t Tmux) Has(name string) bool {
	_, err := t.run("has-session", "-t", "="+name)
	return err == nil
}

func (t Tmux) List() ([]string, error) {
	out, err := t.run("list-sessions", "-F", "#{session_name}")
	if err != nil {
		// No server means no sessions.
		if strings.Contains(err.Error(), "no server running") || strings.Contains(err.Error(), "error connecting") {
			return nil, nil
		}
		return nil, err
	}
	if out == "" {
		return nil, nil
	}
	return strings.Split(out, "\n"), nil
}

func (t Tmux) Send(name, text string) error {
	text = strings.Join(strings.Fields(strings.ReplaceAll(text, "\n", " - ")), " ")
	if _, err := t.run("send-keys", "-t", target(name), "-l", "--", text); err != nil {
		return err
	}
	settle := t.Settle
	if settle == 0 {
		settle = 300 * time.Millisecond
	}
	time.Sleep(settle)
	_, err := t.run("send-keys", "-t", target(name), "Enter")
	return err
}

func (t Tmux) Keys(name string, keys ...string) error {
	_, err := t.run(append([]string{"send-keys", "-t", target(name)}, keys...)...)
	return err
}

func (t Tmux) Capture(name string, lines int) (string, error) {
	return t.run("capture-pane", "-p", "-t", target(name), "-S", strconv.Itoa(-lines))
}

func (t Tmux) Attach(name string) string {
	return fmt.Sprintf("tmux -L %s attach -t '=%s'", t.Socket, name)
}

func (t Tmux) Kill(name string) error {
	if !t.Has(name) {
		return nil
	}
	_, err := t.run("kill-session", "-t", "="+name)
	return err
}
