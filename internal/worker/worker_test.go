package worker

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sort"
	"strings"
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
	l := &store.Lane{ID: "l1", Pack: "dev", State: "running"}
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

func TestMCPServer(t *testing.T) {
	s, l, r := setup(t)
	ctx := context.Background()
	call := func(token, tool string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		ct, st := mcp.NewInMemoryTransports()
		ss, err := NewServer(s, token, "test", func() int64 { return 10 }).Connect(ctx, st, nil)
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

	if got := text(call(r.Token, "", nil)); got != "blocked,complete,fail,needs_decision,progress,read_messages" {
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
	ss, err := NewServer(s, r.Token, "test", func() int64 { return 2 }).Connect(ctx, st, nil)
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
		{Kind: NeedsDecision, Question: "which?"}} {
		if _, err := Declare(s, 2, rr.Token, bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}

	ct, st := mcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := NewServer(s, rr.Token, "test", func() int64 { return 3 }).Connect(ctx, st, nil)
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
