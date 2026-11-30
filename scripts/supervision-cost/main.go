// Command supervision-cost totals the model spend recorded in Claude Code
// transcripts (*.jsonl, searched recursively under each directory given) and
// splits it into supervision turns and captain turns. It prints aggregates
// only: no paths, session ids or transcript text.
//
// A turn starts at a user entry that is not a tool result, not meta and not
// a sidechain entry, and runs until the next one. It is a supervision turn
// when its turnOrigin is "task_notification", or its text starts with
// "<task-notification>" or contains -marker. A compaction summary continues
// the turn it interrupted. Every other turn is a captain turn. With
// -as work, every turn counts as work (for worker and reviewer transcripts).
// Sidechain (subagent) calls are counted on their own line and included in
// the total.
//
// Model calls are deduplicated by message id (plus requestId where an entry
// has one), since Claude Code writes one entry per content block. Each call
// is priced by its own model at the rates in the prices table. A turn that
// starts before -since counts with only its calls inside the window.
//
//	go run ./scripts/supervision-cost -since 2026-11-12 -until 2026-11-30 -prs 100 -- DIR...
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	iofs "io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Dollars per million tokens, from
// https://platform.claude.com/docs/en/about-claude/pricing, read 2026-11-30.
type rate struct{ in, w5m, w1h, read, out float64 }

type price struct {
	base rate
	// long applies to the whole call when its prompt (input plus cache
	// writes and reads) is over longOver tokens. Zero means no long tier.
	long     rate
	longOver int64
}

var prices = map[string]price{
	"claude-opus-5-5":   {base: rate{4, 5, 8, 0.20, 20}},
	"claude-sonnet-5-5": {base: rate{2, 2.50, 4, 0.10, 10}},
	"claude-haiku-5-5":  {base: rate{0.10, 0.125, 0.20, 0.01, 0.50}, long: rate{0.50, 0.625, 1, 0.05, 2.50}, longOver: 100_000},
}

type usage struct {
	In, W5m, W1h, Read, Out int64
}

func (u usage) prompt() int64 { return u.In + u.W5m + u.W1h + u.Read }
func (u usage) total() int64  { return u.prompt() + u.Out }

func (u *usage) add(v usage) {
	u.In += v.In
	u.W5m += v.W5m
	u.W1h += v.W1h
	u.Read += v.Read
	u.Out += v.Out
}

// cost returns the dollars for one call at model's rates, per token class.
func cost(model string, u usage) ([5]float64, bool) {
	p, ok := prices[model]
	if !ok {
		return [5]float64{}, false
	}
	r := p.base
	if p.longOver > 0 && u.prompt() > p.longOver {
		r = p.long
	}
	m := 1e-6
	return [5]float64{float64(u.In) * r.in * m, float64(u.W5m) * r.w5m * m, float64(u.W1h) * r.w1h * m, float64(u.Read) * r.read * m, float64(u.Out) * r.out * m}, true
}

type call struct {
	model string
	u     usage
}

type turn struct {
	class string
	calls []call
}

type entry struct {
	Type             string          `json:"type"`
	Timestamp        time.Time       `json:"timestamp"`
	IsMeta           bool            `json:"isMeta"`
	IsSidechain      bool            `json:"isSidechain"`
	IsCompactSummary bool            `json:"isCompactSummary"`
	TurnOrigin       string          `json:"turnOrigin"`
	RequestID        string          `json:"requestId"`
	Message          json.RawMessage `json:"message"`
}

type message struct {
	ID      string          `json:"id"`
	Model   string          `json:"model"`
	Content json.RawMessage `json:"content"`
	Usage   *struct {
		Input         int64 `json:"input_tokens"`
		CacheCreation int64 `json:"cache_creation_input_tokens"`
		CacheRead     int64 `json:"cache_read_input_tokens"`
		Output        int64 `json:"output_tokens"`
		Split         *struct {
			W5m int64 `json:"ephemeral_5m_input_tokens"`
			W1h int64 `json:"ephemeral_1h_input_tokens"`
		} `json:"cache_creation"`
	} `json:"usage"`
}

type callRef struct {
	t *turn
	i int
}

type scanner struct {
	since, until time.Time
	marker       string
	asWork       bool
	seen         map[string]callRef
	turns        []*turn
	sidechain    *turn
	sessions     int
	badLines     int
}

const compactLead = "This session is being continued"

// userText returns the prompt text of a user entry and whether it is a tool
// result rather than a prompt.
func userText(raw json.RawMessage) (string, bool) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, false
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return "", false
	}
	var b strings.Builder
	for _, bl := range blocks {
		if bl.Type == "tool_result" {
			return "", true
		}
		b.WriteString(bl.Text)
	}
	return b.String(), false
}

func (s *scanner) classify(e entry, text string) string {
	if s.asWork {
		return "work"
	}
	if e.TurnOrigin == "task_notification" ||
		strings.HasPrefix(strings.TrimSpace(text), "<task-notification>") ||
		(s.marker != "" && strings.Contains(text, s.marker)) {
		return "supervision"
	}
	return "captain"
}

func (s *scanner) file(r io.Reader) {
	var cur *turn
	used := false
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			s.line(line, &cur, &used)
		}
		if err != nil {
			break
		}
	}
	if used {
		s.sessions++
	}
}

func (s *scanner) line(line []byte, cur **turn, used *bool) {
	var e entry
	if err := json.Unmarshal(line, &e); err != nil {
		s.badLines++
		return
	}
	var m message
	if len(e.Message) > 0 {
		_ = json.Unmarshal(e.Message, &m)
	}
	switch e.Type {
	case "user":
		if e.IsMeta || e.IsSidechain {
			return
		}
		text, toolResult := userText(m.Content)
		if toolResult {
			return
		}
		compact := e.IsCompactSummary || strings.HasPrefix(text, compactLead)
		if compact && *cur != nil {
			// A compaction summary continues the turn it interrupted.
			return
		}
		*cur = &turn{class: s.classify(e, text)}
		s.turns = append(s.turns, *cur)
	case "assistant":
		if m.Usage == nil || m.Model == "" || m.Model == "<synthetic>" {
			return
		}
		if e.Timestamp.Before(s.since) || !e.Timestamp.Before(s.until) {
			return
		}
		u := usage{In: m.Usage.Input, Read: m.Usage.CacheRead, Out: m.Usage.Output}
		if sp := m.Usage.Split; sp != nil && sp.W5m+sp.W1h == m.Usage.CacheCreation {
			u.W5m, u.W1h = sp.W5m, sp.W1h
		} else {
			u.W5m = m.Usage.CacheCreation
		}
		t := *cur
		if e.IsSidechain {
			t = s.sidechain
		} else if t == nil {
			// Calls before any prompt in this file, as after a resume.
			t = &turn{class: "captain"}
			if s.asWork {
				t.class = "work"
			}
			*cur = t
			s.turns = append(s.turns, t)
		}
		key := m.ID + "|" + e.RequestID
		if r, ok := s.seen[key]; ok {
			// Keep the largest output count seen for a repeated call.
			if c := &r.t.calls[r.i]; c.u.Out < u.Out {
				c.u.Out = u.Out
			}
			return
		}
		s.seen[key] = callRef{t, len(t.calls)}
		t.calls = append(t.calls, call{model: m.Model, u: u})
		*used = true
	}
}

type stats struct {
	turns, calls   int
	u              usage
	dollars        [5]float64
	unpriced       int
	perTurnDollars []float64
	perTurnTokens  []float64
	perTurnCalls   []float64
	perTurnOutput  []float64
	byModel        map[string]*modelStats
}

type modelStats struct {
	turns, calls int
	tokens       int64
	dollars      float64
	perTurn      []float64
}

func newStats() *stats { return &stats{byModel: map[string]*modelStats{}} }

func (st *stats) addTurn(t *turn, perTurn bool) {
	if len(t.calls) == 0 {
		return
	}
	st.turns++
	var d float64
	var tu usage
	for _, c := range t.calls {
		st.calls++
		st.u.add(c.u)
		tu.add(c.u)
		bm := st.byModel[c.model]
		if bm == nil {
			bm = &modelStats{}
			st.byModel[c.model] = bm
		}
		bm.calls++
		bm.tokens += c.u.total()
		cd, ok := cost(c.model, c.u)
		if !ok {
			st.unpriced++
			continue
		}
		for i := range cd {
			st.dollars[i] += cd[i]
			bm.dollars += cd[i]
			d += cd[i]
		}
	}
	if perTurn {
		// A turn is counted under the model of its first call.
		bm := st.byModel[t.calls[0].model]
		bm.turns++
		bm.perTurn = append(bm.perTurn, d)
	}
	if perTurn {
		st.perTurnDollars = append(st.perTurnDollars, d)
		st.perTurnTokens = append(st.perTurnTokens, float64(tu.total()))
		st.perTurnCalls = append(st.perTurnCalls, float64(len(t.calls)))
		st.perTurnOutput = append(st.perTurnOutput, float64(tu.Out))
	}
}

func (st *stats) sum() float64 {
	var s float64
	for _, d := range st.dollars {
		s += d
	}
	return s
}

// quantile is the nearest-rank quantile of v.
func quantile(v []float64, q float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	i := int(math.Ceil(q*float64(len(s)))) - 1
	if i < 0 {
		i = 0
	}
	return s[i]
}

func mean(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	var s float64
	for _, x := range v {
		s += x
	}
	return s / float64(len(v))
}

// reprice prices the calls of st's turns under another model, and with the
// cache-read share of each call's prompt set to hit (the rest a 5m cache
// write). hit < 0 keeps each call's own token split. hit == -2 prices the
// whole prompt as uncached input.
func reprice(turns []*turn, class, model string, hit float64) float64 {
	var d float64
	for _, t := range turns {
		if t.class != class {
			continue
		}
		for _, c := range t.calls {
			u := c.u
			p := u.prompt()
			switch {
			case hit == -2:
				u = usage{In: p, Out: u.Out}
			case hit >= 0:
				r := int64(math.Round(hit * float64(p)))
				u = usage{Read: r, W5m: p - r, Out: u.Out}
			}
			m := model
			if m == "" {
				m = c.model
			}
			cd, _ := cost(m, u)
			for _, x := range cd {
				d += x
			}
		}
	}
	return d
}

func parseTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	return time.Parse("2006-01-02", s)
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("supervision-cost", flag.ContinueOnError)
	fs.SetOutput(stderr)
	since := fs.String("since", "", "window start, UTC, RFC 3339 or YYYY-MM-DD (inclusive)")
	until := fs.String("until", "", "window end, UTC, RFC 3339 or YYYY-MM-DD (exclusive)")
	marker := fs.String("marker", "FIRSTMATE SUPERVISION WAKE", "text that marks a supervision prompt")
	as := fs.String("as", "classify", "classify: split supervision and captain turns. work: count every turn as work")
	prs := fs.Int("prs", 0, "PRs merged in the window, for per-PR figures")
	if fs.Parse(args) != nil {
		return 2
	}
	if *since == "" || *until == "" || fs.NArg() == 0 {
		fmt.Fprintln(stderr, "usage: supervision-cost -since T -until T [-as work] [-prs N] DIR...")
		return 2
	}
	t0, err := parseTime(*since)
	if err != nil {
		fmt.Fprintln(stderr, "bad -since:", err)
		return 2
	}
	t1, err := parseTime(*until)
	if err != nil {
		fmt.Fprintln(stderr, "bad -until:", err)
		return 2
	}
	if !t1.After(t0) {
		fmt.Fprintln(stderr, "-until must be after -since")
		return 2
	}
	if *as != "classify" && *as != "work" {
		fmt.Fprintln(stderr, "-as must be classify or work")
		return 2
	}
	s := &scanner{since: t0, until: t1, marker: *marker, asWork: *as == "work", seen: map[string]callRef{}, sidechain: &turn{class: "sidechain"}}
	var files []string
	for i, dir := range fs.Args() {
		if _, err := os.Stat(dir); err != nil {
			// Name the argument by position: the output never prints paths.
			fmt.Fprintf(stderr, "directory argument %d can't be read\n", i+1)
			return 1
		}
		// A project directory can hold only memory files. Skip it.
		_ = filepath.WalkDir(dir, func(p string, d iofs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(p, ".jsonl") {
				files = append(files, p)
			}
			return nil
		})
	}
	if len(files) == 0 {
		fmt.Fprintln(stderr, "no .jsonl files under the directories given")
		return 1
	}
	sort.Strings(files)
	unreadable := 0
	for _, p := range files {
		f, err := os.Open(p)
		if err != nil {
			unreadable++
			continue
		}
		s.file(f)
		f.Close()
	}
	report(stdout, s, t1.Sub(t0).Hours(), *prs, len(files), unreadable)
	return 0
}

func report(w io.Writer, s *scanner, hours float64, prs, files, unreadable int) {
	classes := []string{"supervision", "captain"}
	if s.asWork {
		classes = []string{"work"}
	}
	byClass := map[string]*stats{}
	for _, c := range append(classes, "sidechain") {
		byClass[c] = newStats()
	}
	for _, t := range s.turns {
		byClass[t.class].addTurn(t, true)
	}
	// Subagent calls are one pool, not turns.
	side := byClass["sidechain"]
	side.addTurn(s.sidechain, false)

	fmt.Fprintf(w, "window: %.1f wall-clock hours\n", hours)
	fmt.Fprintf(w, "transcript files: %d (%d with calls in the window, %d unreadable, %d bad lines)\n", files, s.sessions, unreadable, s.badLines)
	var grand float64
	for _, c := range append(classes, "sidechain") {
		grand += byClass[c].sum()
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "class        turns  calls  input  5m-write  1h-write  cache-read  output  (tokens)")
	for _, c := range append(classes, "sidechain") {
		st := byClass[c]
		turns := fmt.Sprint(st.turns)
		if c == "sidechain" {
			turns = "-"
		}
		fmt.Fprintf(w, "%-11s %6s %6d %6s %9s %9s %11s %7s\n", c, turns, st.calls, mt(st.u.In), mt(st.u.W5m), mt(st.u.W1h), mt(st.u.Read), mt(st.u.Out))
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "class        input  5m-write  1h-write  cache-read   output     total  share  (dollars)")
	for _, c := range append(classes, "sidechain") {
		st := byClass[c]
		d := st.dollars
		share := 0.0
		if grand > 0 {
			share = st.sum() / grand
		}
		fmt.Fprintf(w, "%-11s %6.2f %9.2f %9.2f %11.2f %8.2f %9.2f %5.1f%%\n", c, d[0], d[1], d[2], d[3], d[4], st.sum(), 100*share)
		if st.unpriced > 0 {
			fmt.Fprintf(w, "  %d calls had no price and are left out\n", st.unpriced)
		}
	}
	fmt.Fprintf(w, "all classes total: $%.2f\n", grand)
	for _, c := range append(classes, "sidechain") {
		st := byClass[c]
		var models []string
		for m := range st.byModel {
			models = append(models, m)
		}
		sort.Strings(models)
		for _, m := range models {
			bm := st.byModel[m]
			fmt.Fprintf(w, "  %s by %s: %d turns, %d calls, %s tokens, $%.2f", c, m, bm.turns, bm.calls, mt(bm.tokens), bm.dollars)
			if bm.turns > 0 {
				fmt.Fprintf(w, ", per turn median $%.4f p90 $%.4f mean $%.4f", quantile(bm.perTurn, 0.5), quantile(bm.perTurn, 0.9), mean(bm.perTurn))
			}
			fmt.Fprintln(w)
		}
	}
	for _, c := range classes {
		st := byClass[c]
		if st.turns == 0 {
			continue
		}
		fmt.Fprintf(w, "\nper %s turn (n=%d)       mean    median      p90\n", c, st.turns)
		fmt.Fprintf(w, "  model calls      %9.1f %9.0f %8.0f\n", mean(st.perTurnCalls), quantile(st.perTurnCalls, 0.5), quantile(st.perTurnCalls, 0.9))
		fmt.Fprintf(w, "  tokens           %9s %9s %8s\n", mt(int64(mean(st.perTurnTokens))), mt(int64(quantile(st.perTurnTokens, 0.5))), mt(int64(quantile(st.perTurnTokens, 0.9))))
		fmt.Fprintf(w, "  output tokens    %9.0f %9.0f %8.0f\n", mean(st.perTurnOutput), quantile(st.perTurnOutput, 0.5), quantile(st.perTurnOutput, 0.9))
		fmt.Fprintf(w, "  dollars          %9.4f %9.4f %8.4f\n", mean(st.perTurnDollars), quantile(st.perTurnDollars, 0.5), quantile(st.perTurnDollars, 0.9))
		fmt.Fprintf(w, "  turns per wall-clock hour %.2f, dollars per wall-clock hour %.2f\n", float64(st.turns)/hours, st.sum()/hours)
		if prs > 0 {
			fmt.Fprintf(w, "  per merged PR (%d): %.1f turns, $%.2f\n", prs, float64(st.turns)/float64(prs), st.sum()/float64(prs))
		}
		if hit := cacheHit(st.u); hit > 0 {
			fmt.Fprintf(w, "  cache-read share of prompt tokens: %.1f%%\n", 100*hit)
		}
	}
	if !s.asWork && byClass["supervision"].turns > 0 {
		st := byClass["supervision"]
		n := float64(st.turns)
		fmt.Fprintln(w, "\nsupervision, computed scenarios (same tokens, other prices)")
		fmt.Fprintln(w, "  scenario                          total   per turn  per PR")
		row := func(name string, d float64) {
			perPR := "-"
			if prs > 0 {
				perPR = fmt.Sprintf("%.2f", d/float64(prs))
			}
			fmt.Fprintf(w, "  %-30s %9.2f %9.4f %7s\n", name, d, d/n, perPR)
		}
		row("measured (own models)", reprice(s.turns, "supervision", "", -1))
		for _, m := range []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"} {
			row("all "+strings.TrimPrefix(m, "claude-"), reprice(s.turns, "supervision", m, -1))
		}
		row("no caching (own models)", reprice(s.turns, "supervision", "", -2))
		for _, h := range []float64{0.80, 0.95} {
			row(fmt.Sprintf("%.0f%% reads, rest 5m writes", 100*h), reprice(s.turns, "supervision", "", h))
		}
	}
}

func cacheHit(u usage) float64 {
	if u.prompt() == 0 {
		return 0
	}
	return float64(u.Read) / float64(u.prompt())
}

// mt formats a token count in thousands or millions.
func mt(n int64) string {
	switch {
	case n >= 10_000_000:
		return fmt.Sprintf("%.0fM", float64(n)/1e6)
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1000:
		return fmt.Sprintf("%.0fk", float64(n)/1e3)
	}
	return fmt.Sprint(n)
}
