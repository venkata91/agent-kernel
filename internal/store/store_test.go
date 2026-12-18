package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "ak.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func insert(t *testing.T, s *Store, now int64, key string) int64 {
	t.Helper()
	id, _, err := InsertEvent(s.DB, now, NewEvent{Source: "captain", Type: "x", DedupKey: key})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestWALAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ak.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var mode string
	if err := s.DB.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode = %q, %v", mode, err)
	}
	insert(t, s, 1, "a")
	s.Close()
	s, err = Open(path) // schema apply is idempotent
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if evs, _ := ListEvents(s.DB, "", "", 10); len(evs) != 1 {
		t.Fatalf("got %d events after reopen", len(evs))
	}
}

func TestDedup(t *testing.T) {
	s := open(t)
	id1, ins1, err := InsertEvent(s.DB, 1, NewEvent{Source: "captain", Type: "submit", DedupKey: "k"})
	if err != nil || !ins1 {
		t.Fatal(ins1, err)
	}
	id2, ins2, err := InsertEvent(s.DB, 2, NewEvent{Source: "captain", Type: "submit", DedupKey: "k"})
	if err != nil || ins2 || id2 != id1 {
		t.Fatalf("duplicate insert: id=%d inserted=%v err=%v", id2, ins2, err)
	}
	if _, _, err := InsertEvent(s.DB, 1, NewEvent{Source: "captain", Type: "x"}); err == nil {
		t.Fatal("empty dedup key accepted")
	}
}

func TestClaimOrderAndAck(t *testing.T) {
	s := open(t)
	a := insert(t, s, 10, "a")
	b := insert(t, s, 10, "b")
	e, err := Claim(s.DB, "w1", 10, 30)
	if err != nil || e == nil || e.ID != a || e.Attempts != 1 {
		t.Fatalf("first claim: %+v %v", e, err)
	}
	e2, _ := Claim(s.DB, "w1", 10, 30)
	if e2 == nil || e2.ID != b {
		t.Fatalf("second claim: %+v", e2)
	}
	if e3, _ := Claim(s.DB, "w1", 10, 30); e3 != nil {
		t.Fatalf("claimed a claimed event: %+v", e3)
	}
	if err := Ack(s.DB, a, "w1", 11, "applied"); err != nil {
		t.Fatal(err)
	}
	got, _ := GetEvent(s.DB, a)
	if got.Status != "done" || got.Result != "applied" {
		t.Fatalf("after ack: %+v", got)
	}
	if err := Ack(s.DB, b, "someone-else", 11, "applied"); !errors.Is(err, ErrClaimLost) {
		t.Fatalf("ack by non-owner: %v", err)
	}
}

func TestNotYetAvailable(t *testing.T) {
	s := open(t)
	insert(t, s, 100, "future")
	if e, _ := Claim(s.DB, "w", 99, 30); e != nil {
		t.Fatal("claimed an event before available_at")
	}
}

func TestDeferKeepsRetryBudgetAndOwnership(t *testing.T) {
	s := open(t)
	id := insert(t, s, 10, "deferred")
	if _, err := Claim(s.DB, "owner", 10, 30); err != nil {
		t.Fatal(err)
	}
	if err := Defer(s.DB, id, "other", 20); !errors.Is(err, ErrClaimLost) {
		t.Fatalf("foreign owner deferred the event: %v", err)
	}
	if err := Defer(s.DB, id, "owner", 20); err != nil {
		t.Fatal(err)
	}
	if ev, err := Claim(s.DB, "owner", 19, 30); err != nil || ev != nil {
		t.Fatalf("claimed before the wait ended: %+v: %v", ev, err)
	}
	if ev, err := Claim(s.DB, "next", 20, 30); err != nil || ev == nil || ev.ID != id || ev.Attempts != 1 {
		t.Fatalf("waiting spent a retry: %+v: %v", ev, err)
	}
	if err := Defer(s.DB, id, "owner", 30); !errors.Is(err, ErrClaimLost) {
		t.Fatalf("old owner deferred a new claim: %v", err)
	}
}

func TestVisibilityTimeoutReclaim(t *testing.T) {
	s := open(t)
	id := insert(t, s, 0, "a")
	if e, _ := Claim(s.DB, "dead-supervisor", 0, 30); e == nil {
		t.Fatal("no claim")
	}
	if e, _ := Claim(s.DB, "new", 29, 30); e != nil {
		t.Fatal("reclaimed before the visibility timeout")
	}
	e, _ := Claim(s.DB, "new", 30, 30)
	if e == nil || e.ID != id || e.Attempts != 2 {
		t.Fatalf("reclaim: %+v", e)
	}
	// The old owner's late ack must not land.
	if err := Ack(s.DB, id, "dead-supervisor", 31, "applied"); !errors.Is(err, ErrClaimLost) {
		t.Fatalf("stale ack: %v", err)
	}
	if err := Ack(s.DB, id, "new", 31, "applied"); err != nil {
		t.Fatal(err)
	}
}

func TestFailBackoffDeadRedrive(t *testing.T) {
	s := open(t)
	id := insert(t, s, 0, "a")
	now := int64(0)
	for i := 1; i <= 3; i++ {
		e, _ := Claim(s.DB, "w", now, 30)
		if e == nil {
			t.Fatalf("attempt %d: nothing to claim at %d", i, now)
		}
		dead, err := Fail(s.DB, id, "w", now, fmt.Sprintf("boom %d", i), 3)
		if err != nil {
			t.Fatal(err)
		}
		if dead != (i == 3) {
			t.Fatalf("attempt %d: dead=%v", i, dead)
		}
		if !dead {
			got, _ := GetEvent(s.DB, id)
			want := now + int64(1)<<i
			if got.AvailableAt != want || got.Status != "pending" || got.LastError != fmt.Sprintf("boom %d", i) {
				t.Fatalf("attempt %d: %+v, want available_at %d", i, got, want)
			}
			if e, _ := Claim(s.DB, "w", want-1, 30); e != nil {
				t.Fatal("claimed during backoff")
			}
			now = want
		}
	}
	if e, _ := Claim(s.DB, "w", 1000, 30); e != nil {
		t.Fatal("claimed a dead event")
	}
	if err := Redrive(s.DB, id, 1000); err != nil {
		t.Fatal(err)
	}
	e, _ := Claim(s.DB, "w", 1000, 30)
	if e == nil || e.Attempts != 1 {
		t.Fatalf("after redrive: %+v", e)
	}
	if err := Redrive(s.DB, id, 1000); err == nil {
		t.Fatal("redrove a live event")
	}
}

func TestConcurrentClaimsExactlyOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ak.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const n = 200
	for i := 0; i < n; i++ {
		insert(t, s, 0, fmt.Sprint(i))
		insert(t, s, 0, fmt.Sprint(i)) // duplicates collapse
	}
	var mu sync.Mutex
	seen := map[int64]int{}
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			ws, err := Open(path) // separate pool per worker, like separate processes
			if err != nil {
				t.Error(err)
				return
			}
			defer ws.Close()
			owner := fmt.Sprint("w", w)
			for {
				e, err := Claim(ws.DB, owner, 0, 30)
				if err != nil {
					t.Error(err)
					return
				}
				if e == nil {
					return
				}
				if err := Ack(ws.DB, e.ID, owner, 0, "applied"); err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				seen[e.ID]++
				mu.Unlock()
			}
		}(w)
	}
	wg.Wait()
	if len(seen) != n {
		t.Fatalf("claimed %d distinct events, want %d", len(seen), n)
	}
	for id, c := range seen {
		if c != 1 {
			t.Fatalf("event %d claimed %d times", id, c)
		}
	}
}

func TestTimersFireOnce(t *testing.T) {
	s := open(t)
	arm := func() {
		if err := ArmTimer(s.DB, 0, NewTimer{FireAt: 10, Type: "launch_grace", LaneID: "l1", RunID: 7, DedupKey: "grace:7"}); err != nil {
			t.Fatal(err)
		}
	}
	arm()
	arm() // same dedup key: no second timer
	if n, _ := s.FireDueTimers(9); n != 0 {
		t.Fatalf("fired %d early", n)
	}
	if n, _ := s.FireDueTimers(10); n != 1 {
		t.Fatalf("fired %d, want 1", n)
	}
	if n, _ := s.FireDueTimers(11); n != 0 {
		t.Fatalf("fired again: %d", n)
	}
	e, _ := Claim(s.DB, "w", 10, 30)
	if e == nil || e.Type != "timer.launch_grace" || e.LaneID != "l1" || e.RunID != 7 || e.Source != "timer" {
		t.Fatalf("timer event: %+v", e)
	}
}

func TestTimerKey(t *testing.T) {
	s := open(t)
	ArmTimer(s.DB, 0, NewTimer{FireAt: 10, Type: "idle_check", RunID: 3, DedupKey: "idle:3:9:1"})
	s.FireDueTimers(10)
	e, _ := Claim(s.DB, "w", 10, 30)
	if k, err := TimerKey(s.DB, e.DedupKey); err != nil || k != "idle:3:9:1" {
		t.Fatalf("key %q, %v", k, err)
	}
	if _, err := TimerKey(s.DB, "timer:99"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing timer: %v", err)
	}
	if _, err := TimerKey(s.DB, "reviewed:l1"); err == nil {
		t.Fatal("a non-timer event has no timer key")
	}
}

func TestVerdicts(t *testing.T) {
	s := open(t)
	v := &Verdict{LaneID: "l1", EventID: 4, Class: "review_done", Tier: "rule", SubjectHead: "abc",
		SubjectOccurrence: "l1-r1", Action: "fix", Items: []VerdictItem{{Ref: 1, Disposition: "must_fix"}},
		Reason: "every finding is blocking", Confidence: "high", Status: VerdictShadow, CreatedAt: 5, DecidedAt: 6}
	if err := InsertVerdict(s.DB, v); err != nil || v.ID == 0 {
		t.Fatalf("insert: id %d, %v", v.ID, err)
	}
	if err := InsertVerdict(s.DB, &Verdict{LaneID: "l2", EventID: 5, Class: "review_done", Tier: "rule",
		SubjectOccurrence: "l2-r1", Action: "fix", Status: VerdictLate}); err != nil {
		t.Fatal(err)
	}
	if err := InsertVerdict(s.DB, &Verdict{LaneID: "l1", Class: "x", Tier: "rule", Action: "fix", Status: "maybe"}); err == nil {
		t.Fatal("unknown status stored")
	}
	got, err := Verdicts(s.DB, "l1")
	if err != nil || len(got) != 1 {
		t.Fatalf("verdicts %+v, %v", got, err)
	}
	if g := got[0]; g.ID != v.ID || g.EventID != 4 || g.SubjectHead != "abc" || g.Status != VerdictShadow ||
		len(g.Items) != 1 || g.Items[0] != v.Items[0] || g.DecidedAt != 6 {
		t.Fatalf("verdict %+v", g)
	}
	if got, _ := Verdicts(s.DB, "l2"); len(got) != 1 || len(got[0].Items) != 0 {
		t.Fatalf("l2 verdicts %+v", got)
	}
}

func TestCancelTimers(t *testing.T) {
	s := open(t)
	ArmTimer(s.DB, 0, NewTimer{FireAt: 10, Type: "idle_check", RunID: 3, DedupKey: "i:3"})
	if err := CancelTimers(s.DB, 5, 3); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.FireDueTimers(20); n != 0 {
		t.Fatal("cancelled timer fired")
	}
}

func TestEffectsIdempotent(t *testing.T) {
	s := open(t)
	e1, err := EnsureEffect(s.DB, 1, "l1", "pr", "pr:ak/l1")
	if err != nil || e1.Status != "intent" {
		t.Fatal(e1, err)
	}
	if err := FinishEffect(s.DB, 2, e1.ID, "done", "https://example/pr/1", ""); err != nil {
		t.Fatal(err)
	}
	e2, _ := EnsureEffect(s.DB, 3, "l1", "pr", "pr:ak/l1")
	if e2.ID != e1.ID || e2.Status != "done" || e2.ExternalID != "https://example/pr/1" {
		t.Fatalf("second ensure: %+v", e2)
	}
}

func TestLeaderEpoch(t *testing.T) {
	s := open(t)
	e1, err := BumpEpoch(s.DB, Leader{PID: 1, PIDStart: "a", Host: "h"})
	if err != nil || e1 != 1 {
		t.Fatal(e1, err)
	}
	e2, _ := BumpEpoch(s.DB, Leader{PID: 2, PIDStart: "b", Host: "h"})
	l, _ := CurrentLeader(s.DB)
	if e2 != 2 || l.Epoch != 2 || l.PID != 2 || !l.Kinds {
		t.Fatalf("epoch %d leader %+v", e2, l)
	}
}

// An ak from before kinds_epoch bumps the epoch as below. It may not lead
// while a lane or queued submit needs a kind or delivery mode.
func TestOldLeaderRefused(t *testing.T) {
	const old = `INSERT INTO leader (id, epoch, pid, pid_start, boot_id, host, acquired_at) VALUES (1, 1, 9, 's', 'b', 'h', 1)
		ON CONFLICT(id) DO UPDATE SET epoch = epoch + 1, pid = excluded.pid`
	submit := func(s *Store, key, payload string) {
		if _, _, err := InsertEvent(s.DB, 1, NewEvent{Source: "captain", Type: "captain.submit", DedupKey: key,
			Payload: json.RawMessage(payload)}); err != nil {
			t.Fatal(err)
		}
	}
	s := open(t)
	submit(s, "b", `{"task":"x","kind":"report"}`)
	if _, err := s.DB.Exec(old); err == nil {
		t.Fatal("first leader with a report submit queued")
	}
	for _, first := range []bool{true, false} {
		s := open(t)
		if !first {
			if _, err := BumpEpoch(s.DB, Leader{PID: 1}); err != nil {
				t.Fatal(err)
			}
		}
		submit(s, "a", `{"task":"x","delivery":"pr"}`)
		l := &Lane{ID: "l1", Pack: "dev", Title: "t", Task: "do", Repo: "/r", BaseBranch: "main", Branch: "ak/l1",
			WorktreeState: "none", State: "queued", Delivery: "pr"}
		if err := InsertLane(s.DB, l); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(old); err != nil {
			t.Fatalf("dev lanes only: %v", err)
		}
		submit(s, "b", `{"task":"x","delivery":"local"}`)
		if _, err := s.DB.Exec(old); err == nil || !strings.Contains(err.Error(), "older than the lanes") {
			t.Fatalf("local submit queued: %v", err)
		}
		if _, err := BumpEpoch(s.DB, Leader{PID: 2}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(`UPDATE events SET status = 'done'`); err != nil {
			t.Fatal(err)
		}
		r := *l
		r.ID, r.Pack, r.Delivery = "l2", "report", "none"
		if err := InsertLane(s.DB, &r); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(old); err == nil {
			t.Fatal("report lane open")
		}
		for _, st := range []string{"done", "closed"} {
			r.State = st
			if err := SaveLane(s.DB, &r, 3); err != nil {
				t.Fatal(err)
			}
			if _, err := s.DB.Exec(old); err != nil {
				t.Fatalf("report lane %s: %v", st, err)
			}
			if _, err := BumpEpoch(s.DB, Leader{PID: 2}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// An ak with kinds but from before verify_epoch bumps the epoch as below. It
// may not lead while a lane or queued event needs checks, a review or
// no-mistakes delivery.
func TestPreVerifyLeaderRefused(t *testing.T) {
	const old = `INSERT INTO leader (id, epoch, pid, pid_start, boot_id, host, acquired_at, kinds_epoch)
		VALUES (1, 1, 9, 's', 'b', 'h', 1, 1)
		ON CONFLICT(id) DO UPDATE SET epoch = epoch + 1, kinds_epoch = epoch + 1, pid = excluded.pid`
	payloads := map[string]bool{`{"task":"x","delivery":"local"}`: true, `{"task":"x","checks":["make test"]}`: false,
		`{"task":"x","no_checks":true}`: false, `{"task":"x","review":"on"}`: false, `{"task":"x","delivery":"no-mistakes"}`: false}
	for p, ok := range payloads {
		s := open(t)
		if _, _, err := InsertEvent(s.DB, 1, NewEvent{Source: "captain", Type: "captain.submit", DedupKey: "a",
			Payload: json.RawMessage(p)}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(old); (err == nil) != ok {
			t.Fatalf("%s: %v", p, err)
		}
	}
	for _, tweak := range []func(*Lane){
		func(l *Lane) { l.VerifyStep = "checks" },
		func(l *Lane) { l.Pack, l.Delivery = "review", "none" },
		func(l *Lane) { l.Delivery = "no-mistakes" },
		func(l *Lane) { l.State, l.Checks = "running", []string{"make test"} },
		func(l *Lane) { l.State, l.Review = "queued", "on" },
	} {
		s := open(t)
		l := &Lane{ID: "l1", Pack: "dev", Title: "t", Task: "do", Repo: "/r", BaseBranch: "main", Branch: "ak/l1",
			WorktreeState: "none", State: "verifying", Delivery: "pr"}
		if err := InsertLane(s.DB, l); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(old); err != nil {
			t.Fatalf("plain lane: %v", err)
		}
		tweak(l)
		if _, err := s.DB.Exec(`DELETE FROM lanes`); err != nil {
			t.Fatal(err)
		}
		if err := InsertLane(s.DB, l); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(old); err == nil || !strings.Contains(err.Error(), "checks or a review") {
			t.Fatalf("%+v: %v", l, err)
		}
		if e, err := BumpEpoch(s.DB, Leader{PID: 2}); err != nil || e != 2 {
			t.Fatal(e, err)
		}
		if ld, _ := CurrentLeader(s.DB); !ld.Verify {
			t.Fatalf("%+v", ld)
		}
	}
}

func TestLaneRunRoundTrip(t *testing.T) {
	s := open(t)
	l := &Lane{ID: "l1", Pack: "dev", Title: "t", Task: "do", Repo: "/r", BaseBranch: "main", Branch: "ak/l1",
		WorktreeState: "none", State: "queued", CreatedAt: 1, UpdatedAt: 1}
	if err := InsertLane(s.DB, l); err != nil {
		t.Fatal(err)
	}
	r := &Run{LaneID: "l1", Incarnation: 1, Token: "tok", Adapter: "stub", Phase: PhaseLaunching, StartedAt: 2}
	if err := InsertRun(s.DB, r); err != nil {
		t.Fatal(err)
	}
	r.PID, r.Phase, r.Busy, r.ExitConfirmed, r.StartedAt = 42, PhaseLive, "busy", true, 5
	if err := SaveRun(s.DB, r); err != nil {
		t.Fatal(err)
	}
	l.State, l.CurrentRunID, l.Report = "running", r.ID, "findings\nin full"
	l.Checks, l.NoChecks, l.Review, l.Summary = []string{"make test", "go vet ./..."}, true, "on", "did it"
	l.VerifyStep, l.VerifyRound, l.CheckedHead, l.ReviewedHead, l.ReviewLane, l.Verdict, l.VerifyHead = "review", 3, "c1", "c2", "l1-r3", "approve", "c0"
	if err := SaveLane(s.DB, l, 3); err != nil {
		t.Fatal(err)
	}
	gl, _ := GetLane(s.DB, "l1")
	gr, _ := GetRunByToken(s.DB, "tok")
	if gl.State != "running" || gl.CurrentRunID != r.ID || gl.UpdatedAt != 3 || gl.Delivery != "pr" ||
		gl.Report != "findings\nin full" {
		t.Fatalf("lane: %+v", gl)
	}
	if strings.Join(gl.Checks, "|") != "make test|go vet ./..." || !gl.NoChecks || gl.Review != "on" || gl.Summary != "did it" ||
		gl.VerifyStep != "review" || gl.VerifyRound != 3 || gl.CheckedHead != "c1" || gl.ReviewedHead != "c2" ||
		gl.ReviewLane != "l1-r3" || gl.Verdict != "approve" || gl.VerifyHead != "c0" {
		t.Fatalf("verification: %+v", gl)
	}
	if gr.PID != 42 || gr.Phase != PhaseLive || gr.StartedAt != 5 || !gr.ExitConfirmed {
		t.Fatalf("run: %+v", gr)
	}
	if _, err := GetLane(s.DB, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing lane: %v", err)
	}
	if n, _ := MaxIncarnation(s.DB, "l1"); n != 1 {
		t.Fatalf("max incarnation %d", n)
	}
}

func TestMessages(t *testing.T) {
	s := open(t)
	for i, txt := range []string{"first\nline two", "second", "third"} {
		lane := "l1"
		if i == 2 {
			lane = "l2"
		}
		m := &Message{LaneID: lane, Text: txt, CreatedAt: 10}
		if err := InsertMessage(s.DB, m); err != nil {
			t.Fatal(err)
		}
		if want := map[int]int{0: 1, 1: 2, 2: 1}[i]; m.Seq != want || m.ID == 0 {
			t.Fatalf("message %d: seq %d id %d", i, m.Seq, m.ID)
		}
	}
	ms, err := Messages(s.DB, "l1", true)
	if err != nil || len(ms) != 2 || ms[0].Text != "first\nline two" || ms[0].State() != "pending" {
		t.Fatalf("messages %+v %v", ms, err)
	}
	ms[0].DeliveredAt, ms[0].Rings, ms[0].Via = 11, 1, "doorbell"
	if err := SaveMessage(s.DB, &ms[0]); err != nil {
		t.Fatal(err)
	}
	if n, err := AckMessages(s.DB, 12, "l1", 1); err != nil || n != 1 {
		t.Fatalf("ack %d %v", n, err)
	}
	if n, _ := AckMessages(s.DB, 13, "l1", 1); n != 0 {
		t.Fatal("acking twice changed rows")
	}
	ms, _ = Messages(s.DB, "l1", false)
	if len(ms) != 2 || ms[0].State() != "acked" || ms[0].AckedAt != 12 || ms[0].Rings != 1 || ms[1].State() != "pending" {
		t.Fatalf("after ack %+v", ms)
	}
	if ms, _ = Messages(s.DB, "l1", true); len(ms) != 1 || ms[0].Seq != 2 {
		t.Fatalf("unacked %+v", ms)
	}
}

// A database made before the delivery, report and verification columns gains
// them on open, and its lanes read as delivering by PR with no report.
func TestOpenAddsMissingColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ak.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := InsertLane(s.DB, &Lane{ID: "old", Pack: "dev", Title: "t", Task: "do", Repo: "/r", BaseBranch: "main",
		Branch: "ak/old", State: "done"}); err != nil {
		t.Fatal(err)
	}
	// An index on a column must go before the column can.
	qs := []string{"DROP INDEX lanes_review", "DROP INDEX decisions_lane", "DROP TRIGGER leader_kinds", "DROP TRIGGER leader_verify", "DROP TRIGGER leader_judge",
		"DROP TRIGGER leader_act", "DROP TRIGGER leader_follow", "DROP TRIGGER leader_account", "DROP TRIGGER leader_skills", "ALTER TABLE lanes DROP COLUMN delivery", "ALTER TABLE lanes DROP COLUMN report",
		"ALTER TABLE runs DROP COLUMN memory_ids", "ALTER TABLE verdicts DROP COLUMN run_id",
		"ALTER TABLE verdicts DROP COLUMN answer"}
	for _, c := range []string{"kinds_epoch", "verify_epoch", "judge_epoch", "act_epoch", "follow_epoch", "account_epoch", "skills_epoch"} {
		qs = append(qs, "ALTER TABLE leader DROP COLUMN "+c)
	}
	for _, c := range []string{"held_until", "verdict_id", "draft", "refusal"} {
		qs = append(qs, "ALTER TABLE decisions DROP COLUMN "+c)
	}
	for _, c := range []string{"checks", "no_checks", "review", "summary", "verify_step", "verify_round", "checked_head",
		"reviewed_head", "review_lane", "review_of", "start_at", "verdict", "verify_head", "first_check"} {
		qs = append(qs, "ALTER TABLE lanes DROP COLUMN "+c)
	}
	for _, q := range qs {
		if _, err := s.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := BumpEpoch(s.DB, Leader{PID: 1, BootID: "b", Host: "h"}); err != nil {
		t.Fatalf("leader: %v", err)
	}
	var idx int
	if err := s.DB.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name IN ('lanes_review', 'decisions_lane')`).
		Scan(&idx); err != nil || idx != 2 {
		t.Fatalf("indexes: %d %v", idx, err)
	}
	if l, err := GetLane(s.DB, "old"); err != nil || l.Delivery != "pr" || l.Report != "" {
		t.Fatalf("old lane: %+v %v", l, err)
	}
	if err := InsertLane(s.DB, &Lane{ID: "new", Pack: "dev", Title: "t", Task: "do", Repo: "/r", BaseBranch: "main",
		Branch: "ak/new", State: "queued", Delivery: "local"}); err != nil {
		t.Fatal(err)
	}
	if l, err := GetLane(s.DB, "new"); err != nil || l.Delivery != "local" || l.Checks != nil || l.VerifyStep != "" {
		t.Fatalf("new lane: %+v %v", l, err)
	}
	r := &Run{LaneID: "new", Incarnation: 1, Token: "t", Adapter: "stub", Phase: PhaseLaunching, MemoryIDs: []int64{3, 12}}
	if err := InsertRun(s.DB, r); err != nil {
		t.Fatal(err)
	}
	if got, err := GetRun(s.DB, r.ID); err != nil || !slices.Equal(got.MemoryIDs, []int64{3, 12}) {
		t.Fatalf("new run: %+v %v", got, err)
	}
	d := &Decision{LaneID: "new", Question: "which?", CreatedAt: 1}
	if err := InsertDecision(s.DB, d); err != nil {
		t.Fatal(err)
	}
	if err := ReleaseDecision(s.DB, d.ID, "draft", "rule 7: why"); err != nil {
		t.Fatal(err)
	}
	if got, err := GetDecision(s.DB, d.ID); err != nil || got.Draft != "draft" || got.Refusal != "rule 7: why" {
		t.Fatalf("decision: %+v %v", got, err)
	}
	v := &Verdict{LaneID: "new", Class: "worker_question", Tier: "strong", Action: "answer", Status: VerdictApplied,
		RunID: r.ID, Answer: 2}
	if err := InsertVerdict(s.DB, v); err != nil {
		t.Fatal(err)
	}
	if got, err := GetVerdict(s.DB, v.ID); err != nil || got.RunID != r.ID || got.Answer != 2 {
		t.Fatalf("verdict: %+v %v", got, err)
	}
}
