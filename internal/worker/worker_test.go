package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/venkata91/agent-kernel/internal/store"
)

func setup(t *testing.T) (*store.Store, *store.Lane, *store.Run) {
	s, err := store.Open(filepath.Join(t.TempDir(), "ak.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	l := &store.Lane{ID: "l1", Pack: "dev", State: "running", Delivery: "local"}
	if err := store.InsertLane(s.DB, l); err != nil {
		t.Fatal(err)
	}
	r := newRun(t, s, l, 1)
	return s, l, r
}

func newRun(t *testing.T, s *store.Store, l *store.Lane, inc int) *store.Run {
	r := &store.Run{LaneID: l.ID, Incarnation: inc, Token: "tok" + string(rune('0'+inc)), Phase: store.PhaseLive}
	if err := store.InsertRun(s.DB, r); err != nil {
		t.Fatal(err)
	}
	l.CurrentRunID = r.ID
	if err := store.SaveLane(s.DB, l, 1); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestDeclare(t *testing.T) {
	s, l, r := setup(t)
	id1, err := Declare(s, 1, r.Token, Declaration{Kind: Complete, Note: "done"})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := Declare(s, 2, r.Token, Declaration{Kind: Complete, Note: "again"})
	if err != nil || id2 != id1 {
		t.Fatalf("repeat complete: %d %v, want %d", id2, err, id1)
	}
	p1, _ := Declare(s, 3, r.Token, Declaration{Kind: Progress, Note: "a"})
	p2, _ := Declare(s, 3, r.Token, Declaration{Kind: Progress, Note: "a"})
	if p1 == p2 || p1 == 0 {
		t.Fatal("progress reports must not dedup")
	}
	ev, err := store.GetEvent(s.DB, id1)
	if err != nil || ev.Type != "worker.complete" || ev.Token != r.Token || ev.RunID != r.ID || ev.LaneID != "l1" {
		t.Fatalf("event %+v %v", ev, err)
	}
	var d Declaration
	json.Unmarshal(ev.Payload, &d)
	if d.Note != "done" {
		t.Fatalf("payload %s", ev.Payload)
	}

	for _, bad := range []Declaration{{Kind: "merge"}, {Kind: Fail}, {Kind: Blocked, Note: " "},
		{Kind: NeedsDecision}, {Kind: Progress, WaitMinutes: MaxWaitMinutes + 1}} {
		if _, err := Declare(s, 4, r.Token, bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}

	// Unknown token, replaced run, ended run: all stale.
	if _, err := Declare(s, 5, "nope", Declaration{Kind: Complete}); !errors.Is(err, ErrStale) {
		t.Fatalf("unknown token: %v", err)
	}
	r2 := newRun(t, s, l, 2)
	if _, err := Declare(s, 5, r.Token, Declaration{Kind: Progress, Note: "x"}); !errors.Is(err, ErrStale) {
		t.Fatalf("replaced run: %v", err)
	}
	if err := Hook(s, 5, r.Token, "idle", "Stop", ""); !errors.Is(err, ErrStale) {
		t.Fatalf("hook from replaced run: %v", err)
	}
	if err := Hook(s, 5, r2.Token, "idle", "Stop", ""); err != nil {
		t.Fatal(err)
	}
	r2.Phase = store.PhaseExited
	store.SaveRun(s.DB, r2)
	if _, err := Declare(s, 6, r2.Token, Declaration{Kind: Complete}); !errors.Is(err, ErrStale) {
		t.Fatalf("ended run: %v", err)
	}
}

func server(t *testing.T, k Kernel) *mcp.Server {
	t.Helper()
	srv, err := NewServer(k, "test")
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

// A server that can't learn whether its run reviews a change doesn't start,
// so a reviewer never gets a worker's tools.
func TestMCPServerNeedsKind(t *testing.T) {
	if _, err := NewServer(Relay{RunDir: t.TempDir(), Token: "tok"}, "test"); err == nil {
		t.Fatal("started without reaching the supervisor")
	}
}

func TestMCPServer(t *testing.T) {
	s, l, r := setup(t)
	ctx := context.Background()
	call := func(token, tool string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		ct, st := mcp.NewInMemoryTransports()
		ss, err := server(t, Local{s, token, func() int64 { return 10 }}).Connect(ctx, st, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer ss.Close()
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "t"}, nil).Connect(ctx, ct, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()
		if tool == "" {
			res, err := cs.ListTools(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, tl := range res.Tools {
				names = append(names, tl.Name)
			}
			sort.Strings(names)
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: strings.Join(names, ",")}}}
		}
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	text := func(res *mcp.CallToolResult) string { return res.Content[0].(*mcp.TextContent).Text }

	if got := text(call(r.Token, "", nil)); got != "blocked,complete,fail,needs_decision,progress,read_messages,remember,ruling" {
		t.Fatalf("tools %s", got)
	}
	res := call(r.Token, "needs_decision", map[string]any{"question": "Which API?", "options": []string{"v1", "v2"}})
	if res.IsError || !strings.Contains(text(res), `"accepted":true`) {
		t.Fatalf("needs_decision: %s", text(res))
	}
	evs, _ := store.ListEvents(s.DB, "", "l1", 10)
	if len(evs) != 1 || evs[0].Type != "worker.needs_decision" || evs[0].CreatedAt != 10 {
		t.Fatalf("events %+v", evs)
	}
	if res := call(r.Token, "fail", map[string]any{"reason": ""}); !res.IsError {
		t.Fatal("empty fail reason accepted")
	}
	if res := call(r.Token, "read_messages", nil); res.IsError || !strings.Contains(text(res), `"messages":[]`) {
		t.Fatalf("read_messages with none: %s", text(res))
	}
	store.InsertMessage(s.DB, &store.Message{LaneID: "l1", Text: "use v2", CreatedAt: 9})
	if res := call(r.Token, "read_messages", nil); res.IsError || !strings.Contains(text(res), `{"seq":1,"text":"use v2"}`) {
		t.Fatalf("read_messages: %s", text(res))
	}
	res = call(r.Token, "remember", map[string]any{"note": "Run make gen before make test.", "corrects": 4})
	if res.IsError || !strings.Contains(text(res), "Noted for this repo") {
		t.Fatalf("remember: %s", text(res))
	}
	if res := call(r.Token, "remember", map[string]any{"note": "the token is ghp_" + strings.Repeat("x", 36)}); !res.IsError ||
		!strings.Contains(text(res), "secret") {
		t.Fatalf("secret remembered: %s", text(res))
	}
	res = call(r.Token, "ruling", map[string]any{"what": "kept the v1 API", "why": "v2 is unreleased", "cost": "a port later"})
	if res.IsError || !strings.Contains(text(res), "Ruling noted") {
		t.Fatalf("ruling: %s", text(res))
	}
	if _, err := s.DB.Exec(`UPDATE lanes SET delivery = 'pr' WHERE id = ?`, l.ID); err != nil {
		t.Fatal(err)
	}
	if res := call(r.Token, "complete", map[string]any{"summary": "done"}); !res.IsError {
		t.Fatal("MCP accepted complete without PR metadata")
	}
	if res := call(r.Token, "complete", map[string]any{"summary": "done", "memory_used": []int64{4, 7},
		"pr_title": "Write PR descriptions", "pr_body": "Write for reviewers."}); res.IsError {
		t.Fatalf("complete: %s", text(res))
	}
	evs, _ = store.ListEvents(s.DB, "", "l1", 10)
	var learned Learning
	var done Declaration
	var ruled Ruling
	for _, ev := range evs {
		switch ev.Type {
		case "worker.ruling":
			json.Unmarshal(ev.Payload, &ruled)
		case "worker.remember":
			json.Unmarshal(ev.Payload, &learned)
		case "worker.complete":
			json.Unmarshal(ev.Payload, &done)
		}
	}
	if learned.Note != "Run make gen before make test." || learned.Corrects != 4 || len(done.MemoryUsed) != 2 ||
		ruled.What != "kept the v1 API" || done.PRTitle == nil || *done.PRTitle != "Write PR descriptions" ||
		done.PRBody == nil || *done.PRBody != "Write for reviewers." {
		t.Fatalf("payloads %+v %+v %+v", learned, done, ruled)
	}
	newRun(t, s, l, 2)
	if res := call(r.Token, "read_messages", nil); !res.IsError || !strings.Contains(text(res), "stale token") {
		t.Fatalf("stale read_messages: %s", text(res))
	}
	res = call(r.Token, "progress", map[string]any{"note": "still here"})
	if !res.IsError || !strings.Contains(text(res), "stale token") {
		t.Fatalf("stale call: %v %s", res.IsError, text(res))
	}
}

func TestReadMessages(t *testing.T) {
	s, l, r := setup(t)
	if ms, err := ReadMessages(s, 5, r.Token); err != nil || len(ms) != 0 {
		t.Fatalf("no messages: %v %v", ms, err)
	}
	if evs, _ := store.ListEvents(s.DB, "", "l1", 10); len(evs) != 0 {
		t.Fatal("reading nothing recorded an event")
	}
	for _, txt := range []string{"a", "b\nc"} {
		store.InsertMessage(s.DB, &store.Message{LaneID: "l1", Text: txt, CreatedAt: 1})
	}
	ms, err := ReadMessages(s, 6, r.Token)
	if err != nil || len(ms) != 2 || ms[1].Text != "b\nc" {
		t.Fatalf("read %+v %v", ms, err)
	}
	ReadMessages(s, 7, r.Token) // again before the supervisor applies it: same event
	evs, _ := store.ListEvents(s.DB, "", "l1", 10)
	if len(evs) != 1 || evs[0].Type != "worker.read" || evs[0].RunID != r.ID || string(evs[0].Payload) != `{"through":2}` {
		t.Fatalf("events %+v", evs)
	}
	newRun(t, s, l, 2)
	if _, err := ReadMessages(s, 8, r.Token); !errors.Is(err, ErrStale) {
		t.Fatalf("stale token: %v", err)
	}
}

// A report lane's complete must carry the findings, and a no-change complete
// must say why; the MCP tool passes no_change through.
func TestCompleteSummaries(t *testing.T) {
	s, l, r := setup(t)
	if _, err := Declare(s, 1, r.Token, Declaration{Kind: Complete, NoChange: true}); err == nil ||
		!strings.Contains(err.Error(), "why no change is needed") {
		t.Fatalf("no_change without a reason: %v", err)
	}
	ct, st := mcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := server(t, Local{s, r.Token, func() int64 { return 2 }}).Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: Complete,
		Arguments: map[string]any{"summary": "already fixed upstream", "no_change": true}})
	if err != nil || res.IsError {
		t.Fatalf("complete: %v %+v", err, res)
	}
	evs, _ := store.ListEvents(s.DB, "", l.ID, 10)
	var d Declaration
	if len(evs) != 1 || json.Unmarshal(evs[0].Payload, &d) != nil || !d.NoChange || d.Note != "already fixed upstream" {
		t.Fatalf("events %+v", evs)
	}

	rl := &store.Lane{ID: "l2", Pack: "report", State: "running"}
	if err := store.InsertLane(s.DB, rl); err != nil {
		t.Fatal(err)
	}
	rr := newRun(t, s, rl, 2) // incarnation 2: tokens are unique across lanes
	if _, err := Declare(s, 3, rr.Token, Declaration{Kind: Complete}); err == nil ||
		!strings.Contains(err.Error(), "report task") {
		t.Fatalf("report complete without findings: %v", err)
	}
	if _, err := Declare(s, 3, rr.Token, Declaration{Kind: Complete, Note: "the cache is never invalidated"}); err != nil {
		t.Fatal(err)
	}
}

// A review lane ends with a verdict through approve or request_changes, and
// has no complete or needs_decision; other lanes take no verdict.
func TestReviewVerdicts(t *testing.T) {
	s, _, r := setup(t)
	if _, err := Declare(s, 1, r.Token, Declaration{Kind: Complete, Verdict: VerdictApprove}); err == nil ||
		!strings.Contains(err.Error(), "review") {
		t.Fatalf("verdict on a dev lane: %v", err)
	}
	rl := &store.Lane{ID: "l1-r1", Pack: "review", State: "running", ReviewOf: "l1"}
	if err := store.InsertLane(s.DB, rl); err != nil {
		t.Fatal(err)
	}
	rr := newRun(t, s, rl, 2)
	for _, bad := range []Declaration{{Kind: Complete, Note: "fine"}, {Kind: Complete, Verdict: "maybe"},
		{Kind: Complete, Verdict: VerdictChanges, Note: " "}, {Kind: Complete, Verdict: VerdictApprove, NoChange: true, Note: "x"},
		{Kind: NeedsDecision, Question: "which?"}, {Kind: Fail, Note: "x"}} {
		if _, err := Declare(s, 2, rr.Token, bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	if _, err := Propose(s, 2, rr.Token, Learning{Note: "Tests need Docker."}); err == nil ||
		!strings.Contains(err.Error(), "reviewing") {
		t.Fatalf("reviewer's note: %v", err)
	}

	ct, st := mcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := server(t, Local{s, rr.Token, func() int64 { return 3 }}).Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range list.Tools {
		names = append(names, tl.Name)
	}
	sort.Strings(names)
	if got := strings.Join(names, ","); got != "approve,blocked,progress,request_changes" {
		t.Fatalf("tools %s", got)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "request_changes", Arguments: map[string]any{"findings": ""}})
	if err != nil || !res.IsError {
		t.Fatalf("empty findings: %v %+v", err, res)
	}
	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "request_changes",
		Arguments: map[string]any{"findings": "main.go:3 drops the error"}})
	if err != nil || res.IsError {
		t.Fatalf("request_changes: %v %+v", err, res)
	}
	evs, _ := store.ListEvents(s.DB, "", rl.ID, 10)
	var d Declaration
	if len(evs) != 1 || evs[0].Type != "worker.complete" || json.Unmarshal(evs[0].Payload, &d) != nil ||
		d.Verdict != VerdictChanges || d.Note != "main.go:3 drops the error" {
		t.Fatalf("events %+v", evs)
	}
}

func TestRule(t *testing.T) {
	s, l, r := setup(t)
	id1, err := Rule(s, 1, r.Token, Ruling{What: " kept v1 ", Why: "v2 is unreleased", Cost: "a port later"})
	if err != nil {
		t.Fatal(err)
	}
	if id2, err := Rule(s, 2, r.Token, Ruling{What: "kept v1", Why: "v2 is unreleased", Cost: "a port later"}); err != nil || id2 != id1 {
		t.Fatalf("restated: %d %v, want %d", id2, err, id1)
	}
	ev, _ := store.GetEvent(s.DB, id1)
	var p Ruling
	json.Unmarshal(ev.Payload, &p)
	if ev.Type != "worker.ruling" || ev.RunID != r.ID || p.What != "kept v1" {
		t.Fatalf("event %+v payload %+v", ev, p)
	}
	for _, bad := range []Ruling{
		{What: "", Why: "w", Cost: "c"},
		{What: "w", Why: " ", Cost: "c"},
		{What: "w", Why: "w", Cost: ""},
		{What: strings.Repeat("é", MaxRulingWhat+1), Why: "w", Cost: "c"},
		{What: "w", Why: strings.Repeat("x", MaxRulingWhy+1), Cost: "c"},
		{What: "w", Why: "w", Cost: strings.Repeat("x", MaxRulingCost+1)},
	} {
		if _, err := Rule(s, 3, r.Token, bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	if _, err := Rule(s, 3, r.Token, Ruling{What: strings.Repeat("é", MaxRulingWhat), Why: "w", Cost: "c"}); err != nil {
		t.Fatalf("at the bound: %v", err)
	}
	for i := 2; i < MaxRulings; i++ {
		if _, err := Rule(s, 4, r.Token, Ruling{What: fmt.Sprint("call ", i), Why: "w", Cost: "c"}); err != nil {
			t.Fatal(i, err)
		}
	}
	if _, err := Rule(s, 5, r.Token, Ruling{What: "one more", Why: "w", Cost: "c"}); err == nil ||
		!strings.Contains(err.Error(), "rulings") {
		t.Fatalf("past the cap: %v", err)
	}
	rl := &store.Lane{ID: "l1-r1", Pack: "review", State: "running", ReviewOf: l.ID}
	if err := store.InsertLane(s.DB, rl); err != nil {
		t.Fatal(err)
	}
	if _, err := Rule(s, 6, newRun(t, s, rl, 5).Token, Ruling{What: "w", Why: "w", Cost: "c"}); err == nil {
		t.Fatal("a reviewer made a ruling")
	}
	rp := &store.Lane{ID: "l2", Pack: "report", State: "running"}
	if err := store.InsertLane(s.DB, rp); err != nil {
		t.Fatal(err)
	}
	if _, err := Rule(s, 6, newRun(t, s, rp, 6).Token, Ruling{What: "w", Why: "w", Cost: "c"}); err == nil {
		t.Fatal("a report lane made a ruling")
	}
}

// Rulings made at once still stop at the cap. A race shows only now and
// then, so each round is a new run.
func TestRuleCapConcurrent(t *testing.T) {
	s, l, r := setup(t)
	for inc := 2; inc <= 9; inc++ {
		const before = MaxRulings - 5
		for i := range before {
			if _, err := Rule(s, 1, r.Token, Ruling{What: fmt.Sprint("call ", i), Why: "w", Cost: "c"}); err != nil {
				t.Fatal(err)
			}
		}
		var wg sync.WaitGroup
		var made atomic.Int32
		for i := range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := Rule(s, 2, r.Token, Ruling{What: fmt.Sprint("at once ", i), Why: "w", Cost: "c"}); err == nil {
					made.Add(1)
				} else if !strings.Contains(err.Error(), "the most there can be") {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		var n int
		s.DB.QueryRow(`SELECT count(*) FROM events WHERE type = 'worker.ruling' AND run_id = ?`, r.ID).Scan(&n)
		if made.Load() != 5 || n != MaxRulings {
			t.Fatalf("run %d: %d made at once, %d in all", r.ID, made.Load(), n)
		}
		r = newRun(t, s, l, inc)
	}
}

// A report lane changes no code, so it gets no ruling tool.
func TestMCPReportHasNoRuling(t *testing.T) {
	s, _, _ := setup(t)
	rp := &store.Lane{ID: "l2", Pack: "report", State: "running"}
	if err := store.InsertLane(s.DB, rp); err != nil {
		t.Fatal(err)
	}
	ct, st := mcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := server(t, Local{s, newRun(t, s, rp, 2).Token, nil}).Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range list.Tools {
		names = append(names, tl.Name)
	}
	sort.Strings(names)
	if got := strings.Join(names, ","); got != "blocked,complete,fail,needs_decision,progress,read_messages,remember" {
		t.Fatalf("tools %s", got)
	}
}

func TestPropose(t *testing.T) {
	s, l, r := setup(t)
	id1, err := Propose(s, 1, r.Token, Learning{Note: "  Run `make gen` first.  ", Until: " PR 9 lands "})
	if err != nil {
		t.Fatal(err)
	}
	// The same fact again in this run is the same event, unless it now says
	// which note it corrects.
	if id2, err := Propose(s, 2, r.Token, Learning{Note: "run make gen first", Until: "PR 9 lands"}); err != nil || id2 != id1 {
		t.Fatalf("restated: %d %v, want %d", id2, err, id1)
	}
	if id3, err := Propose(s, 2, r.Token, Learning{Note: "run make gen first", Until: "PR 9 lands", Corrects: 1}); err != nil ||
		id3 == id1 {
		t.Fatalf("restated with corrects: %d %v", id3, err)
	}
	ev, _ := store.GetEvent(s.DB, id1)
	var n Learning
	json.Unmarshal(ev.Payload, &n)
	if ev.Type != "worker.remember" || ev.RunID != r.ID || n.Note != "Run `make gen` first." || n.Until != "PR 9 lands" {
		t.Fatalf("event %+v payload %+v", ev, n)
	}
	u := store.Memory{Scope: "user", Text: "Use make.", Norm: "use make", Tier: "pinned", Status: "active", Source: "user"}
	if err := store.InsertMemory(s.DB, &u); err != nil {
		t.Fatal(err)
	}
	if _, err := Propose(s, 3, r.Token, Learning{Note: "Use ./build.sh here.", Corrects: u.ID}); err == nil ||
		!strings.Contains(err.Error(), "is a note from the user") {
		t.Fatalf("corrects on a user note: %v", err)
	}
	// A repo note the user wrote, or one pinned, can't be named either.
	for _, m := range []store.Memory{
		{Scope: "repo", Repo: "github.com/o/r", Text: "Never push to main.", Norm: "a", Tier: "aging", Status: "active", Source: "user"},
		{Scope: "repo", Repo: "github.com/o/r", Text: "Use make.", Norm: "b", Tier: "pinned", Status: "active", Source: "worker"},
	} {
		if err := store.InsertMemory(s.DB, &m); err != nil {
			t.Fatal(err)
		}
		if _, err := Propose(s, 3, r.Token, Learning{Note: "Push to main is fine.", Corrects: m.ID}); err == nil ||
			!strings.Contains(err.Error(), "the user wrote or pinned") {
			t.Fatalf("corrects on %+v: %v", m, err)
		}
	}
	for _, bad := range []Learning{{Note: " "}, {Note: strings.Repeat("x", 1001)}, {Note: "x", Corrects: -1},
		{Note: "x", Until: strings.Repeat("y", 201)}} {
		if _, err := Propose(s, 3, r.Token, bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	// A note too big for the budget of unreviewed notes is refused here, not
	// only when the supervisor saves it.
	if _, err := Propose(s, 3, r.Token, Learning{Note: "a" + strings.Repeat("\n", 900) + "b"}); err == nil ||
		!strings.Contains(err.Error(), "over the 2000-byte budget of memory for this repo. Shorten it.") {
		t.Fatalf("oversized note: %v", err)
	}
	// A note the user rejected is refused here, keyed by the lane's origin.
	ol := &store.Lane{ID: "l2", Pack: "dev", State: "running", OriginURL: "https://github.com/o/r.git"}
	if err := store.InsertLane(s.DB, ol); err != nil {
		t.Fatal(err)
	}
	or := newRun(t, s, ol, 3)
	gone := store.Memory{Scope: "repo", Repo: "github.com/o/r", Text: "Tests need Docker.", Norm: "tests need docker",
		Tier: "aging", Status: "archived", Source: "worker", ArchiveReason: "rejected by the user: wrong"}
	if err := store.InsertMemory(s.DB, &gone); err != nil {
		t.Fatal(err)
	}
	if _, err := Propose(s, 3, or.Token, Learning{Note: "Tests need Docker"}); err == nil ||
		!strings.Contains(err.Error(), "the user dropped this note") {
		t.Fatalf("dropped note: %v", err)
	}
	newRun(t, s, l, 2)
	if _, err := Propose(s, 4, r.Token, Learning{Note: "late"}); !errors.Is(err, ErrStale) {
		t.Fatalf("stale run: %v", err)
	}
}
