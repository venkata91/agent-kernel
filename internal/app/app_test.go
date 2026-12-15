package app

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
)

// Every step row is a kernel transition in the lane table, and a step from a
// state with no row is refused rather than guessed.
func TestStepTable(t *testing.T) {
	for _, s := range steps {
		ev, err := Transition(s.kind, s.from)
		if err != nil || ev != s.ev {
			t.Fatalf("%s from %s: %q %v", s.kind, s.from, ev, err)
		}
		if _, err := lane.Next(s.from, s.ev, lane.Kernel); err != nil {
			t.Fatalf("%s from %s: %v", s.kind, s.from, err)
		}
	}
	if ev, err := Transition(Wait, lane.Running); ev != "" || err != nil {
		t.Fatalf("wait: %q %v", ev, err)
	}
	for _, c := range []struct {
		k    StepKind
		from lane.State
	}{{Done, lane.Running}, {Close, lane.Following}, {Ask, lane.Verifying}, {BackToWorker, lane.Done}, {"bogus", lane.Verifying}} {
		if ev, err := Transition(c.k, c.from); err == nil {
			t.Fatalf("%s from %s gave %q", c.k, c.from, ev)
		}
	}
}

// fakeEffect counts its calls. Find finds the result once Do has run, as a
// remote does after a push that landed.
type fakeEffect struct {
	finds, dos int
	landed     bool
	doErr      error
}

func (f *fakeEffect) effect(key string, refind bool) Effect {
	return Effect{Kind: "push", Key: key, Refind: refind,
		Find: func(context.Context) (Result, bool, error) {
			f.finds++
			if f.landed {
				return Result{ExternalID: "sha"}, true, nil
			}
			return Result{}, false, nil
		},
		Do: func(context.Context) (Result, error) {
			f.dos++
			f.landed = true
			if f.doErr != nil {
				return Result{}, f.doErr
			}
			return Result{ExternalID: "sha", Detail: "pushed"}, nil
		}}
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "ak.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func effectRow(t *testing.T, s *store.Store, key string) store.Effect {
	t.Helper()
	effs, err := store.LaneEffects(s.DB, "l1")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range effs {
		if e.IdemKey == key {
			return e
		}
	}
	t.Fatalf("no effect %s in %+v", key, effs)
	return store.Effect{}
}

func TestRunEffect(t *testing.T) {
	ctx := context.Background()
	t.Run("first run looks, then does", func(t *testing.T) {
		s, f := openStore(t), &fakeEffect{}
		res, err := RunEffect(ctx, s.DB, 1, "l1", f.effect("k", false))
		if err != nil || res.ExternalID != "sha" || f.finds != 1 || f.dos != 1 {
			t.Fatalf("%+v %v; %d finds, %d dos", res, err, f.finds, f.dos)
		}
		if e := effectRow(t, s, "k"); e.Status != "done" || e.ExternalID != "sha" || e.Detail != "pushed" {
			t.Fatalf("row %+v", e)
		}
	})
	// A crash after Do but before the result was stored leaves the intent;
	// the retry finds the result and does not do it again.
	t.Run("retry after a lost result finds it", func(t *testing.T) {
		s, f := openStore(t), &fakeEffect{doErr: errors.New("killed")}
		if _, err := RunEffect(ctx, s.DB, 1, "l1", f.effect("k", false)); err == nil {
			t.Fatal("no error")
		}
		if e := effectRow(t, s, "k"); e.Status != "intent" {
			t.Fatalf("row %+v", e)
		}
		res, err := RunEffect(ctx, s.DB, 2, "l1", f.effect("k", false))
		if err != nil || res.ExternalID != "sha" || f.finds != 2 || f.dos != 1 {
			t.Fatalf("%+v %v; %d finds, %d dos", res, err, f.finds, f.dos)
		}
		if e := effectRow(t, s, "k"); e.Status != "done" || e.ExternalID != "sha" {
			t.Fatalf("row %+v", e)
		}
	})
	t.Run("done is trusted", func(t *testing.T) {
		s, f := openStore(t), &fakeEffect{}
		RunEffect(ctx, s.DB, 1, "l1", f.effect("k", false))
		res, err := RunEffect(ctx, s.DB, 2, "l1", f.effect("k", false))
		if err != nil || res != (Result{ExternalID: "sha", Detail: "pushed"}) || f.finds != 1 || f.dos != 1 {
			t.Fatalf("%+v %v; %d finds, %d dos", res, err, f.finds, f.dos)
		}
	})
	t.Run("refind looks again", func(t *testing.T) {
		s, f := openStore(t), &fakeEffect{}
		RunEffect(ctx, s.DB, 1, "l1", f.effect("k", true))
		f.landed = false // gone since, as a PR closed outside
		if _, err := RunEffect(ctx, s.DB, 2, "l1", f.effect("k", true)); err != nil || f.finds != 2 || f.dos != 2 {
			t.Fatalf("%v; %d finds, %d dos", err, f.finds, f.dos)
		}
	})
	t.Run("a find error does nothing", func(t *testing.T) {
		s := openStore(t)
		dos := 0
		e := Effect{Kind: "pr", Key: "k",
			Find: func(context.Context) (Result, bool, error) { return Result{}, false, errors.New("forge down") },
			Do:   func(context.Context) (Result, error) { dos++; return Result{}, nil }}
		if _, err := RunEffect(ctx, s.DB, 1, "l1", e); err == nil || dos != 0 {
			t.Fatalf("%v, %d dos", err, dos)
		}
		if row := effectRow(t, s, "k"); row.Status != "intent" {
			t.Fatalf("row %+v", row)
		}
	})
}
