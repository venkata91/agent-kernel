package app

import (
	"github.com/venkata91/agent-kernel/internal/store"
)

// Decision is one of the kernel's judge decisions, as a policy sees it.
type Decision struct {
	EventID    int64 // the kernel.decide event
	Run        int64 // the run it was raised for
	Lane       *Lane
	Class      string
	Source     string // the source that raised it, or "" for the kernel
	PRURL      string
	Head       string
	Occurrence string
	Deadline   int64
}

// Subject is what a decision is about, read again when it settles.
type Subject interface {
	// Stale says why the decision no longer needs one, or "". The change it
	// returns, if any, is what runs instead.
	Stale(eventID int64) (string, Change, error)
	// Refuse names the hard rule v breaks, and how, or returns "".
	Refuse(v *store.Verdict) (rule, why string, err error)
	// Act applies v. Any I/O runs here, before the change it returns.
	Act(eventID int64, v *store.Verdict) (string, Change, error)
	// Fallback applies the class's fallback. v is the verdict that wasn't
	// applied, or nil.
	Fallback(eventID int64, v *store.Verdict) (string, Change, error)
}

// JudgePolicy is an app's handling of one decision class. The kernel's judge
// runs the tiers and settles; the policy decides what the rule tier says and
// what a verdict does.
type JudgePolicy struct {
	// Class is the class it handles; "" handles every class from Source.
	Class string
	// Source is the source whose decisions it handles: "" for the kernel's
	// own, or one of the app's sources.
	Source string
	// Rule is the deterministic first tier: a verdict and true, or false to
	// leave the decision to the next tier. Nil leaves every decision to it.
	Rule func(d Decision) (store.Verdict, bool, error)
	// Subject is what settles the decision. Nil means the class never
	// settles: its verdict only shows to the captain.
	Subject func(d Decision) (Subject, error)
}
