package captain

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/store"
)

func TestAwayActionsAndReturnBrief(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ak.db")
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := int64(100)
	svc := &Service{S: s, Home: t.TempDir(), Clock: func() int64 { return now }}
	c := connect(t, svc)
	c.ok("set_mode", map[string]any{"mode": "away", "instructions": "Redrive after gh recovers.\nMerge #247 once reviews are clean."})
	p, _ := store.GetPresence(s.DB)
	if p.Session == "" {
		t.Fatal("MCP setting session not recorded")
	}
	if _, bad := c.call("redrive_event", map[string]any{"event": 42}); !bad {
		t.Fatal("away action without mandate accepted")
	}
	if _, bad := c.call("redrive_event", map[string]any{"event": 42, "mandate": "Discard all work."}); !bad {
		t.Fatal("invented quote accepted")
	}
	now = 110
	c.ok("redrive_event", map[string]any{"event": 42, "mandate": "Redrive after gh recovers."}, "queued")
	now = 120
	c.ok("record_away_action", map[string]any{"action": "Merged #247 at abc123 after clean reviews and checks.",
		"mandate": "Merge #247 once reviews are clean."}, "recorded")
	// A dead delivery is still waiting, with the original error explaining why.
	id, _, err := store.InsertEvent(s.DB, now, store.NewEvent{Source: "test", Type: "test.delivery", DedupKey: "dead"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`UPDATE events SET status = 'dead', last_error = 'gh unavailable', done_at = ? WHERE id = ?`, now, id); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	svc.S = reopened
	b, err := svc.CatchUp("", true)
	if err != nil || len(b.AwayActions) != 2 || b.AwayActions[0].Mandate != "Redrive after gh recovers." ||
		b.AwayActions[0].Status != "pending" || b.AwayActions[1].Session == "" {
		t.Fatalf("actions: %+v, %v", b, err)
	}
	check := func(out string) {
		t.Helper()
		actions := strings.Index(out, "actions under the mandate")
		waiting := strings.Index(out, "waiting on the user")
		words := strings.Index(out, "mandate words")
		if actions < 0 || waiting < actions || words < waiting ||
			!strings.Contains(out, "gh unavailable") || !strings.Contains(out, `"Redrive after gh recovers."`) ||
			!strings.Contains(out, `"Merge #247 once reviews are clean."`) {
			t.Fatalf("return brief order/content:\n%s", out)
		}
	}
	check(c.ok("catch_up", map[string]any{"keep_mark": true}))
	check(c.ok("set_mode", map[string]any{"mode": "present"}))
	if _, bad := c.call("record_away_action", map[string]any{"action": "merged", "mandate": "Merge #247 once reviews are clean."}); !bad {
		t.Fatal("external away action accepted while present")
	}
	if _, bad := c.call("redrive_event", map[string]any{"event": 42, "mandate": "Redrive after gh recovers."}); !bad {
		t.Fatal("mandate accepted while present")
	}
	// The command and its attribution must survive even without a supervisor.
	events, err := store.ListEvents(s.DB, "", "", 10)
	if err != nil || len(events) != 2 {
		t.Fatalf("events: %+v, %v", events, err)
	}
}

func TestAwayCatchUpUsesWholeWindows(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "ak.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := int64(90)
	svc := &Service{S: s, Home: t.TempDir(), Clock: func() int64 { return now }}
	c := connect(t, svc)
	c.ok("catch_up", nil)
	now = 100
	quote := "Retry flaky tests once."
	c.ok("set_mode", map[string]any{"mode": "away", "instructions": quote})
	now = 110
	action := "Retried the lane after a flaky test."
	c.ok("record_away_action", map[string]any{"action": action, "mandate": quote})
	now = 120
	b, err := svc.CatchUp("5s", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Mandates) != 1 || len(b.AwayActions) != 1 {
		t.Errorf("partial away window lost its action: mandates %+v, actions %+v", b.Mandates, b.AwayActions)
	}
	now = 130
	c.ok("set_mode", map[string]any{"mode": "present"}, action, quote)
	now = 140
	b, err = svc.CatchUp("", false)
	if err != nil {
		t.Fatal(err)
	}
	if b.Since != 130 || len(b.Mandates) != 0 || len(b.AwayActions) != 0 {
		t.Errorf("normal catch-up repeated the returned window: %+v", b)
	}
	b, err = svc.CatchUp("20s", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Mandates) != 1 || len(b.AwayActions) != 1 {
		t.Errorf("historical overlap lost its action: mandates %+v, actions %+v", b.Mandates, b.AwayActions)
	}
}

func TestAwayMandateRecord(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "ak.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := int64(100)
	c := &Service{S: s, Home: t.TempDir(), Clock: func() int64 { return now }}
	words := "  Retry flaky tests once.\nRedrive after gh recovers.  \n"
	if _, err := c.SetMode("away", words, AwayOptions{ExpectedReturn: "2026-12-19T10:00:00Z", Session: "session-one"}); err != nil {
		t.Fatal(err)
	}
	p, err := store.GetPresence(s.DB)
	if err != nil || p.Instructions != words || p.Since != 100 || p.Session != "session-one" ||
		p.ExpectedReturn != "2026-12-19T10:00:00Z" {
		t.Fatalf("record: %+v, %v", p, err)
	}
	now = 110
	if _, err := c.SetMode("away", "Use hi.", AwayOptions{Session: "session-two"}); err != nil {
		t.Fatal(err)
	}
	b, err := c.CatchUp("", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Mandates) != 2 || b.Mandates[0].Words != words || b.Mandates[1].Words != "Use hi." ||
		b.Mandates[0].Session != "session-one" || b.Mandates[1].Session != "session-two" {
		t.Fatalf("mandates: %+v", b.Mandates)
	}
	out, err := c.SetMode("present", "")
	if err != nil || !strings.Contains(out, "mandate words") || !strings.Contains(out, "Retry flaky tests once.") ||
		!strings.Contains(out, "Use hi.") {
		t.Fatalf("return: %s, %v", out, err)
	}
	b, err = c.CatchUp("1m", true)
	if err != nil || len(b.Mandates) != 2 {
		t.Fatalf("archived catch-up: %+v, %v", b, err)
	}
}

func TestAwayCommandAttribution(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "ak.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := store.InsertLane(s.DB, &store.Lane{ID: "ltest", State: "failed"}); err != nil {
		t.Fatal(err)
	}
	svc := &Service{S: s, Home: t.TempDir(), Clock: func() int64 { return 100 }}
	c := connect(t, svc)
	quote := "Answer hi, retry, steer, redrive and clean up landed work."
	c.ok("set_mode", map[string]any{"mode": "away", "instructions": quote})
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"answer_question", map[string]any{"lane": "ltest", "answer": "hi"}},
		{"retry_lane", map[string]any{"lane": "ltest"}},
		{"steer_lane", map[string]any{"lane": "ltest", "text": "Add the missing test."}},
		{"redrive_event", map[string]any{"event": 42}},
		{"cleanup_lane", map[string]any{"lane": "ltest"}},
	} {
		if _, bad := c.call(tc.tool, tc.args); !bad {
			t.Fatalf("%s without a quote accepted", tc.tool)
		}
		tc.args["mandate"] = quote
		c.ok(tc.tool, tc.args, "queued")
	}
	c.ok("set_mode", map[string]any{"mode": "away", "instructions": "Only retry now."})
	if _, bad := c.call("retry_lane", map[string]any{"lane": "ltest", "mandate": quote}); !bad {
		t.Fatal("superseded mandate accepted")
	}
	actions, err := store.AwayActions(s.DB, 0, 100)
	if err != nil || len(actions) != 5 {
		t.Fatalf("actions: %+v, %v", actions, err)
	}
	for _, a := range actions {
		if a.Mandate != quote || a.EventID == 0 || a.MandateID != actions[0].MandateID {
			t.Fatalf("attribution: %+v", a)
		}
	}
	// Outcomes are read from the durable event, including refusals.
	if _, err := s.DB.Exec(`UPDATE events SET status = 'done', result = 'rejected: no open question' WHERE id = ?`, actions[0].EventID); err != nil {
		t.Fatal(err)
	}
	b, err := svc.CatchUp("", true)
	if err != nil || !strings.Contains(svc.FormatBrief(b), "rejected: no open question") {
		t.Fatalf("refusal lost: %+v, %v", b, err)
	}
}

func TestAwayReturnFailureRemainsAway(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "ak.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c := &Service{S: s, Home: t.TempDir(), Clock: func() int64 { return 100 }}
	if _, err := c.SetMode("away", "Retry once."); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`DROP TABLE seen`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SetMode("present", ""); err == nil {
		t.Fatal("return succeeded without a brief")
	}
	p, err := store.GetPresence(s.DB)
	if err != nil || p.Mode != store.Away {
		t.Fatalf("presence: %+v, %v", p, err)
	}
	var ended int64
	if err := s.DB.QueryRow(`SELECT ended_at FROM away_windows WHERE id = ?`, p.AwayID).Scan(&ended); err != nil || ended != 0 {
		t.Fatalf("failed return archived window: %d, %v", ended, err)
	}
}

func TestAwayWaitingItemsListedOnce(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "ak.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c := &Service{S: s, Home: t.TempDir(), Clock: func() int64 { return 100 }}
	if _, err := c.SetMode("away", "Retry flaky tests once."); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertLane(s.DB, &store.Lane{ID: "lask", Pack: "dev", State: "parked", ParkedReason: "decision"}); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertDecision(s.DB, &store.Decision{LaneID: "lask", Question: "Which license?", CreatedAt: 100}); err != nil {
		t.Fatal(err)
	}
	for want := 1; want <= 2; want++ {
		b, err := c.CatchUp("", true)
		if err != nil || len(b.Waiting) != want {
			t.Fatalf("waiting: %+v, %v, want %d", b, err, want)
		}
		if want == 1 {
			id, _, err := store.InsertEvent(s.DB, 100, store.NewEvent{Source: "test", Type: "test.delivery", DedupKey: "dead"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.DB.Exec(`UPDATE events SET status = 'dead', last_error = 'gh unavailable' WHERE id = ?`, id); err != nil {
				t.Fatal(err)
			}
		}
	}
}
