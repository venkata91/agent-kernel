package session

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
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
// session, and in it only the attach panes it made: each carries pane
// options naming the kernel home (@ak-home) and a random id (@ak-id), so
// panes the user splits off and boards of other kernel homes sharing the
// session are left alone. A session named ak that lacks @ak-board is the
// user's, and the board leaves it alone.
type Board struct {
	// Socket is the user's tmux server (tmux -L Socket); "" is the server
	// plain tmux would use.
	Socket string
	// Private is the kernel's private tmux server, where workers run. Being
	// private to the kernel home, its name also marks the board's panes.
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

func (b Board) run(ctx context.Context, args ...string) (string, error) {
	timeout := b.Timeout
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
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

type boardPane struct{ id, nonce, lane, session string }

// panes lists the board's panes from this kernel home and the highest window
// index in its session; last is -1 when there is no session named ak.
func (b Board) panes(ctx context.Context) (panes []boardPane, last int, err error) {
	out, err := b.run(ctx, "list-panes", "-s", "-t", "="+BoardSession+":", "-F",
		"#{@ak-board}\t#{window_index}\t#{pane_id}\t#{@ak-home}\t#{@ak-id}\t#{@ak-lane}\t#{@ak-session}")
	if err != nil {
		if strings.Contains(err.Error(), "can't find session") {
			return nil, -1, nil
		}
		return nil, -1, err
	}
	last = -1
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 7 {
			continue
		}
		if f[0] != "1" {
			return nil, -1, ErrNotOurs
		}
		if i, err := strconv.Atoi(f[1]); err == nil && i > last {
			last = i
		}
		if f[3] == b.Private && f[4] != "" && f[5] != "" {
			panes = append(panes, boardPane{id: f[2], nonce: f[4], lane: f[5], session: f[6]})
		}
	}
	return panes, last, nil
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
// Cancelling ctx stops a tmux call in flight.
func (b Board) Sync(ctx context.Context, want []BoardWindow) (int, error) {
	panes, last, err := b.panes(ctx)
	if err != nil {
		return 0, err
	}
	have := map[[2]string]bool{}
	for _, p := range panes {
		have[[2]string{p.lane, p.session}] = true
	}
	var errs []error
	shown := 0
	for _, w := range want {
		if have[[2]string{w.Lane, w.Session}] {
			shown++
			continue
		}
		i, err := b.add(ctx, w, last)
		if err != nil {
			errs = append(errs, err)
			// The session may have come or gone, or the next index been
			// taken; read it again.
			if _, last, err = b.panes(ctx); err != nil {
				break
			}
			continue
		}
		last = max(last, i)
		shown++
	}
	// Removing after adding keeps the session alive when a relaunch
	// replaces a lane's only window.
	for _, p := range panes {
		if !slices.ContainsFunc(want, func(x BoardWindow) bool { return x.Lane == p.lane && x.Session == p.session }) {
			if err := b.kill(ctx, p); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return shown, errors.Join(errs...)
}

// kill ends one of the board's panes; tmux closes its window when no pane
// is left, and the session with its last window. Pane ids are reused once
// the server restarts, so the pane's random id is checked in the same tmux
// command as the kill: a pane that isn't the one listed stays.
func (b Board) kill(ctx context.Context, p boardPane) error {
	_, err := b.run(ctx, "if-shell", "-F", "-t", p.id, "#{==:#{@ak-id},"+p.nonce+"}", "kill-pane -t "+p.id)
	if err != nil && strings.Contains(err.Error(), "can't find pane") {
		return nil
	}
	return err
}

// add makes a window for w after index last, or the session when last is
// -1, and returns the window's index, which base-index decides for a new
// session.
func (b Board) add(ctx context.Context, w BoardWindow, last int) (int, error) {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return 0, err
	}
	// The attach pane's options are set in the same command queue that
	// makes it, so even a pane whose attach ends at once is never left
	// unmarked. They are pane options, so a pane the user splits off the
	// window carries none of them.
	opts := func(t string) []string {
		return []string{";", "set-option", "-p", "-t", t, "@ak-home", b.Private,
			";", "set-option", "-p", "-t", t, "@ak-id", hex.EncodeToString(nonce),
			";", "set-option", "-p", "-t", t, "@ak-lane", w.Lane,
			";", "set-option", "-p", "-t", t, "@ak-session", w.Session,
			// The pane closes when its attach ends, even if the user keeps
			// dead panes elsewhere.
			";", "set-option", "-p", "-t", t, "remain-on-exit", "off"}
	}
	if last < 0 {
		t := "=" + BoardSession + ":"
		return index(b.run(ctx, append([]string{"new-session", "-d", "-P", "-F", "#{window_index}", "-s", BoardSession,
			"-n", w.Name, b.command(w.Session), ";", "set-option", "-t", t, "@ak-board", "1"}, opts(t)...)...))
	}
	t := fmt.Sprintf("=%s:%d", BoardSession, last+1)
	return index(b.run(ctx, append([]string{"new-window", "-d", "-P", "-F", "#{window_index}", "-t", t, "-n", w.Name,
		b.command(w.Session)}, opts(t)...)...))
}

func index(out string, err error) (int, error) {
	if err != nil {
		return 0, err
	}
	i, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		return 0, fmt.Errorf("tmux printed window index %q", out)
	}
	return i, nil
}

// Clear removes every pane the board made from this kernel home; tmux ends
// a window with its last pane and the session with its last window.
func (b Board) Clear(ctx context.Context) error {
	_, err := b.Sync(ctx, nil)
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
