package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// HerdrSpace is the herdr.space label of the Herdr board's viewers: the
// Herdr app groups them in a space of that name.
const HerdrSpace = "agent-kernel"

// HerdrDefault is the hc session of the user's own core, the one plain hc
// reaches and the Herdr app shows.
const HerdrDefault = "default"

// Herdr mirrors live workers into the user's own hc core, so the Herdr app
// shows them: one viewer terminal per live run, each a read-only attach to
// the run's session. It never reaches the kernel's private core with hc
// calls, and it touches only viewers it made: terminals labelled
// ak.home=Home with an ak.view label, checked on each terminal before it is
// killed. A viewer also carries ak.run, the session it shows, so a relaunch
// that replaces a lane's run replaces its viewer.
type Herdr struct {
	Bin string // defaults to "hc"
	// Socket pins HC_SOCKET of the user's core. Empty is the socket of hc
	// session default, where plain hc goes.
	Socket string
	// Env is added to hc's environment, such as a test lab's XDG dirs.
	Env []string
	// Home is the ak.home label value, the kernel home's tag.
	Home string
	// Private is the kernel's private tmux server, for runs on tmux.
	Private string
	// Kernel is the kernel's own core, for runs on hc. A zero Session means
	// runs on hc get no viewer.
	Kernel Hc
	// History is how many lines of a run on hc a viewer writes into its
	// scrollback when it starts: 0 is DefaultHistory, below 0 none. A run
	// on tmux gets none, since a read-only tmux client can't scroll.
	History int
	// Timeout bounds each hc call (default 5s).
	Timeout time.Duration
	// Settle is how long after adding viewers Sync looks again for the ones
	// that ended at once (default 1s).
	Settle time.Duration
}

// DefaultHistory is the scrollback lines a viewer of a run on hc starts
// with, unless Herdr.History says otherwise.
const DefaultHistory = 10000

// HistoryLines is how many lines of scrollback a viewer of a run on hc
// starts with, 0 for none.
func (h Herdr) HistoryLines() int {
	switch {
	case h.History == 0:
		return DefaultHistory
	case h.History < 0:
		return 0
	}
	return h.History
}

// ErrNoCore means the user's hc core isn't running. The board doesn't
// start one.
var ErrNoCore = errors.New("your hc core isn't running")

func (h Herdr) bin() string {
	if h.Bin != "" {
		return h.Bin
	}
	return "hc"
}

// SocketPath is where the user's core listens.
func (h Herdr) SocketPath() string {
	if h.Socket != "" {
		return h.Socket
	}
	return hcSocketPath(HerdrDefault, Hc{Env: h.Env}.getenv)
}

// check refuses a Herdr board that would reach the kernel's own core, by
// path or through an alias such as a symlink.
func (h Herdr) check() error {
	if !hcAtom.MatchString(h.Home) {
		return fmt.Errorf("refusing ak.home %q", h.Home)
	}
	if h.Kernel.Session != "" && samePath(h.SocketPath(), h.Kernel.SocketPath()) {
		return fmt.Errorf("the Herdr board's core %s is the kernel's own", h.SocketPath())
	}
	return nil
}

// samePath reports whether two paths name one file: equal once made
// absolute and clean, or the same file on disk.
func samePath(a, b string) bool {
	if aa, err := filepath.Abs(a); err == nil {
		a = aa
	}
	if bb, err := filepath.Abs(b); err == nil {
		b = bb
	}
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	return err == nil && os.SameFile(fa, fb)
}

// coreUp reports whether a core answers on the socket at path. Only a
// socket that isn't there, or that nothing listens on, means no core: any
// other dial error, such as a timeout or running out of file descriptors,
// is returned, since it proves nothing.
func coreUp(path string) (bool, error) {
	c, err := net.DialTimeout("unix", path, time.Second)
	if err == nil {
		c.Close()
		return true, nil
	}
	if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) {
		return false, nil
	}
	return false, fmt.Errorf("reaching hc core %s: %w", path, err)
}

// run makes one hc call on the user's core. hc starts a core on first
// contact, so the core is checked before every call, not once per sync:
// that leaves only the moment between the check and the call for a core
// the user stops to be started again.
func (h Herdr) run(ctx context.Context, args ...string) ([]byte, error) {
	switch up, err := coreUp(h.SocketPath()); {
	case err != nil:
		return nil, err
	case !up:
		return nil, ErrNoCore
	}
	timeout := h.Timeout
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, h.bin(), args...)
	cmd.WaitDelay = time.Second
	// The socket checked is the socket hc uses.
	env := append(hcEnviron(h.Env), "HC_SESSION="+HerdrDefault, "HC_SOCKET="+h.SocketPath())
	out, err := runHc(cmd, env, args[0])
	if err != nil && ctx.Err() != nil {
		return nil, fmt.Errorf("hc %s: %w", args[0], ctx.Err())
	}
	return out, err
}

type herdrViewer struct{ address, lane, run string }

// viewers lists the live viewers this kernel home made on the user's core.
// hc ls prints no labels, so each terminal's labels are read with hc get.
func (h Herdr) viewers(ctx context.Context) ([]herdrViewer, error) {
	out, err := h.run(ctx, "ls", "--json", "--label", "ak.home="+h.Home, "--label", "herdr.space="+HerdrSpace)
	if err != nil {
		return nil, err
	}
	var ls struct {
		Terminals []hcTerm `json:"terminals"`
	}
	if err := json.Unmarshal(out, &ls); err != nil {
		return nil, fmt.Errorf("hc ls printed %q: %w", out, err)
	}
	var vs []herdrViewer
	for _, t := range ls.Terminals {
		if t.State != "live" {
			continue
		}
		v, ok, err := h.viewer(ctx, t.Address)
		if err != nil {
			return nil, err
		}
		if ok {
			vs = append(vs, v)
		}
	}
	return vs, nil
}

// viewer reads one terminal's labels, and reports whether it is a live
// viewer this kernel home made.
func (h Herdr) viewer(ctx context.Context, address string) (herdrViewer, bool, error) {
	out, err := h.run(ctx, "get", "--json", address)
	if hcCode(err) == hcNotFound {
		return herdrViewer{}, false, nil
	}
	if err != nil {
		return herdrViewer{}, false, err
	}
	var t struct {
		State  string            `json:"state"`
		Labels map[string]string `json:"labels"`
	}
	if err := json.Unmarshal(out, &t); err != nil {
		return herdrViewer{}, false, fmt.Errorf("hc get printed %q: %w", out, err)
	}
	if t.State != "live" || t.Labels["ak.home"] != h.Home || t.Labels["ak.view"] == "" {
		return herdrViewer{}, false, nil
	}
	return herdrViewer{address: address, lane: t.Labels["ak.view"], run: t.Labels["ak.run"]}, true, nil
}

// argv is the read-only attach a viewer of w runs.
func (h Herdr) argv(w BoardWindow) ([]string, error) {
	switch w.Backend {
	case "tmux":
		if h.Private == "" {
			return nil, errors.New("no private tmux server to show")
		}
		// -r is read-only and ignore-size. TMUX is unset so tmux allows the
		// nested client when Herdr itself runs inside tmux. A read-only
		// client can't enter copy mode, so this viewer can't scroll back.
		// The viewer runs in the user's core's environment, not the
		// supervisor's, so it gets the socket's path (-S) as the supervisor
		// finds it, not a name (-L) its own TMUX_TMPDIR would resolve.
		return []string{"env", "-u", "TMUX", "tmux", "-S", tmuxSocketPath(h.Private), "attach", "-r", "-t",
			"=" + w.Session}, nil
	case "hc":
		if h.Kernel.Session == "" {
			return nil, errors.New("no kernel hc core to show")
		}
		history := h.HistoryLines()
		// Pinned to the socket the supervisor finds, for the same reason.
		k := h.Kernel
		k.Socket = k.SocketPath()
		return k.ObserveArgv(w.Session, history), nil
	}
	return nil, fmt.Errorf("can't show a %q session", w.Backend)
}

// add starts a viewer of w on the user's core.
func (h Herdr) add(ctx context.Context, w BoardWindow) error {
	for _, v := range []string{w.Lane, w.Session, w.Name} {
		if !safeMark.MatchString(v) {
			return fmt.Errorf("can't show %q on the board", v)
		}
	}
	name := "ak-" + w.Lane
	if !hcName.MatchString(name) {
		return fmt.Errorf("can't name a viewer %q", name)
	}
	argv, err := h.argv(w)
	if err != nil {
		return fmt.Errorf("%s: %w", w.Lane, err)
	}
	if w.Backend == "hc" {
		// hc attach starts a core on first contact too: a viewer must never
		// bring up the kernel's.
		switch up, err := coreUp(h.Kernel.SocketPath()); {
		case err != nil:
			return fmt.Errorf("%s: %w", w.Lane, err)
		case !up:
			return fmt.Errorf("%s: the kernel's hc core isn't running", w.Lane)
		}
	}
	// --no-parent, --outlive-parent and --no-notify keep the viewer apart
	// from any hc terminal the supervisor runs in. --rm removes it once its
	// attach ends, as it does when the run's session goes.
	args := []string{"run", "--bg", "--json", "--no-parent", "--outlive-parent", "--rm", "--no-notify",
		"--name", name}
	if home, err := os.UserHomeDir(); err == nil {
		args = append(args, "--cwd", home)
	}
	args = append(args, "--label", "herdr.space="+HerdrSpace, "--label", "herdr.tab="+w.Name,
		"--label", "ak.home="+h.Home, "--label", "ak.view="+w.Lane, "--label", "ak.run="+w.Session, "--")
	_, err = h.run(ctx, append(args, argv...)...)
	var he *hcError
	if errors.As(err, &he) && he.Kind == "name_taken" {
		return fmt.Errorf("a terminal named %s that agent-kernel didn't make is in the way on your hc core", name)
	}
	return err
}

// kill ends a viewer. Its labels are read again first, so a terminal that
// is no longer this home's viewer stays. With --rm, hc removes it as it
// ends.
func (h Herdr) kill(ctx context.Context, v herdrViewer) error {
	cur, ok, err := h.viewer(ctx, v.address)
	if err != nil || !ok || cur != v {
		return err
	}
	if _, err := h.run(ctx, "kill", "--json", v.address); err != nil && hcCode(err) != hcNotFound {
		return err
	}
	return nil
}

// Sync makes the user's core show exactly want: it removes the viewers it
// made that are no longer wanted, then adds the missing ones. Removing
// first frees the name ak-<lane> when a relaunch replaces a lane's run. It
// returns the number of viewers shown. Cancelling ctx stops an hc call in
// flight.
func (h Herdr) Sync(ctx context.Context, want []BoardWindow) (int, error) {
	if err := h.check(); err != nil {
		return 0, err
	}
	vs, err := h.viewers(ctx)
	if err != nil {
		return 0, err
	}
	var errs []error
	have := map[[2]string]bool{}
	for _, v := range vs {
		key := [2]string{v.lane, v.run}
		wanted := false
		for _, w := range want {
			wanted = wanted || (w.Lane == v.lane && w.Session == v.run)
		}
		if wanted && !have[key] {
			have[key] = true
			continue
		}
		if err := h.kill(ctx, v); err != nil {
			errs = append(errs, err)
		}
	}
	shown := 0
	var added []BoardWindow
	for _, w := range want {
		if have[[2]string{w.Lane, w.Session}] {
			shown++
			continue
		}
		if err := h.add(ctx, w); err != nil {
			errs = append(errs, err)
			continue
		}
		added = append(added, w)
	}
	if len(added) > 0 {
		// hc run --bg returns once the viewer starts, and --rm removes one
		// whose attach fails at once, so look again for the ones that stayed.
		n, err := h.settled(ctx, added)
		shown += n
		if err != nil {
			errs = append(errs, err)
		}
	}
	return shown, errors.Join(errs...)
}

// settled waits Settle, then counts the viewers in added still running, and
// reports the ones that ended.
func (h Herdr) settled(ctx context.Context, added []BoardWindow) (int, error) {
	settle := h.Settle
	if settle == 0 {
		settle = time.Second
	}
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-time.After(settle):
	}
	vs, err := h.viewers(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	var gone []string
	for _, w := range added {
		if slices.ContainsFunc(vs, func(v herdrViewer) bool { return v.lane == w.Lane && v.run == w.Session }) {
			n++
		} else {
			gone = append(gone, w.Lane)
		}
	}
	if len(gone) > 0 {
		return n, fmt.Errorf("the viewer of %s ended at once: check that tmux and hc are on your hc core's PATH "+
			"and the worker's session is up", strings.Join(gone, ", "))
	}
	return n, nil
}

// tmuxSocketPath is where tmux -L name puts its socket, as tmux finds it
// in this process's environment.
func tmuxSocketPath(name string) string {
	dir := os.Getenv("TMUX_TMPDIR")
	if dir == "" {
		dir = "/tmp"
	}
	return filepath.Join(dir, fmt.Sprintf("tmux-%d", os.Getuid()), name)
}

// Clear removes every viewer the board made from this kernel home. A core
// that isn't running has none.
func (h Herdr) Clear(ctx context.Context) error {
	_, err := h.Sync(ctx, nil)
	if errors.Is(err, ErrNoCore) {
		return nil
	}
	return err
}
