package main

import (
	"math"
	"strings"
	"testing"
	"time"
)

const sample = `{"type":"user","timestamp":"2026-11-12T01:00:00Z","turnOrigin":"human","message":{"content":"hello"}}
{"type":"assistant","timestamp":"2026-11-12T01:00:01Z","requestId":"r1","message":{"id":"m1","model":"claude-opus-5-5","content":[],"usage":{"input_tokens":10,"cache_creation_input_tokens":1000,"cache_read_input_tokens":0,"output_tokens":5,"cache_creation":{"ephemeral_5m_input_tokens":1000,"ephemeral_1h_input_tokens":0}}}}
{"type":"assistant","timestamp":"2026-11-12T01:00:01Z","requestId":"r1","message":{"id":"m1","model":"claude-opus-5-5","content":[],"usage":{"input_tokens":10,"cache_creation_input_tokens":1000,"cache_read_input_tokens":0,"output_tokens":50,"cache_creation":{"ephemeral_5m_input_tokens":1000,"ephemeral_1h_input_tokens":0}}}}
{"type":"user","timestamp":"2026-11-12T01:00:02Z","message":{"content":[{"type":"tool_result","content":"x"}]}}
{"type":"user","timestamp":"2026-11-12T01:00:02Z","isMeta":true,"message":{"content":"meta"}}
{"type":"user","timestamp":"2026-11-12T02:00:00Z","turnOrigin":"task_notification","message":{"content":"<task-notification>done</task-notification>"}}
{"type":"assistant","timestamp":"2026-11-12T02:00:01Z","requestId":"r2","message":{"id":"m2","model":"claude-opus-5-5","content":[],"usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":2000,"output_tokens":100}}}
{"type":"user","timestamp":"2026-11-12T02:00:02Z","isCompactSummary":true,"message":{"content":"This session is being continued from a previous conversation."}}
{"type":"assistant","timestamp":"2026-11-12T02:00:03Z","requestId":"r3","message":{"id":"m3","model":"claude-opus-5-5","content":[],"usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":1000,"output_tokens":0}}}
{"type":"user","timestamp":"2026-11-12T03:00:00Z","message":{"content":[{"type":"text","text":"FIRSTMATE SUPERVISION WAKE: check"}]}}
{"type":"assistant","timestamp":"2026-11-12T03:00:01Z","requestId":"r4","isSidechain":true,"message":{"id":"m4","model":"claude-sonnet-5-5","content":[],"usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":1000}}}
{"type":"assistant","timestamp":"2026-11-12T03:00:02Z","requestId":"r5","message":{"id":"m5","model":"claude-sonnet-5-5","content":[],"usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":1000}}}
{"type":"assistant","timestamp":"2026-11-13T00:00:00Z","requestId":"r6","message":{"id":"m6","model":"claude-sonnet-5-5","content":[],"usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":1000}}}
not json
`

func scan(asWork bool) *scanner {
	s := &scanner{
		since:     time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC),
		until:     time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC),
		marker:    "FIRSTMATE SUPERVISION WAKE",
		asWork:    asWork,
		seen:      map[string]callRef{},
		sidechain: &turn{class: "sidechain"},
	}
	s.file(strings.NewReader(sample))
	return s
}

func turnCost(t *turn) float64 {
	var d float64
	for _, c := range t.calls {
		cd, _ := cost(c.model, c.u)
		for _, x := range cd {
			d += x
		}
	}
	return d
}

func TestClassifyDedupeAndPrice(t *testing.T) {
	s := scan(false)
	var classes []string
	for _, tr := range s.turns {
		classes = append(classes, tr.class)
	}
	// The compaction summary continues the notification turn, and the call
	// at the window end is left out.
	if got := strings.Join(classes, ","); got != "captain,supervision,supervision" {
		t.Fatalf("classes = %s", got)
	}
	if s.badLines != 1 {
		t.Errorf("badLines = %d, want 1", s.badLines)
	}
	// m1 appears twice: one call, with the larger output count.
	captain := s.turns[0]
	if len(captain.calls) != 1 || captain.calls[0].u.Out != 50 {
		t.Fatalf("captain calls = %+v", captain.calls)
	}
	// Opus 5.5: 10 input at $4, 1000 5m writes at $5, 50 output at $20.
	want := (10*4 + 1000*5 + 50*20) / 1e6
	if got := turnCost(captain); math.Abs(got-want) > 1e-12 {
		t.Errorf("captain cost = %v, want %v", got, want)
	}
	if n := len(s.turns[1].calls); n != 2 {
		t.Errorf("notification turn calls = %d, want 2", n)
	}
	if n := len(s.sidechain.calls); n != 1 {
		t.Errorf("sidechain calls = %d, want 1", n)
	}
	// Sonnet 5.5 output is $10 a million.
	if got := turnCost(s.turns[2]); math.Abs(got-0.01) > 1e-12 {
		t.Errorf("wake cost = %v, want 0.01", got)
	}
}

func TestAsWork(t *testing.T) {
	for _, tr := range scan(true).turns {
		if tr.class != "work" {
			t.Fatalf("class = %s, want work", tr.class)
		}
	}
}

func TestHaikuLongPrompt(t *testing.T) {
	short, _ := cost("claude-haiku-5-5", usage{Read: 100_000, Out: 1_000_000})
	long, _ := cost("claude-haiku-5-5", usage{Read: 100_001, Out: 1_000_000})
	if short[4] != 0.50 || long[4] != 2.50 {
		t.Errorf("haiku output = %v short, %v long", short[4], long[4])
	}
	if _, ok := cost("claude-unknown", usage{Out: 1}); ok {
		t.Error("unknown model priced")
	}
}

func TestReport(t *testing.T) {
	var b strings.Builder
	report(&b, scan(false), 24, 2, 1, 0)
	out := b.String()
	for _, want := range []string{"supervision      2", "per merged PR (2)", "all haiku-5-5"} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}
}
