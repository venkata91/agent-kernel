package app

import (
	"context"

	"github.com/venkata91/agent-kernel/internal/store"
)

// Effect is one piece of external I/O that must happen once, such as a push
// or opening a PR. The effects table records the intent before the call, so
// after a crash the kernel can't tell whether the call happened. Find looks
// for its result; Do makes the call.
type Effect struct {
	Kind string
	Key  string // idempotency key, unique across lanes
	// Refind: a done effect is looked for again rather than trusted, for a
	// result that can change outside (a PR merged or closed since).
	Refind bool
	// Find returns the earlier result and true, or false when there is none.
	Find func(ctx context.Context) (Result, bool, error)
	Do   func(ctx context.Context) (Result, error)
}

// Result is what an effect produced, as the effects row stores it.
type Result struct {
	ExternalID string
	Detail     string
}

// RunEffect runs e for lane laneID: it records the intent, then calls Find,
// and Do only when Find finds nothing, and stores the result. A done effect
// returns its stored result without either, unless e.Refind.
func RunEffect(ctx context.Context, q store.Q, now int64, laneID string, e Effect) (Result, error) {
	eff, err := store.EnsureEffect(q, now, laneID, e.Kind, e.Key)
	if err != nil {
		return Result{}, err
	}
	if eff.Status == "done" && !e.Refind {
		return Result{ExternalID: eff.ExternalID, Detail: eff.Detail}, nil
	}
	res, found, err := e.Find(ctx)
	if err != nil {
		return Result{}, err
	}
	if !found {
		if res, err = e.Do(ctx); err != nil {
			return Result{}, err
		}
	}
	return res, store.FinishEffect(q, now, eff.ID, "done", res.ExternalID, res.Detail)
}
