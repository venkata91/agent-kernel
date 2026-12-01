package worker

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/venkata91/agent-kernel/internal/store"
)

// connect serves k's tools to an in-memory client and lists their names.
func connect(t *testing.T, k Kernel) (*mcp.ClientSession, string) {
	t.Helper()
	ct, st := mcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := server(t, k).Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range list.Tools {
		names = append(names, tl.Name)
	}
	sort.Strings(names)
	return cs, strings.Join(names, ",")
}

func lastDeclaration(t *testing.T, s *store.Store, laneID string) Declaration {
	t.Helper()
	evs, err := store.ListEvents(s.DB, "", laneID, 10)
	var d Declaration
	if err != nil || len(evs) == 0 || json.Unmarshal(evs[0].Payload, &d) != nil {
		t.Fatalf("events %+v, %v", evs, err)
	}
	return d
}

var subject = JudgeSubject{Lane: "l1", Head: "abc", Occurrence: "l1-r1"}

func TestJudgeCheck(t *testing.T) {
	spec := JudgeSpec{Class: "review_done", Subject: subject, Refs: 2, Actions: []string{"fix", "proceed", "escalate"}}
	ok := []Judgement{
		{Action: "fix", Subject: subject, Confidence: "high", Items: []store.VerdictItem{{Ref: 1, Disposition: "must_fix"},
			{Ref: 2, Disposition: "nit", Note: " minor "}}},
		{Action: "proceed", Subject: subject, Confidence: "low", Items: []store.VerdictItem{{Ref: 2, Disposition: "nit"}}},
		{Action: "escalate", Subject: subject, Confidence: "high", Reason: "needs a product call"},
		{Action: Undecided, Subject: subject},
	}
	for _, j := range ok {
		if err := spec.Check(&j); err != nil {
			t.Errorf("%+v: %v", j, err)
		}
	}
	long := strings.Repeat("x", MaxJudgeReason+1)
	bad := map[string]Judgement{
		"not an action":   {Action: "rereview", Subject: subject, Confidence: "high"},
		"subject":         {Action: "escalate", Subject: JudgeSubject{Lane: "l1"}, Confidence: "high"},
		"shorten":         {Action: "escalate", Subject: subject, Confidence: "high", Reason: long},
		"confidence":      {Action: "escalate", Subject: subject},
		"refs are 1 to 2": {Action: "fix", Subject: subject, Confidence: "high", Items: []store.VerdictItem{{Ref: 3, Disposition: "must_fix"}}},
		"twice": {Action: "fix", Subject: subject, Confidence: "high", Items: []store.VerdictItem{{Ref: 1, Disposition: "must_fix"},
			{Ref: 1, Disposition: "nit"}}},
		"disposition":    {Action: "fix", Subject: subject, Confidence: "high", Items: []store.VerdictItem{{Ref: 1, Disposition: "maybe"}}},
		"at least one":   {Action: "fix", Subject: subject, Confidence: "high", Items: []store.VerdictItem{{Ref: 1, Disposition: "nit"}}},
		"use fix":        {Action: "proceed", Subject: subject, Confidence: "high", Items: []store.VerdictItem{{Ref: 1, Disposition: "must_fix"}}},
		"takes no items": {Action: Undecided, Subject: subject, Items: []store.VerdictItem{{Ref: 1, Disposition: "nit"}}},
		"note is 201":    {Action: "fix", Subject: subject, Confidence: "high", Items: []store.VerdictItem{{Ref: 1, Disposition: "must_fix", Note: strings.Repeat("n", MaxJudgeNote+1)}}},
	}
	for want, j := range bad {
		if err := spec.Check(&j); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	noRefs := JudgeSpec{Subject: subject, Actions: []string{"wait"}}
	if err := noRefs.Check(&Judgement{Action: "wait", Subject: subject, Confidence: "high",
		Items: []store.VerdictItem{{Ref: 1, Disposition: "nit"}}}); err == nil || !strings.Contains(err.Error(), "numbers no items") {
		t.Errorf("items without refs: %v", err)
	}
}

func TestRenderFindings(t *testing.T) {
	got := RenderFindings([]store.Finding{{Where: "a.go:3", Text: "drops the error", Severity: SevBlocking},
		{Text: "name it x", Severity: SevNit}})
	if want := "1. [blocking] a.go:3: drops the error\n2. [nit] name it x"; got != want {
		t.Fatalf("%q", got)
	}
}

// A review with severities takes findings, each with a severity, through
// request_changes; one without takes text only.
func TestSeverityFindings(t *testing.T) {
	s, _, r := setup(t)
	if _, err := Declare(s, 1, r.Token, Declaration{Kind: Complete, Verdict: VerdictChanges,
		Findings: []store.Finding{{Text: "x", Severity: SevNit}}}); err == nil {
		t.Fatal("findings on a dev lane")
	}
	plain := &store.Lane{ID: "l1-r1", Pack: "review", State: "running", ReviewOf: "l1"}
	sev := &store.Lane{ID: "l1-r2", Pack: "review", State: "running", ReviewOf: "l1", Severities: true}
	for _, l := range []*store.Lane{plain, sev} {
		if err := store.InsertLane(s.DB, l); err != nil {
			t.Fatal(err)
		}
	}
	pr, sr := newRun(t, s, plain, 2), newRun(t, s, sev, 3)
	if _, err := Declare(s, 2, pr.Token, Declaration{Kind: Complete, Verdict: VerdictChanges,
		Findings: []store.Finding{{Text: "x", Severity: SevBlocking}}}); err == nil || !strings.Contains(err.Error(), "as text") {
		t.Fatalf("findings on a plain review: %v", err)
	}
	for _, bad := range []Declaration{
		{Kind: Complete, Verdict: VerdictChanges, Note: "text only"},
		{Kind: Complete, Verdict: VerdictChanges, Findings: []store.Finding{{Text: "x", Severity: "major"}}},
		{Kind: Complete, Verdict: VerdictChanges, Findings: []store.Finding{{Text: " ", Severity: SevNit}}},
		{Kind: Complete, Verdict: VerdictApprove, Note: "ok", Findings: []store.Finding{{Text: "x", Severity: SevNit}}},
	} {
		if _, err := Declare(s, 2, sr.Token, bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}

	cs, tools := connect(t, Local{s, sr.Token, func() int64 { return 3 }})
	if tools != "approve,blocked,progress,request_changes" {
		t.Fatalf("tools %s", tools)
	}
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "request_changes", Arguments: map[string]any{
		"findings": []map[string]any{{"where": "a.go:3", "text": "drops the error", "severity": "blocking"},
			{"text": "rename", "severity": "nit"}}}})
	if err != nil || res.IsError {
		t.Fatalf("request_changes: %v %+v", err, res)
	}
	d := lastDeclaration(t, s, sev.ID)
	if d.Verdict != VerdictChanges || len(d.Findings) != 2 || d.Note != "1. [blocking] a.go:3: drops the error\n2. [nit] rename" {
		t.Fatalf("%+v", d)
	}
}

// A judge lane's run has its verdict tools and nothing else, and its
// declarations are checked against its spec.
func TestJudgeTools(t *testing.T) {
	s, _, r := setup(t)
	spec := JudgeSpec{Class: "review_done", Tier: "cheap", Subject: subject, Refs: 1, Actions: []string{"fix", "escalate"}}
	raw, _ := json.Marshal(spec)
	jl := &store.Lane{ID: "l1-j1", Pack: "judge", State: "running", JudgeOf: "l1", Judge: string(raw)}
	if err := store.InsertLane(s.DB, jl); err != nil {
		t.Fatal(err)
	}
	jr := newRun(t, s, jl, 2)
	if _, err := Declare(s, 1, r.Token, Declaration{Kind: Complete, Note: "x",
		Judgement: &Judgement{Action: "fix", Subject: subject}}); err == nil {
		t.Fatal("judgement on a dev lane")
	}
	for _, bad := range []Declaration{{Kind: Complete, Note: "done"}, {Kind: Progress, Note: "thinking"},
		{Kind: Complete, Judgement: &Judgement{Action: "proceed", Subject: subject, Confidence: "high"}},
		{Kind: Complete, Verdict: VerdictApprove, Judgement: &Judgement{Action: Undecided, Subject: subject}}} {
		if _, err := Declare(s, 2, jr.Token, bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	if _, err := Propose(s, 2, jr.Token, Learning{Note: "x"}); err == nil || !strings.Contains(err.Error(), "judging") {
		t.Fatalf("judge's note: %v", err)
	}

	cs, tools := connect(t, Local{s, jr.Token, func() int64 { return 3 }})
	if tools != "escalate,fix,undecided" {
		t.Fatalf("tools %s", tools)
	}
	ctx := context.Background()
	sub := map[string]any{"lane": "l1", "head": "abc", "occurrence": "l1-r1"}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "fix", Arguments: map[string]any{"subject": sub,
		"reason": "x", "confidence": "high", "items": []map[string]any{{"ref": 1, "disposition": "nit"}}}})
	if err != nil || !res.IsError {
		t.Fatalf("fix without must_fix: %v %+v", err, res)
	}
	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "fix", Arguments: map[string]any{"subject": sub,
		"reason": "a real bug", "confidence": "high", "items": []map[string]any{{"ref": 1, "disposition": "must_fix"}}}})
	if err != nil || res.IsError {
		t.Fatalf("fix: %v %+v", err, res)
	}
	d := lastDeclaration(t, s, jl.ID)
	if d.Kind != Complete || d.Judgement == nil || d.Judgement.Action != "fix" || d.Judgement.Items[0].Ref != 1 {
		t.Fatalf("%+v", d)
	}
}
