package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Hc runs sessions as terminals on a Herdr Core (hc) session of the kernel's
// own, the way Tmux uses a private socket. Every call pins HC_SESSION and
// strips the HC_* routing variables a caller inside an hc terminal inherits,
// so the kernel never reaches the user's default core. Terminals carry
// ak.home and ak.session labels, and every operation acts only on terminals
// with this kernel's ak.home.
type Hc struct {
	Bin     string // defaults to "hc"
	Session string // HC_SESSION of the kernel's core; never "default"
	// Socket pins HC_SOCKET. Empty lets hc derive it from Session.
	Socket string
	// Owner is the ak.home label value. Defaults to Session.
	Owner string
	// Env is added to hc's environment, such as a test lab's XDG dirs.
	Env []string
}

// hcNotFound is hc's exit code for an unknown terminal.
const hcNotFound = 3

var (
	hcAtom = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._-]*$`)
	// hc terminal names: 1-32 of a-z 0-9 - _.
	hcName = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)
	shSafe = regexp.MustCompile(`^[A-Za-z0-9._/=:@+-]+$`)
)

type hcTerm struct {
	Address string `json:"address"`
	Name    string `json:"name"`
	State   string `json:"state"`
	PID     int    `json:"pid"`
}

type hcError struct {
	Code int
	Kind string
	Msg  string
}

func (e *hcError) Error() string {
	return fmt.Sprintf("hc exit %d: %s: %s", e.Code, e.Kind, e.Msg)
}

func hcCode(err error) int {
	var he *hcError
	if errors.As(err, &he) {
		return he.Code
	}
	return 0
}

func (h Hc) Name() string { return "hc" }

func (h Hc) bin() string {
	if h.Bin != "" {
		return h.Bin
	}
	return "hc"
}

func (h Hc) owner() string {
	if h.Owner != "" {
		return h.Owner
	}
	return h.Session
}

func (h Hc) check() error {
	if h.Session == "" || h.Session == "default" || !hcAtom.MatchString(h.Session) {
		return fmt.Errorf("refusing hc session %q", h.Session)
	}
	return nil
}

// strippedHC are hc's routing variables. HC_SOCKET beats HC_SESSION in hc,
// and the HC_TERMINAL_* markers name the caller's own terminal and core.
var strippedHC = []string{"HC_SESSION", "HC_SOCKET", "HC_TERMINAL_ID", "HC_TERMINAL_SOCKET", "HC_SCOPE"}

func (h Hc) environ() []string {
	env := hcEnviron(h.Env)
	env = append(env, "HC_SESSION="+h.Session)
	if h.Socket != "" {
		env = append(env, "HC_SOCKET="+h.Socket)
	}
	return env
}

// hcEnviron is this process's environment without hc's routing variables,
// plus extra.
func hcEnviron(extra []string) []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		drop := false
		for _, s := range strippedHC {
			drop = drop || k == s
		}
		if !drop {
			env = append(env, kv)
		}
	}
	return append(env, extra...)
}

func (h Hc) run(args ...string) ([]byte, error) {
	if err := h.check(); err != nil {
		return nil, err
	}
	return runHc(exec.Command(h.bin(), args...), h.environ(), args[0])
}

// runHc runs an hc command with env and returns its output, or its refusal
// as an *hcError.
func runHc(cmd *exec.Cmd, env []string, sub string) ([]byte, error) {
	cmd.Env = env
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if err == nil {
		return out.Bytes(), nil
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return nil, fmt.Errorf("hc %s: %w", sub, err)
	}
	// Refusals come back as {"error":{"kind":...,"message":...}}.
	var body struct {
		Error struct{ Kind, Message string } `json:"error"`
	}
	msg := strings.TrimSpace(out.String() + " " + errb.String())
	if json.Unmarshal(bytes.TrimSpace(out.Bytes()), &body) == nil && body.Error.Kind != "" {
		return nil, &hcError{ee.ExitCode(), body.Error.Kind, body.Error.Message}
	}
	return nil, &hcError{ee.ExitCode(), sub, msg}
}

// getenv reads a variable as hc will see it.
func (h Hc) getenv(k string) string {
	for i := len(h.Env) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(h.Env[i], k+"="); ok {
			return v
		}
	}
	return os.Getenv(k)
}

// SocketPath is where the core listens: the pin, else hc's own layout
// (measured on hc 0.1.14 and 0.1.15).
func (h Hc) SocketPath() string {
	if h.Socket != "" {
		return h.Socket
	}
	return hcSocketPath(h.Session, h.getenv)
}

func hcSocketPath(session string, getenv func(string) string) string {
	if rt := getenv("XDG_RUNTIME_DIR"); rt != "" {
		return filepath.Join(rt, "herdr-core", session+".sock")
	}
	state := getenv("XDG_STATE_HOME")
	if state == "" {
		home, _ := os.UserHomeDir()
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "herdr-core", session, session+".sock")
}

// dialable reports whether a unix socket answers.
func dialable(path string) bool {
	c, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// up reports whether the core answers on its socket. hc starts a core on
// first contact, so reads and kills check this first and only Start may
// bring a core up.
func (h Hc) up() bool { return dialable(h.SocketPath()) }

// terms lists this kernel's terminals, optionally for one session name and
// including finished ones.
func (h Hc) terms(name string, all bool) ([]hcTerm, error) {
	args := []string{"ls", "--json", "--label", "ak.home=" + h.owner()}
	if name != "" {
		args = append(args, "--label", "ak.session="+name)
	}
	if all {
		args = append(args, "--all")
	}
	out, err := h.run(args...)
	if err != nil {
		return nil, err
	}
	var ls struct {
		Terminals []hcTerm `json:"terminals"`
	}
	if err := json.Unmarshal(out, &ls); err != nil {
		return nil, fmt.Errorf("hc ls printed %q: %w", out, err)
	}
	return ls.Terminals, nil
}

// address resolves a session name to one of this kernel's terminals,
// preferring a live one.
func (h Hc) address(name string, finishedOK bool) (string, error) {
	ts, err := h.terms(name, finishedOK)
	if err != nil {
		return "", err
	}
	for _, t := range ts {
		if t.State == "live" {
			return t.Address, nil
		}
	}
	if finishedOK && len(ts) > 0 {
		return ts[len(ts)-1].Address, nil
	}
	return "", fmt.Errorf("no hc terminal for session %s", name)
}

func (h Hc) Start(s Spec) (int, error) {
	if len(s.Argv) == 0 {
		return 0, errors.New("empty command")
	}
	if !hcName.MatchString(s.Name) {
		return 0, fmt.Errorf("session name %q is not a valid hc terminal name", s.Name)
	}
	// --no-parent and --no-notify keep the terminal independent of any hc
	// terminal the supervisor itself runs in. herdr.* labels let a Herdr
	// client bound to this core show the terminal.
	args := []string{"run", "--bg", "--json", "--no-parent", "--outlive-parent", "--no-notify", "--name", s.Name,
		"--label", "ak.home=" + h.owner(), "--label", "ak.session=" + s.Name,
		"--label", "herdr.space=" + h.owner(), "--label", "herdr.tab=" + s.Name}
	if s.Dir != "" {
		args = append(args, "--cwd", s.Dir)
	}
	out, err := h.run(append(append(args, "--"), s.Argv...)...)
	if err != nil {
		return 0, err
	}
	var t hcTerm
	if err := json.Unmarshal(out, &t); err != nil || t.Address == "" {
		return 0, fmt.Errorf("hc run printed %q", out)
	}
	if out, err = h.run("get", "--json", t.Address); err != nil {
		return 0, err
	}
	if err := json.Unmarshal(out, &t); err != nil || t.PID <= 0 {
		return 0, fmt.Errorf("hc get printed %q for the terminal pid", out)
	}
	return t.PID, nil
}

func (h Hc) Has(name string) bool {
	if !h.up() {
		return false
	}
	ts, err := h.terms(name, false)
	return err == nil && len(ts) > 0
}

func (h Hc) List() ([]string, error) {
	if err := h.check(); err != nil {
		return nil, err
	}
	if !h.up() {
		return nil, nil
	}
	ts, err := h.terms("", false)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, t := range ts {
		names = append(names, t.Name)
	}
	return names, nil
}

// Send pastes text and presses Enter in one call; hc waits for a person at
// the terminal to pause, so no settle delay is needed. A terminal blocked on a
// dialog refuses rather than being forced.
func (h Hc) Send(name, text string) error {
	addr, err := h.address(name, false)
	if err != nil {
		return err
	}
	text = strings.Join(strings.Fields(strings.ReplaceAll(text, "\n", " - ")), " ")
	_, err = h.run("send", "--json", addr, "--", text)
	return err
}

// hcKeys maps tmux key names onto hc's.
var hcKeys = map[string]string{"Escape": "esc", "Enter": "enter", "C-c": "ctrl+c", "C-u": "ctrl+u", "Up": "up",
	"Down": "down", "Tab": "tab"}

func (h Hc) Keys(name string, keys ...string) error {
	addr, err := h.address(name, false)
	if err != nil {
		return err
	}
	args := []string{"keys", "--json", addr, "--"}
	for _, k := range keys {
		if m, ok := hcKeys[k]; ok {
			k = m
		}
		args = append(args, k)
	}
	_, err = h.run(args...)
	return err
}

// Capture also reads a finished terminal: hc keeps its screen until removed.
func (h Hc) Capture(name string, lines int) (string, error) {
	addr, err := h.address(name, true)
	if err != nil {
		return "", err
	}
	out, err := h.run("read", "--lines", strconv.Itoa(lines), addr)
	return strings.TrimRight(string(out), "\n"), err
}

// Kill ends and removes every terminal of this kernel with the session name.
// hc's kill hangs up, then escalates.
func (h Hc) Kill(name string) error {
	if err := h.check(); err != nil {
		return err
	}
	if !h.up() {
		return nil
	}
	ts, err := h.terms(name, true)
	if err != nil {
		return err
	}
	for _, t := range ts {
		if t.State == "live" {
			if _, err := h.run("kill", "--json", t.Address); err != nil && hcCode(err) != hcNotFound {
				return err
			}
		}
		var rmErr error
		for i := 0; i < 20; i++ {
			if _, rmErr = h.run("rm", "--json", t.Address); rmErr == nil || hcCode(rmErr) == hcNotFound {
				rmErr = nil
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if rmErr != nil {
			return rmErr
		}
	}
	if ts, err = h.terms(name, true); err != nil {
		return err
	}
	if len(ts) > 0 {
		return fmt.Errorf("hc terminal %s for session %s survived kill", ts[0].Address, name)
	}
	return nil
}

func (h Hc) Attach(name string) string {
	argv := h.attachArgv(name, false)
	for i, a := range argv {
		argv[i] = shq(a)
	}
	return strings.Join(argv, " ")
}

// ObserveArgv is the argv of a watch-only attach to a session: it never
// types into the terminal or resizes it. With history above 0, hc first
// writes that many lines of the session's past output (main screen only),
// which land in the scrollback of the terminal the attach runs in. The
// routing variables of the hc terminal it runs in are dropped, so it
// reaches the kernel's core.
func (h Hc) ObserveArgv(name string, history int) []string {
	argv := h.attachArgv(name, true)
	if history > 0 {
		argv = append(argv[:len(argv)-1], "--history", strconv.Itoa(history), name)
	}
	return argv
}

func (h Hc) attachArgv(name string, observe bool) []string {
	argv := []string{"env", "-u", "HC_TERMINAL_ID", "-u", "HC_TERMINAL_SOCKET", "-u", "HC_SCOPE"}
	if h.Socket == "" {
		argv = append(argv, "-u", "HC_SOCKET")
	} else {
		argv = append(argv, "HC_SOCKET="+h.Socket)
	}
	argv = append(argv, h.Env...)
	argv = append(argv, "HC_SESSION="+h.Session, h.bin(), "attach")
	if observe {
		argv = append(argv, "--observe")
	}
	return append(argv, name)
}

// shq quotes s for a POSIX shell when it needs it.
func shq(s string) string {
	if shSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
