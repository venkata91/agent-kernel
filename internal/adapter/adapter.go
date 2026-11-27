// Package adapter defines what the kernel needs from a harness (Claude Code,
// later others). Capabilities are declared, not assumed, and the session
// host is a separate session.Backend.
package adapter

import (
	"errors"
	"time"
)

type Caps struct {
	// HookLiveness: the harness reports busy and idle through hooks, so the
	// kernel can run its idle and launch-grace checks.
	HookLiveness bool
	// CanResume: a relaunch can continue the previous harness session.
	CanResume bool
	// CanInterrupt: the current turn can be stopped without ending the session.
	CanInterrupt bool
	// NeedsTrustPrep: the harness asks before working in a new directory, so
	// trust must be recorded before launch.
	NeedsTrustPrep bool
}

type LaunchSpec struct {
	LaneID      string
	Incarnation int
	Token       string
	Worktree    string
	// RunDir is private to this run, for generated config, logs and captures.
	RunDir      string
	SessionName string
	Prompt      string
	// HarnessSessionID names the harness session; with Resume set it is the
	// earlier session to continue.
	HarnessSessionID string
	Resume           bool
	AKBin            string
	AKHome           string
}

// Handle identifies a live run. The kernel persists it in the runs table, so
// it must be rebuildable from the database after a kernel restart.
type Handle struct {
	// Backend names the session backend the run was started on; empty means
	// the adapter's current one.
	Backend     string
	SessionName string
	PID         int
	PIDStart    string
}

type Adapter interface {
	Name() string
	Caps() Caps
	// Version reports the installed harness version.
	Version() (string, error)
	// Verified reports whether a version is inside the range this adapter was
	// tested against.
	Verified(version string) bool
	// Prepare does pre-launch work that can be refused (trust, config).
	Prepare(LaunchSpec) error
	Launch(LaunchSpec) (Handle, error)
	// Send types a message to the worker, such as a nudge.
	Send(h Handle, text string) error
	Interrupt(h Handle) error
	// Exit ends the session and returns only once the harness process is
	// confirmed gone. It never touches the worktree.
	Exit(h Handle, timeout time.Duration) error
	// Capture returns the tail of the session's screen, for diagnosis.
	Capture(h Handle) string
	// Sessions lists live session names this adapter owns on its current
	// backend, for reconcile.
	Sessions() ([]string, error)
}

var ErrUnsupported = errors.New("not supported by this adapter")

// HookKinds are the kernel's harness-neutral hook events. An adapter maps its
// harness's hook names onto these.
const (
	HookBusy     = "busy"     // a turn started
	HookActivity = "activity" // a tool call finished
	HookIdle     = "idle"     // the turn ended and the harness waits for input
	HookExiting  = "exiting"  // the harness session is ending
)
