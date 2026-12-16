package worker

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/store"
)

func listen(t *testing.T, s *store.Store, dir, token string) *Broker {
	t.Helper()
	b, err := Listen(dir, s, token, func() int64 { return 5 })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	return b
}

// A relayed call does what the same call on the store does, for the token
// the broker serves and no other.
func TestRelay(t *testing.T) {
	s, l, r := setup(t)
	dir := t.TempDir()
	listen(t, s, dir, r.Token)
	k := Relay{RunDir: dir, Token: r.Token}

	id, err := k.Declare(Declaration{Kind: Complete, Note: "done"})
	if err != nil {
		t.Fatal(err)
	}
	if again, err := k.Declare(Declaration{Kind: Complete, Note: "again"}); err != nil || again != id {
		t.Fatalf("repeat complete: %d %v, want %d", again, err, id)
	}
	ev, err := store.GetEvent(s.DB, id)
	if err != nil || ev.Type != "worker.complete" || ev.RunID != r.ID || ev.Token != r.Token || ev.CreatedAt != 5 {
		t.Fatalf("event %+v %v", ev, err)
	}
	if _, err := k.Declare(Declaration{Kind: Blocked}); err == nil || err.Error() != "blocked needs a reason" {
		t.Fatalf("blocked without a reason: %v", err)
	}
	if _, err := k.Propose(Learning{Note: "Tests need Docker."}); err != nil {
		t.Fatal(err)
	}
	if id, err := k.Rule(Ruling{What: "kept v1", Why: "v2 is unreleased", Cost: "a port"}); err != nil {
		t.Fatal(err)
	} else if ev, _ := store.GetEvent(s.DB, id); ev.Type != "worker.ruling" {
		t.Fatalf("ruling event %+v", ev)
	}
	if _, err := k.Rule(Ruling{What: "kept v1"}); err == nil || !strings.Contains(err.Error(), "needs why") {
		t.Fatalf("ruling without why: %v", err)
	}
	if err := store.InsertMessage(s.DB, &store.Message{LaneID: l.ID, Text: "use hi", CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if ms, err := k.ReadMessages(); err != nil || len(ms) != 1 || ms[0].Text != "use hi" {
		t.Fatalf("read: %+v %v", ms, err)
	}
	if err := k.Hook("idle", "Stop", ""); err != nil {
		t.Fatal(err)
	}
	if role, err := k.Role(); err != nil || role.Review || role.Judge != nil {
		t.Fatalf("role: %+v %v", role, err)
	}

	l2 := &store.Lane{ID: "l2", Pack: "dev", State: "running"}
	if err := store.InsertLane(s.DB, l2); err != nil {
		t.Fatal(err)
	}
	other := newRun(t, s, l2, 2)
	for _, tok := range []string{other.Token, "", "nope"} {
		if _, err := (Relay{RunDir: dir, Token: tok}).Declare(Declaration{Kind: Progress, Note: "x"}); !errors.Is(err, ErrStale) {
			t.Fatalf("token %q on run %d's socket: %v", tok, r.ID, err)
		}
	}
	newRun(t, s, l, 3)
	if err := k.Hook("busy", "UserPromptSubmit", ""); !errors.Is(err, ErrStale) {
		t.Fatalf("replaced run: %v", err)
	}
}

// A run dir whose socket path is too long for a socket address still gets
// its broker, and Close removes the socket.
func TestRelayLongPath(t *testing.T) {
	s, _, r := setup(t)
	dir := filepath.Join(t.TempDir(), strings.Repeat("d", 60), strings.Repeat("e", 60))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	b := listen(t, s, dir, r.Token)
	if _, err := (Relay{RunDir: dir, Token: r.Token}).Declare(Declaration{Kind: Progress, Note: "x"}); err != nil {
		t.Fatal(err)
	}
	b.Close()
	if _, err := os.Lstat(filepath.Join(dir, SocketName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket after Close: %v", err)
	}
}

// With no supervisor, a call fails at once with Wait 0, and waits out a
// restart with a longer Wait.
func TestRelayWaits(t *testing.T) {
	s, _, r := setup(t)
	dir := t.TempDir()
	start := time.Now()
	if _, err := (Relay{RunDir: dir, Token: r.Token}).Declare(Declaration{Kind: Progress, Note: "x"}); err == nil ||
		!strings.Contains(err.Error(), "can't reach the supervisor") {
		t.Fatalf("no broker: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Wait 0 took %v", d)
	}
	go func() {
		time.Sleep(500 * time.Millisecond)
		b, err := Listen(dir, s, r.Token, nil)
		if err != nil {
			t.Error(err)
			return
		}
		t.Cleanup(b.Close)
	}()
	if _, err := (Relay{RunDir: dir, Token: r.Token, Wait: 10 * time.Second}).Declare(Declaration{Kind: Complete}); err != nil {
		t.Fatalf("through a restart: %v", err)
	}
}

// A run's worker gets ErrStale at once after its broker ends, without
// waiting for a supervisor. A new broker in the dir clears the mark.
func TestRelayEnded(t *testing.T) {
	s, _, r := setup(t)
	dir := t.TempDir()
	listen(t, s, dir, r.Token).End()
	k := Relay{RunDir: dir, Token: r.Token, Wait: 10 * time.Second}
	start := time.Now()
	if _, err := k.Declare(Declaration{Kind: Progress, Note: "x"}); !errors.Is(err, ErrStale) {
		t.Fatalf("after End: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v", d)
	}
	listen(t, s, dir, r.Token).Close()
	if _, err := os.Lstat(filepath.Join(dir, EndedName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ended mark after a new broker: %v", err)
	}
	k.Wait = 0
	if _, err := k.Declare(Declaration{Kind: Progress, Note: "x"}); errors.Is(err, ErrStale) || err == nil {
		t.Fatalf("no broker, no mark: %v", err)
	}
}

// The broker logs a hook report the store refused in the run dir, where the
// worker's ak used to.
func TestBrokerLogsHookErrors(t *testing.T) {
	s, _, r := setup(t)
	dir := t.TempDir()
	listen(t, s, dir, r.Token)
	k := Relay{RunDir: dir, Token: r.Token}
	s.Close()
	if err := k.Hook("idle", "Stop", ""); err == nil {
		t.Fatal("hook on a closed store")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "hook-errors.log")); !strings.Contains(string(b), "Stop: ") {
		t.Fatalf("hook-errors.log: %q", b)
	}
}
