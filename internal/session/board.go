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
// session, and in it only the attach panes it made. It knows those by their
// start command, which carries AK_BOARD=<home>/<random id>/<lane>/<session>:
// tmux fixes it when it makes the pane, before any hook of the user's runs,
// so panes the user splits off, or a hook adds, and boards of other kernel
// homes sharing the session are left alone. A session named ak that lacks
// @ak-board is the user's, and the board leaves it alone.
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
	// Backend is the session backend the run is on, tmux or hc. The tmux
	// board shows tmux runs only.
	Backend string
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
		// A server that is shutting down can still take the connection and
		// then exit under it.
		if strings.Contains(msg, "no server running") || strings.Contains(msg, "error connecting") ||
			strings.Contains(msg, "server exited unexpectedly") {
			return "", ErrNoServer
		}
		return "", fmt.Errorf("tmux %s: %v: %s", strings.Join(args, " "), err, msg)
	}
	return strings.TrimRight(out.String(), "\n"), nil
}

type boardPane struct{ id, nonce, lane, session string }

// boardMark is the mark in the start command of a board pane.
var boardMark = regexp.MustCompile(`AK_BOARD=([A-Za-z0-9._-]+)/([0-9a-f]{32})/([A-Za-z0-9._-]+)/([A-Za-z0-9._-]+)`)

// safeMark is what a home, lane or session must be to go in a mark, and in
// the tmux commands that carry it.
var safeMark = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// panes lists the board's panes from this kernel home and the highest window
// index in its session; last is -1 when there is no session named ak.
func (b Board) panes(ctx context.Context) (panes []boardPane, last int, err error) {
	out, err := b.run(ctx, "list-panes", "-s", "-t", "="+BoardSession+":", "-F",
		"#{@ak-board}\t#{window_index}\t#{pane_id}\t#{pane_start_command}")
	if err != nil {
		if strings.Contains(err.Error(), "can't find session") {
			return nil, -1, nil
		}
		return nil, -1, err
	}
	last = -1
	for _, line := range strings.Split(out, "\n") {
		f := strings.SplitN(line, "\t", 4)
		if len(f) != 4 {
			continue
		}
		if f[0] != "1" {
			return nil, -1, ErrNotOurs
		}
		if i, err := strconv.Atoi(f[1]); err == nil && i > last {
			last = i
		}
		if m := boardMark.FindStringSubmatch(f[3]); m != nil && m[1] == b.Private {
			panes = append(panes, boardPane{id: f[2], nonce: m[2], lane: m[3], session: m[4]})
		}
	}
	return panes, last, nil
}

// command is the shell command of a board pane for w, carrying mark.
func (b Board) command(w BoardWindow, mark string) string {
	if b.Cmd != nil {
		return "env AK_BOARD=" + mark + " " + b.Cmd(w.Session)
	}
	// -r is read-only and ignore-size; TMUX is unset so tmux allows the
	// nested client.
	return fmt.Sprintf("env -u TMUX AK_BOARD=%s tmux -L %s attach -r -t '=%s'", mark, b.Private, w.Session)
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
// the server restarts, so the pane's mark is checked in the same tmux
// command as the kill: a pane that isn't the one listed stays.
func (b Board) kill(ctx context.Context, p boardPane) error {
	_, err := b.run(ctx, "if-shell", "-F", "-t", p.id,
		"#{m:*AK_BOARD="+b.Private+"/"+p.nonce+"/*,#{pane_start_command}}", "kill-pane -t "+p.id)
	if err != nil && strings.Contains(err.Error(), "can't find pane") {
		return nil
	}
	return err
}

// errSessionGone means the session named ak changed after the board listed
// it, so the board added nothing.
var errSessionGone = errors.New("tmux session " + BoardSession + " changed while the board updated it")

// add makes a window for w after index last, or the session when last is
// -1, and returns the window's index, which base-index decides for a new
// session.
func (b Board) add(ctx context.Context, w BoardWindow, last int) (int, error) {
	for _, v := range []string{b.Private, w.Lane, w.Session, w.Name} {
		if !safeMark.MatchString(v) {
			return 0, fmt.Errorf("can't show %q on the board", v)
		}
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return 0, err
	}
	cmd := b.command(w, b.Private+"/"+hex.EncodeToString(nonce)+"/"+w.Lane+"/"+w.Session)
	if last < 0 {
		// new-session fails if a session named ak appeared meanwhile.
		// The window closes when its attach ends, even if the user keeps
		// dead panes elsewhere.
		t := "=" + BoardSession + ":"
		return index(b.run(ctx, "new-session", "-d", "-P", "-F", "#{window_index}", "-s", BoardSession, "-n", w.Name, cmd,
			";", "set-option", "-t", t, "@ak-board", "1",
			";", "set-option", "-w", "-t", t+"^", "remain-on-exit", "off"))
	}
	// The session is checked for the board's mark in the same tmux command
	// that adds the window, so a session named ak that replaced the board's
	// gets nothing.
	t := fmt.Sprintf("=%s:%d", BoardSession, last+1)
	add := fmt.Sprintf("new-window -d -P -F '#{window_index}' -t %s -n %s %s ; set-option -w -t %[1]s remain-on-exit off",
		t, w.Name, tmuxQuote(cmd))
	out, err := b.run(ctx, "if-shell", "-F", "-t", "="+BoardSession+":", "#{==:#{@ak-board},1}", add)
	if err == nil && out == "" {
		return 0, errSessionGone
	}
	return index(out, err)
}

// tmuxQuote quotes s as one argument in a tmux command string.
func tmuxQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`).Replace(s) + `"`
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
