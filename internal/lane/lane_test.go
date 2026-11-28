package lane

import (
	"errors"
	"testing"
)

func TestTableRowsResolve(t *testing.T) {
	for _, r := range Table {
		got, err := Next(r.From, r.Event, r.Actor)
		if err != nil {
			t.Fatalf("%v: %v", r, err)
		}
		if got != r {
			t.Fatalf("Next(%q,%q,%q) = %v, want %v", r.From, r.Event, r.Actor, got, r)
		}
		if (r.To == Parked) != (r.Reason != "") {
			t.Errorf("%v: park reason must be set exactly when To is parked", r)
		}
	}
}

func TestTableHasNoDuplicateKeys(t *testing.T) {
	seen := map[[3]string]bool{}
	for _, r := range Table {
		k := [3]string{string(r.From), string(r.Event), string(r.Actor)}
		if seen[k] {
			t.Errorf("duplicate rule for %v", k)
		}
		seen[k] = true
	}
}

// Every (state, event, actor) combination outside the table must be rejected.
func TestEverythingElseRejected(t *testing.T) {
	legal := map[[3]string]bool{}
	for _, r := range Table {
		legal[[3]string{string(r.From), string(r.Event), string(r.Actor)}] = true
	}
	checked := 0
	for _, s := range States {
		for _, e := range Events {
			for _, a := range Actors {
				if legal[[3]string{string(s), string(e), string(a)}] {
					continue
				}
				_, err := Next(s, e, a)
				var inv *InvalidError
				if !errors.As(err, &inv) {
					t.Fatalf("Next(%q,%q,%q) = %v, want InvalidError", s, e, a, err)
				}
				checked++
			}
		}
	}
	if checked == 0 {
		t.Fatal("no illegal combinations checked")
	}
}

func TestEveryStateReachableAndHandled(t *testing.T) {
	in, out := map[State]bool{}, map[State]bool{}
	for _, r := range Table {
		in[r.To] = true
		out[r.From] = true
	}
	for _, s := range States {
		if s != None && !in[s] {
			t.Errorf("state %q is unreachable", s)
		}
		if s != Closed && !out[s] {
			t.Errorf("state %q has no way out", s)
		}
	}
	if out[Closed] {
		t.Error("closed must be final")
	}
}

func TestFailureOutcomes(t *testing.T) {
	// The review asked for an explicit failed outcome reachable from every
	// active phase.
	for _, c := range []struct {
		from  State
		ev    Event
		actor Actor
	}{
		{Queued, LaunchRefused, Kernel},
		{Running, Fail, Worker},
		{Running, RunLostFinal, Kernel},
		{Running, HarnessFailed, Kernel},
		{Verifying, VerifyRejectFinal, Kernel},
	} {
		r, err := Next(c.from, c.ev, c.actor)
		if err != nil || r.To != Failed {
			t.Errorf("%s+%s: got %v %v, want failed", c.from, c.ev, r.To, err)
		}
	}
}

func TestActorMatters(t *testing.T) {
	if _, err := Next(Running, Complete, Captain); err == nil {
		t.Error("captain must not be able to complete on the worker's behalf")
	}
	if _, err := Next(Running, Cancel, Worker); err == nil {
		t.Error("worker must not be able to cancel its own lane")
	}
}

// A lane can end done without a delivery: a report lane on its findings, and a
// dev lane once the kernel confirms the worker's no-change complete.
func TestDoneWithoutDelivery(t *testing.T) {
	for _, c := range []struct {
		from  State
		ev    Event
		actor Actor
	}{
		{Running, Report, Worker},
		{Verifying, NoChange, Kernel},
	} {
		r, err := Next(c.from, c.ev, c.actor)
		if err != nil || r.To != Done {
			t.Errorf("%s+%s: got %v %v, want done", c.from, c.ev, r.To, err)
		}
	}
	if _, err := Next(Running, NoChange, Kernel); err == nil {
		t.Error("no_change must come from verifying, after the kernel checks the worktree")
	}
	if _, err := Next(Running, Report, Captain); err == nil {
		t.Error("captain must not be able to report on the worker's behalf")
	}
}

func TestParseKind(t *testing.T) {
	for in, want := range map[string]string{"": KindDev, "dev": KindDev, "report": KindReport} {
		if got, err := ParseKind(in); err != nil || got != want {
			t.Errorf("ParseKind(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := ParseKind("scout"); err == nil {
		t.Error("unknown kind accepted")
	}
}
