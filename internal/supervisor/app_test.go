package supervisor

import (
	"testing"

	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// The app's I/O runs before its Change commits. A supervisor that dies
// between the two, after the delivery pushed and opened its PR but before the
// lane's step committed, leaves the event to retry: the next supervisor
// delivers again, its Find sees the PR, and the step commits once.
func TestAppHookDiesBeforeCommit(t *testing.T) {
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	r := e.runOf(id)
	e.commit(r, "a.txt")
	if _, err := e.sv.S.DB.Exec(`CREATE TRIGGER die BEFORE INSERT ON audit WHEN NEW.action = 'verify_pass'
		BEGIN SELECT RAISE(ABORT, 'died before commit'); END`); err != nil {
		t.Fatal(err)
	}
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	l := e.want(id, "verifying")
	if e.fg.opened() != 1 || l.PRURL != "" {
		t.Fatalf("before the crash: %d PRs, lane PR %q", e.fg.opened(), l.PRURL)
	}

	if _, err := e.sv.S.DB.Exec(`DROP TRIGGER die`); err != nil {
		t.Fatal(err)
	}
	e.reopen()
	e.clk.Add(10)
	e.tick()
	l = e.want(id, "done")
	if l.PRURL != "https://example.invalid/pull/1" || e.fg.opened() != 1 {
		t.Fatalf("lane %+v, %d PRs opened", l, e.fg.opened())
	}
	log, _ := store.AuditLog(e.sv.S.DB, id, 100)
	passes := 0
	for _, a := range log {
		if a.Action == "verify_pass" {
			passes++
		}
	}
	if passes != 1 {
		t.Fatalf("%d verify_pass rows: %+v", passes, log)
	}
}
