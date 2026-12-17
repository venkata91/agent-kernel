package supervisor

import (
	"context"
	"os"
	"testing"
	"time"
)

// A worktree still being made doesn't hold up the tick. Its lane holds a
// slot and launches on a later tick, and a cancel in the meantime stops it.
func TestLaunchPrepOffTick(t *testing.T) {
	e := newEnv(t, hooked, func(c *Config) { c.MaxLive, c.PrepWait = 2, 10*time.Millisecond })
	release := e.release()
	e.sv.beforePrep = func(ctx context.Context, _ string) {
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	tick := func() {
		t.Helper()
		errc := make(chan error, 1)
		go func() { errc <- e.sv.Tick() }()
		select {
		case err := <-errc:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the tick waited for a worktree")
		}
	}
	ids := []string{e.submit("a"), e.submit("b"), e.submit("c")}
	tick()
	e.launches(0)
	// Two lanes take the slots, a and b, and c waits.
	var held []string
	var c string
	for _, id := range ids {
		if e.sv.preps[id] != nil {
			held = append(held, id)
		} else {
			c = id
		}
	}
	if len(held) != 2 {
		t.Fatalf("preps %v, want 2", e.sv.preps)
	}
	a, b := held[0], held[1]

	if _, err := Send(e.sv.S, e.clk.Now(), CmdCancel, b, Command{}); err != nil {
		t.Fatal(err)
	}
	tick()
	if l := e.want(b, "cancelled"); HasWorktree(l) {
		t.Fatalf("cancelled lane has a worktree at %s", l.Worktree)
	}
	if e.sv.preps[c] == nil {
		t.Fatal("c did not take b's slot")
	}

	e.unblock(release)
	for _, j := range e.sv.preps {
		<-j.done
	}
	tick()
	e.launches(2)
	for _, id := range []string{a, c} {
		l := e.want(id, "running")
		if _, err := os.Stat(l.Worktree); err != nil || l.WorktreeState != "present" {
			t.Fatalf("lane %s worktree %q: %v", id, l.WorktreeState, err)
		}
	}
}
