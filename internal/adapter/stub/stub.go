// Package stub is a test adapter. Each launch starts a real `sleep` process
// to stand in for the harness, so the kernel's liveness checks run against a
// real pid, and calls Behave in a goroutine to play the worker.
package stub

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/proc"
)

type Run struct {
	Spec   adapter.LaunchSpec
	Handle adapter.Handle
	cmd    *exec.Cmd

	mu   sync.Mutex
	sent []string
}

// Crash kills the stand-in process without the kernel asking.
func (r *Run) Crash() { r.cmd.Process.Kill() }

func (r *Run) Sent() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.sent...)
}

var _ adapter.Adapter = (*Adapter)(nil)

type Adapter struct {
	Behave     func(*Run)
	Capability adapter.Caps
	Ver        string
	VerFails   int // how many Version calls fail before one succeeds
	PrepareErr error
	OnPrepare  func(adapter.LaunchSpec) // called by Prepare, if set
	LaunchErr  error
	ExitErr    error          // Exit records the handle and returns this
	Login      *adapter.Login // nil reports logged in
	// OnLogin, if set, answers CheckLoginContext in place of Login.
	OnLogin func(context.Context) adapter.Login
	// SkillsLogin is what CheckSkillsLogin reports; nil reports logged in.
	SkillsLogin *adapter.Login
	Screen      string // what Capture returns; "" means "stub screen"

	mu       sync.Mutex
	runs     map[string]*Run
	launches []*Run
	exits    []adapter.Handle
	tokens   map[string]string // by session name, failed launches too
	checks   map[string]int    // Version and CheckLogin calls
}

// Checks returns how many times Version and CheckLogin were called.
func (a *Adapter) Checks() (version, login int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.checks["version"], a.checks["login"]
}

func (a *Adapter) count(name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.checks == nil {
		a.checks = map[string]int{}
	}
	a.checks[name]++
}

// Exits returns every handle Exit was called with.
func (a *Adapter) Exits() []adapter.Handle {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]adapter.Handle(nil), a.exits...)
}

// Untokened returns the Exit handles for a session Launch was asked for that
// lack that launch's token, so the real Exit would leave the run's other
// processes running.
func (a *Adapter) Untokened() []adapter.Handle {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []adapter.Handle
	for _, h := range a.exits {
		if tok, ok := a.tokens[h.SessionName]; ok && h.Token != tok {
			out = append(out, h)
		}
	}
	return out
}

func (a *Adapter) Name() string       { return "stub" }
func (a *Adapter) Caps() adapter.Caps { return a.Capability }

func (a *Adapter) Version() (string, error) {
	a.count("version")
	a.mu.Lock()
	fail := a.VerFails > 0
	if fail {
		a.VerFails--
	}
	a.mu.Unlock()
	if fail {
		return "", errors.New("stub version read failed")
	}
	if a.Ver == "" {
		return "1.0.0", nil
	}
	return a.Ver, nil
}

func (a *Adapter) Verified(v string) bool { return v == "1.0.0" }

func (a *Adapter) Prepare(s adapter.LaunchSpec) error {
	if a.OnPrepare != nil {
		a.OnPrepare(s)
	}
	return a.PrepareErr
}

func (a *Adapter) CheckLogin() adapter.Login {
	a.count("login")
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.Login == nil {
		return adapter.Login{State: adapter.LoginOK, Detail: "stub"}
	}
	return *a.Login
}

func (a *Adapter) CheckLoginContext(ctx context.Context) adapter.Login {
	if a.OnLogin == nil {
		return a.CheckLogin()
	}
	a.count("login")
	return a.OnLogin(ctx)
}

func (a *Adapter) CheckSkillsLogin() adapter.Login {
	a.count("skills login")
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.SkillsLogin == nil {
		return adapter.Login{State: adapter.LoginOK, Detail: "stub"}
	}
	return *a.SkillsLogin
}

// SetLogin changes what CheckLogin reports.
func (a *Adapter) SetLogin(l *adapter.Login) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.Login = l
}

func (a *Adapter) Launch(s adapter.LaunchSpec) (adapter.Handle, error) {
	a.mu.Lock()
	if a.tokens == nil {
		a.tokens = map[string]string{}
	}
	a.tokens[s.SessionName] = s.Token
	a.mu.Unlock()
	if a.LaunchErr != nil {
		return adapter.Handle{}, a.LaunchErr
	}
	cmd := exec.Command("sleep", "3600")
	if err := cmd.Start(); err != nil {
		return adapter.Handle{}, err
	}
	go cmd.Wait() // reap, so a killed stand-in reads as gone
	h := adapter.Handle{SessionName: s.SessionName, PID: cmd.Process.Pid, PIDStart: proc.StartTime(cmd.Process.Pid)}
	r := &Run{Spec: s, Handle: h, cmd: cmd}
	a.mu.Lock()
	if a.runs == nil {
		a.runs = map[string]*Run{}
	}
	a.runs[s.SessionName] = r
	a.launches = append(a.launches, r)
	a.mu.Unlock()
	if a.Behave != nil {
		go a.Behave(r)
	}
	return h, nil
}

// Launches returns every run started so far, oldest first.
func (a *Adapter) Launches() []*Run {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]*Run(nil), a.launches...)
}

func (a *Adapter) run(name string) (*Run, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	r := a.runs[name]
	if r == nil {
		return nil, fmt.Errorf("no session %s", name)
	}
	return r, nil
}

func (a *Adapter) Send(h adapter.Handle, text string) error {
	r, err := a.run(h.SessionName)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.sent = append(r.sent, text)
	r.mu.Unlock()
	return nil
}

func (a *Adapter) Interrupt(h adapter.Handle) error { return a.Send(h, "<interrupt>") }

func (a *Adapter) Exit(h adapter.Handle, timeout time.Duration) error {
	a.mu.Lock()
	a.exits = append(a.exits, h)
	if a.ExitErr != nil {
		a.mu.Unlock()
		return a.ExitErr
	}
	r := a.runs[h.SessionName]
	delete(a.runs, h.SessionName)
	a.mu.Unlock()
	if r != nil {
		r.cmd.Process.Kill()
		h = r.Handle // the caller may know only the session name
	}
	if !proc.WaitGone(h.PID, h.PIDStart, timeout) {
		return fmt.Errorf("stub pid %d survived", h.PID)
	}
	return nil
}

func (a *Adapter) Capture(adapter.Handle) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.Screen != "" {
		return a.Screen
	}
	return "stub screen"
}

// LoginScreen matches a screen containing "LOGIN PROMPT".
func (a *Adapter) LoginScreen(screen string) (string, bool) {
	if strings.Contains(screen, "LOGIN PROMPT") {
		return "worker not logged in: login prompt on screen", true
	}
	return "", false
}

// StallScreen matches a screen containing "NO CREDENTIALS" after a stop with
// error "credentials".
func (a *Adapter) StallScreen(screen, stopError string) (string, bool) {
	if stopError == "credentials" && strings.Contains(screen, "NO CREDENTIALS") {
		return adapter.CredentialsNotLoaded + ": credentials error on screen", true
	}
	return "", false
}

// Sessions lists sessions whose stand-in process is alive, as a tmux session
// disappears when its process exits.
func (a *Adapter) Sessions() ([]string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for name, r := range a.runs {
		if proc.Alive(r.Handle.PID, r.Handle.PIDStart) {
			out = append(out, name)
		}
	}
	return out, nil
}

// Profile is empty: the stub keeps no login or config.
func (a *Adapter) Profile([]string) (adapter.Profile, error) { return adapter.Profile{}, nil }
