package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// BoardSession is the session the board keeps on the user's tmux server.
const BoardSession = "ak"

// Board mirrors live worker sessions into the user's own tmux server: a
// session named ak with one window per live run, each a read-only attach to
// the run's session on the kernel's private server. It touches only that
// session, and only windows it marked with @ak-lane; a session named ak that
// lacks @ak-board is the user's, and the board leaves it alone.
type Board struct {
	// Socket is the user's tmux server (tmux -L Socket); "" is the server
	// plain tmux would use.
	Socket string
	// Private is the kernel's private tmux server, where workers run.
	Private string
	// Timeout bounds each tmux call (default 5s).
	Timeout time.Duration
	// Cmd, if set, is the shell command a window runs for a session, in
	// place of the read-only attach. Tests use it.
	Cmd func(session string) string
}

// BoardWindow is one window the board should show.
type BoardWindow struct {
	Lane    string
	Session string
	Name    string
}

var (
	// ErrNoServer means the user's tmux server isn't running. The board
	// doesn't start one.
	ErrNoServer = errors.New("your tmux server isn't running")
	// ErrNotOurs means a session named ak that the kernel didn't create is
	// in the way.
	ErrNotOurs = errors.New("a tmux session named " + BoardSession + " that agent-kernel didn't create is in the way")
)

func (b Board) run(args ...string) (string, error) {
	timeout := b.Timeout
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	// -N: never start the user's server, even with new-session, should it
	// stop between one call and the next.
	global := []string{"-N"}
	if b.Socket != "" {
		global = append(global, "-L", b.Socket)
	}
	args = append(global, args...)
	cmd := exec.CommandContext(ctx, "tmux", args...)
	cmd.WaitDelay = time.Second
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if strings.Contains(msg, "no server running") || strings.Contains(msg, "error connecting") {
			return "", ErrNoServer
		}
		return "", fmt.Errorf("tmux %s: %v: %s", strings.Join(args, " "), err, msg)
	}
	return strings.TrimRight(out.String(), "\n"), nil
}

type boardWin struct{ id, lane, session string }

// windows lists the board's windows and the highest window index in its
// session; last is -1 when there is no session named ak.
func (b Board) windows() (wins []boardWin, last int, err error) {
	out, err := b.run("list-windows", "-t", "="+BoardSession+":", "-F",
		"#{@ak-board}\t#{window_index}\t#{window_id}\t#{@ak-lane}\t#{@ak-session}")
	if err != nil {
		if strings.Contains(err.Error(), "can't find session") {
			return nil, -1, nil
		}
		return nil, -1, err
	}
	last = -1
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 5 {
			continue
		}
		if f[0] != "1" {
			return nil, -1, ErrNotOurs
		}
		if i, err := strconv.Atoi(f[1]); err == nil && i > last {
			last = i
		}
		if f[3] != "" {
			wins = append(wins, boardWin{id: f[2], lane: f[3], session: f[4]})
		}
	}
	return wins, last, nil
}

func (b Board) command(session string) string {
	if b.Cmd != nil {
		return b.Cmd(session)
	}
	// -r is read-only and ignore-size; TMUX is unset so tmux allows the
	// nested client.
	return fmt.Sprintf("env -u TMUX tmux -L %s attach -r -t '=%s'", b.Private, session)
}

// Sync makes the board show exactly want: it adds missing windows, then
// removes the ones it made that are no longer wanted. With want empty it
// makes no session. It returns the number of windows the board shows.
func (b Board) Sync(want []BoardWindow) (int, error) {
	wins, last, err := b.windows()
	if err != nil {
		return 0, err
	}
	have := map[[2]string]bool{}
	for _, w := range wins {
		have[[2]string{w.lane, w.session}] = true
	}
	var errs []error
	shown := 0
	for _, w := range want {
		if have[[2]string{w.Lane, w.Session}] {
			shown++
			continue
		}
		if err := b.add(w, last); err != nil {
			errs = append(errs, err)
			if last < 0 {
				// The session may or may not exist now; read it again.
				if _, last, err = b.windows(); err != nil {
					break
				}
			}
			continue
		}
		last++
		shown++
	}
	// Removing after adding keeps the session alive when a relaunch
	// replaces a lane's only window.
	for _, w := range wins {
		if !slices.ContainsFunc(want, func(x BoardWindow) bool { return x.Lane == w.lane && x.Session == w.session }) {
			if _, err := b.run("kill-window", "-t", w.id); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return shown, errors.Join(errs...)
}

func (b Board) add(w BoardWindow, last int) error {
	// The window's options are set in the same command queue that makes it,
	// so even a window whose attach ends at once is never left unmarked.
	opts := func(t string) []string {
		return []string{";", "set-option", "-w", "-t", t, "@ak-lane", w.Lane,
			";", "set-option", "-w", "-t", t, "@ak-session", w.Session,
			// The window closes when its attach ends, even if the user keeps
			// dead panes elsewhere.
			";", "set-option", "-w", "-t", t, "remain-on-exit", "off"}
	}
	if last < 0 {
		t := "=" + BoardSession + ":"
		_, err := b.run(append([]string{"new-session", "-d", "-s", BoardSession, "-n", w.Name, b.command(w.Session),
			";", "set-option", "-t", t, "@ak-board", "1"}, opts(t)...)...)
		return err
	}
	t := fmt.Sprintf("=%s:%d", BoardSession, last+1)
	_, err := b.run(append([]string{"new-window", "-d", "-t", t, "-n", w.Name, b.command(w.Session)}, opts(t)...)...)
	return err
}

// Clear removes every window the board made; tmux ends the session with
// its last window.
func (b Board) Clear() error {
	_, err := b.Sync(nil)
	if errors.Is(err, ErrNoServer) || errors.Is(err, ErrNotOurs) {
		return nil
	}
	return err
}

var unsafeName = regexp.MustCompile(`[^a-z0-9]+`)

// BoardName is a lane's window name: the lane id and a short, sanitized
// title.
func BoardName(laneID, title string) string {
	t := strings.Trim(unsafeName.ReplaceAllString(strings.ToLower(title), "-"), "-")
	if len(t) > 20 {
		t = strings.TrimRight(t[:20], "-")
	}
	id := unsafeName.ReplaceAllString(strings.ToLower(laneID), "-")
	if t == "" {
		return id
	}
	return id + "-" + t
}
