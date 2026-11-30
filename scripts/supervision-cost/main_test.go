package main

import (
	"math"
	"os"
	"path/filepath"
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

// scanLines scans one transcript made of lines, with a window wide enough to
// hold every timestamp below.
func scanLines(asWork bool, lines ...string) *scanner {
	s := &scanner{
		since: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), until: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		marker: "WAKE", asWork: asWork, seen: map[string]callRef{}, sidechain: &turn{class: "sidechain"},
	}
	s.file(strings.NewReader(strings.Join(lines, "\n") + "\n"))
	return s
}

func prompt(extra, text string) string {
	return `{"type":"user","timestamp":"2026-11-12T00:00:00Z"` + extra + `,"message":{"content":` + text + `}}`
}

func reply(id, model, usage string) string {
	return `{"type":"assistant","timestamp":"2026-11-12T00:00:01Z","message":{"id":"` + id + `","model":"` + model + `","content":[],"usage":` + usage + `}}`
}

const oneOut = `{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":1}`

func classes(s *scanner) string {
	var c []string
	for _, t := range s.turns {
		c = append(c, t.class)
	}
	return strings.Join(c, ",")
}

func TestClassifyEachRule(t *testing.T) {
	for _, c := range []struct{ name, line, want string }{
		{"turnOrigin alone", prompt(`,"turnOrigin":"task_notification"`, `"done"`), "supervision"},
		{"notification prefix alone", prompt("", `"  <task-notification>x</task-notification>"`), "supervision"},
		{"marker alone", prompt("", `"please WAKE now"`), "supervision"},
		{"plain prompt", prompt(`,"turnOrigin":"human"`, `"hi"`), "captain"},
	} {
		if got := classes(scanLines(false, c.line, reply("m", "claude-opus-5-5", oneOut))); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
	// A compaction summary, by its flag or by its text, continues the turn.
	for _, compact := range []string{
		prompt(`,"isCompactSummary":true`, `"summary"`),
		prompt("", `"This session is being continued from a previous conversation."`),
	} {
		s := scanLines(false, prompt("", `"WAKE"`), reply("a", "claude-opus-5-5", oneOut), compact, reply("b", "claude-opus-5-5", oneOut))
		if got := classes(s); got != "supervision" || len(s.turns[0].calls) != 2 {
			t.Errorf("compaction: turns %s, %d calls", got, len(s.turns[0].calls))
		}
	}
}

func TestCallsWithoutPrompt(t *testing.T) {
	// A resumed session can open with calls before any prompt.
	for asWork, want := range map[bool]string{false: "captain", true: "work"} {
		if got := classes(scanLines(asWork, reply("a", "claude-opus-5-5", oneOut))); got != want {
			t.Errorf("asWork=%v: %s, want %s", asWork, got, want)
		}
	}
	if got := classes(scanLines(false, reply("a", "<synthetic>", oneOut))); got != "" {
		t.Errorf("synthetic call made turns %q", got)
	}
}

func TestCacheWriteSplit(t *testing.T) {
	split := `{"input_tokens":0,"cache_creation_input_tokens":1000,"cache_read_input_tokens":0,"output_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":300,"ephemeral_1h_input_tokens":700}}`
	odd := `{"input_tokens":0,"cache_creation_input_tokens":1000,"cache_read_input_tokens":0,"output_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":1,"ephemeral_1h_input_tokens":1}}`
	s := scanLines(false, prompt("", `"hi"`), reply("a", "claude-opus-5-5", split), reply("b", "claude-opus-5-5", odd))
	if u := s.turns[0].calls[0].u; u.W5m != 300 || u.W1h != 700 {
		t.Errorf("split: %+v", u)
	}
	// A split that doesn't add up counts as 5-minute writes.
	if u := s.turns[0].calls[1].u; u.W5m != 1000 || u.W1h != 0 {
		t.Errorf("odd split: %+v", u)
	}
}

func TestEveryRate(t *testing.T) {
	want := map[string][5]float64{
		"claude-opus-5-5":   {4, 5, 8, 0.20, 20},
		"claude-sonnet-5-5": {2, 2.50, 4, 0.10, 10},
		"claude-haiku-5-5":  {0.10, 0.125, 0.20, 0.01, 0.50},
	}
	for model, rates := range want {
		for i, r := range rates {
			// 100k tokens of one class, at the edge of Haiku's short tier.
			var u usage
			class := []*int64{&u.In, &u.W5m, &u.W1h, &u.Read, &u.Out}
			*class[i] = 100_000
			got, _ := cost(model, u)
			if math.Abs(got[i]-r/10) > 1e-12 {
				t.Errorf("%s class %d: $%v for 100k tokens, want $%v", model, i, got[i], r/10)
			}
		}
	}
	// One token over the edge, Haiku prices the whole call at its long tier.
	for i, r := range []float64{0.50, 0.625, 1, 0.05, 2.50} {
		var u usage
		class := []*int64{&u.In, &u.W5m, &u.W1h, &u.Read, &u.Out}
		*class[i] = 1_000_000
		if i == 4 {
			u.Read = 100_001
		}
		got, _ := cost("claude-haiku-5-5", u)
		if math.Abs(got[i]-r) > 1e-12 {
			t.Errorf("haiku long class %d: $%v for 1M tokens, want $%v", i, got[i], r)
		}
	}
}

func TestTurnUnderFirstModel(t *testing.T) {
	s := scanLines(false, prompt("", `"hi"`), reply("a", "claude-opus-5-5", oneOut), reply("b", "claude-sonnet-5-5", oneOut))
	st := newStats()
	st.addTurn(s.turns[0], true)
	if st.byModel["claude-opus-5-5"].turns != 1 || st.byModel["claude-sonnet-5-5"].turns != 0 || st.byModel["claude-sonnet-5-5"].calls != 1 {
		t.Errorf("by model: opus %+v, sonnet %+v", st.byModel["claude-opus-5-5"], st.byModel["claude-sonnet-5-5"])
	}
}

func TestQuantile(t *testing.T) {
	v := []float64{10, 9, 8, 7, 6, 5, 4, 3, 2, 1}
	if quantile(v, 0.5) != 5 || quantile(v, 0.9) != 9 || quantile(v, 1) != 10 || quantile(nil, 0.5) != 0 {
		t.Errorf("quantiles %v %v %v", quantile(v, 0.5), quantile(v, 0.9), quantile(v, 1))
	}
}

func TestReprice(t *testing.T) {
	u := `{"input_tokens":0,"cache_creation_input_tokens":1000,"cache_read_input_tokens":9000,"output_tokens":100}`
	s := scanLines(false, prompt("", `"WAKE"`), reply("a", "claude-opus-5-5", u), prompt("", `"hi"`), reply("b", "claude-opus-5-5", u))
	for _, c := range []struct {
		name  string
		model string
		hit   float64
		want  float64
	}{
		// Opus 5.5: 1000 writes at $5, 9000 reads at $0.20, 100 output at $20.
		{"own split", "", -1, 1000*5 + 9000*0.20 + 100*20},
		{"sonnet", "claude-sonnet-5-5", -1, 1000*2.50 + 9000*0.10 + 100*10},
		{"no caching", "", -2, 10000*4 + 100*20},
		{"80% reads", "", 0.8, 2000*5 + 8000*0.20 + 100*20},
	} {
		// Only the supervision turn counts.
		if got := reprice(s.turns, "supervision", c.model, c.hit); math.Abs(got-c.want/1e6) > 1e-12 {
			t.Errorf("%s: %v, want %v", c.name, got, c.want/1e6)
		}
	}
}

func TestReportFigures(t *testing.T) {
	// Two supervision turns of one Opus call each: 100k 5m writes ($0.50),
	// 900k reads ($0.18) and 10k output ($0.20), so $0.88 a turn. One captain
	// turn of 100k output, $2.
	sup := call{"claude-opus-5-5", usage{W5m: 100_000, Read: 900_000, Out: 10_000}}
	s := &scanner{sidechain: &turn{class: "sidechain"}, turns: []*turn{
		{class: "supervision", calls: []call{sup}},
		{class: "supervision", calls: []call{sup}},
		{class: "captain", calls: []call{{"claude-opus-5-5", usage{Out: 100_000}}}},
	}}
	var b strings.Builder
	report(&b, s, 4, 2, 1, 0)
	out := b.String()
	for _, want := range []string{
		"supervision   0.00      1.00      0.00        0.36     0.40      1.76  46.8%",
		"turns per wall-clock hour 0.50, dollars per wall-clock hour 0.44",
		"per merged PR (2): 1.0 turns, $0.88",
		"cache-read share of prompt tokens: 90.0%",
		// 80% reads of each 1M prompt: 800k at $0.20, 200k writes at $5.
		"80% reads, rest 5m writes           2.72    1.3600    1.36",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}
}

func TestRunArgs(t *testing.T) {
	dir := t.TempDir()
	empty, full := filepath.Join(dir, "empty"), filepath.Join(dir, "full")
	os.MkdirAll(filepath.Join(empty, "memory"), 0o755)
	os.MkdirAll(full, 0o755)
	os.WriteFile(filepath.Join(full, "s.jsonl"), []byte(sample), 0o644)
	window := []string{"-since", "2026-11-12", "-until", "2026-11-13"}
	for _, c := range []struct {
		name string
		args []string
		code int
	}{
		// A directory with only memory files is skipped.
		{"empty dir skipped", append(window, "--", empty, full), 0},
		{"no transcripts anywhere", append(window, "--", empty), 1},
		{"missing dir", append(window, "--", full, filepath.Join(dir, "gone")), 1},
		{"bad -as", append(window, "-as", "wrk", "--", full), 2},
		{"empty window", []string{"-since", "2026-11-12", "-until", "2026-11-12", "--", full}, 2},
		{"no dirs", window, 2},
	} {
		var out, errs strings.Builder
		if got := run(c.args, &out, &errs); got != c.code {
			t.Errorf("%s: exit %d, want %d (%s)", c.name, got, c.code, errs.String())
		}
		if strings.Contains(errs.String(), dir) {
			t.Errorf("%s: error names a path: %s", c.name, errs.String())
		}
	}
}
