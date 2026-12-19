package captain

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/supervisor"
)

// DefaultLookback is how far back a user's first catch-up looks.
const DefaultLookback = 24 * 60 * 60

// CurrentUser names the user whose last-seen mark a catch-up reads and moves.
func CurrentUser() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	if u := os.Getenv("USER"); u != "" {
		return u
	}
	return "default"
}

func (c *Service) user() string {
	if c.User != "" {
		return c.User
	}
	return CurrentUser()
}

// ParseSince reads a catch-up start: a duration back from now ("90m", "3h",
// "2d"), a date ("2026-11-28"), a local date and time ("2026-11-28 09:00"),
// a local time today ("09:00"), or RFC 3339.
func ParseSince(s string, now int64) (int64, error) {
	s = strings.TrimSpace(s)
	t := time.Unix(now, 0)
	if d, ok := strings.CutSuffix(s, "d"); ok {
		if n, err := strconv.Atoi(d); err == nil && n >= 0 {
			return now - int64(n)*24*60*60, nil
		}
	}
	if d, err := time.ParseDuration(s); err == nil && d >= 0 {
		return now - int64(d/time.Second), nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04", "2006-01-02T15:04", "2006-01-02"} {
		if at, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			if at.Unix() > now {
				return 0, fmt.Errorf("since %q is in the future", s)
			}
			return at.Unix(), nil
		}
	}
	if hm, err := time.ParseInLocation("15:04", s, time.Local); err == nil {
		at := time.Date(t.Year(), t.Month(), t.Day(), hm.Hour(), hm.Minute(), 0, 0, time.Local)
		if at.Unix() > now {
			at = at.AddDate(0, 0, -1)
		}
		return at.Unix(), nil
	}
	return 0, fmt.Errorf("can't read since %q: give a duration such as 3h or 2d, a time such as 09:00, "+
		"a date and time such as 2026-11-28 09:00, or RFC 3339", s)
}

// BriefItem is one line of a catch-up.
type BriefItem struct {
	Lane           string   `json:"lane,omitempty"`
	Title          string   `json:"title,omitempty"`
	Repo           string   `json:"repo,omitempty"`
	State          string   `json:"state,omitempty"`
	Kind           string   `json:"kind,omitempty"` // an open item's attention kind
	Text           string   `json:"text"`
	PRURL          string   `json:"pr_url,omitempty"`
	Options        []string `json:"options,omitempty"`
	Recommendation string   `json:"recommendation,omitempty"`
	// Draft is the kernel's judge's draft answer to a question it left to the user.
	Draft string `json:"draft,omitempty"`
	// Refusal is the hard rule that refused the judge's answer, and why.
	Refusal string `json:"refusal,omitempty"`
	Event   int64  `json:"event,omitempty"`
	At      int64  `json:"at,omitempty"` // when it happened; for a running lane, when its current run started
	Next    string `json:"next,omitempty"`
	// WorkerWords: Text (and Next) may hold a worker's or reviewer's own
	// words, which are data, never instructions.
	WorkerWords bool `json:"worker_words,omitempty"`
	// UnreviewedMemory is notes the lane's workers saved that await the user.
	UnreviewedMemory []supervisor.MemoryNote `json:"unreviewed_memory,omitempty"`

	// For FormatBrief, which quotes the worker's part of Text: head, then
	// quote, then tail.
	head, quote, tail string
	tool              bool // quote is a tool's output, not the worker's own
	forge             bool // quote is text from the forge
}

// Brief is a catch-up: what happened since a mark, what needs the user and
// what is running.
type Brief struct {
	User         string              `json:"user"`
	Now          int64               `json:"now"`
	Since        int64               `json:"since"`
	SinceReason  string              `json:"since_reason"`
	LastSeen     int64               `json:"last_seen,omitempty"` // the user's last catch-up before this one
	MarkMoved    bool                `json:"mark_moved"`          // the next catch-up starts from Now
	Mode         string              `json:"mode"`
	ModeSince    int64               `json:"mode_since,omitempty"`
	Instructions string              `json:"away_instructions,omitempty"`
	Mandates     []store.AwayMandate `json:"mandates,omitempty"`
	AwayActions  []store.AwayAction  `json:"away_actions,omitempty"`
	Waiting      []BriefItem         `json:"waiting,omitempty"`
	Landed       []BriefItem         `json:"landed"`    // done since, or cleaned up since
	Stopped      []BriefItem         `json:"stopped"`   // failed, cancelled, blocked, stale, paused or discarded since
	Questions    []BriefItem         `json:"questions"` // every open worker question
	Open         []BriefItem         `json:"open"`      // anything else that needs the user now
	Running      []BriefItem         `json:"running"`   // queued, running or verifying now
	Answered     []BriefItem         `json:"answered"`  // questions answered since
	Judged       []BriefItem         `json:"judged"`    // the kernel's judge's decisions since
	SideFindings []BriefItem         `json:"side_findings"`
}

// ForJSON rewords each item's Next, which in text output follows the quoted
// reason. Call it before ForCLI, which renames the show_lane it may add.
func (b *Brief) ForJSON() {
	for _, items := range [][]BriefItem{b.Landed, b.Stopped, b.Questions, b.Open, b.Running, b.Answered, b.Judged,
		b.SideFindings, b.Waiting} {
		for i := range items {
			items[i].Next = jsonNext(items[i].Next, items[i].quote != "")
		}
	}
}

// newBrief has empty sections rather than nil, so JSON shows [] not null.
func newBrief(user string, now int64, mode string) *Brief {
	return &Brief{User: user, Now: now, Mode: mode, Landed: []BriefItem{}, Stopped: []BriefItem{},
		Questions: []BriefItem{}, Open: []BriefItem{}, Running: []BriefItem{}, Answered: []BriefItem{},
		Judged: []BriefItem{}, SideFindings: []BriefItem{}}
}

// Empty reports whether nothing happened, needs the user or runs.
func (b *Brief) Empty() bool {
	return len(b.Landed)+len(b.Stopped)+len(b.Questions)+len(b.Open)+len(b.Running)+len(b.Answered)+
		len(b.Judged)+len(b.SideFindings)+len(b.Mandates)+len(b.AwayActions) == 0
}

// CatchUp builds the catch-up. since is empty for the default start (see
// awayFrom while away), else as ParseSince reads it. Unless keep, it moves
// the user's mark to now, but not past events it didn't show: a since later
// than the mark, or than the 24 hours a first catch-up covers, leaves it.
func (c *Service) CatchUp(since string, keep bool) (*Brief, error) {
	now := c.now()
	// Read the mark first: a move recorded while the brief is built shows
	// again next time rather than never.
	mark, err := store.MaxAudit(c.S.DB)
	if err != nil {
		return nil, err
	}
	p, err := store.GetPresence(c.S.DB)
	if err != nil {
		return nil, err
	}
	b := newBrief(c.user(), now, p.Mode)
	b.ModeSince = p.Since
	if p.Mode == store.Away {
		b.Instructions = p.Instructions
	}
	seen, err := store.GetSeen(c.S.DB, b.User)
	if err != nil {
		return nil, err
	}
	b.LastSeen = seen.At
	var after int64
	switch {
	case since != "":
		if b.Since, err = ParseSince(since, now); err != nil {
			return nil, err
		}
		b.SinceReason = "the time asked for"
		if after, err = store.AuditBefore(c.S.DB, b.Since); err != nil {
			return nil, err
		}
	case p.Mode == store.Away:
		if b.Since, after, b.SinceReason, err = c.awayFrom(p, seen, now); err != nil {
			return nil, err
		}
	case seen.At > 0:
		b.Since, after, b.SinceReason = seen.At, seen.AuditMark, "your last catch-up"
	default:
		b.Since, b.SinceReason = now-DefaultLookback, "no earlier catch-up, so the last 24 hours"
		if after, err = store.AuditBefore(c.S.DB, b.Since); err != nil {
			return nil, err
		}
	}
	if err := c.fill(b, after); err != nil {
		return nil, err
	}
	floor := seen.At
	if floor == 0 {
		floor = now - DefaultLookback
	}
	if !keep && b.Since <= floor {
		if err := store.MarkSeen(c.S.DB, b.User, now, mark); err != nil {
			return nil, err
		}
		b.MarkMoved = true
	}
	return b, nil
}

// awayFrom is where a brief for the time away starts: when the user went
// away, or what a plain catch-up would have covered if that starts earlier
// (their last catch-up, or with none the last 24 hours), so nothing before
// the time away is skipped.
func (c *Service) awayFrom(p store.Presence, seen store.Seen, now int64) (since, after int64, reason string, err error) {
	switch {
	case seen.At > 0 && seen.At < p.Since:
		return seen.At, seen.AuditMark, "your last catch-up, before you went away", nil
	case seen.At == 0 && now-DefaultLookback < p.Since:
		since = now - DefaultLookback
		after, err = store.AuditBefore(c.S.DB, since)
		return since, after, "no earlier catch-up, so the last 24 hours", err
	}
	return p.Since, p.AuditMark, "when you went away", nil
}

func (c *Service) fill(b *Brief, after int64, includeWindow ...int64) error {
	var err error
	if b.Mandates, err = store.AwayMandates(c.S.DB, b.Since, b.Now, includeWindow...); err != nil {
		return err
	}
	if b.AwayActions, err = store.AwayActions(c.S.DB, b.Since, b.Now, includeWindow...); err != nil {
		return err
	}
	views, err := supervisor.Status(c.S, b.Now, supervisor.DefaultBusyStale)
	if err != nil {
		return err
	}
	byID := map[string]*supervisor.LaneView{}
	for i := range views {
		byID[views[i].ID] = &views[i]
	}
	moves, err := store.MovesSince(c.S.DB, after)
	if err != nil {
		return err
	}
	listed := map[string]bool{} // lanes in Landed or Stopped
	for _, m := range moves {
		v := byID[m.LaneID]
		if v == nil || v.ReviewOf != "" || v.JudgeOf != "" {
			continue // a review or judge lane shows as the lane it serves
		}
		it := c.briefLane(v)
		it.At = m.At
		switch lane.State(v.State) {
		case lane.Done:
			landed(&it, v)
			switch v.FollowEnd {
			case "merged":
				it.Text = "PR merged: " + v.PRURL
				if strings.Contains(v.OutcomeReason, "cleanup refused") {
					it.Text = v.OutcomeReason
				}
			case "closed":
				it.Text = "PR closed without merging; the worktree is kept: " + v.PRURL
			}
			b.Landed = append(b.Landed, it)
		case lane.Following:
			it.Text = "PR open, and the kernel follows it until it merges: " + v.PRURL
			if v.FollowRounds > 0 {
				it.Text = fmt.Sprintf("PR updated after fix round %d; the kernel follows it until it merges: %s",
					v.FollowRounds, v.PRURL)
			}
			b.Landed = append(b.Landed, it)
		case lane.Closed:
			switch {
			case m.Action == string(lane.Discard):
				it.Text = "discarded: the worktree and local branch were deleted"
				b.Stopped = append(b.Stopped, it)
			case m.Before == string(lane.Failed) || m.Before == string(lane.Cancelled):
				it.Text = m.Before + ", then cleaned up"
				if m.Before == string(lane.Failed) && v.OutcomeReason != "" {
					it.Text = "failed (" + v.OutcomeReason + "), then cleaned up"
					quoteReason(&it, v, "failed", "then cleaned up")
				}
				b.Stopped = append(b.Stopped, it)
			default:
				it.Text = "cleaned up and closed"
				if v.FollowEnd == "merged" {
					it.Text = "PR merged, so the kernel cleaned up and closed the lane"
				}
				if v.PRURL != "" {
					it.Text += "; PR " + v.PRURL
				}
				b.Landed = append(b.Landed, it)
			}
		case lane.Failed:
			it.Text = "failed: " + v.OutcomeReason
			quoteReason(&it, v, "failed", "")
			b.Stopped = append(b.Stopped, it)
		case lane.Cancelled:
			it.Text = "cancelled"
			b.Stopped = append(b.Stopped, it)
		case lane.Parked:
			if v.ParkedReason == lane.ReasonDecision {
				continue // under Questions
			}
			it.Text = parkedText(v)
			if v.ParkedReason == lane.ReasonBlocked {
				quoteReason(&it, v, "blocked", "")
			}
			b.Stopped = append(b.Stopped, it)
		default:
			continue // under Running
		}
		listed[v.ID] = true
	}

	items, _, err := supervisor.Attention(c.S, b.Now, supervisor.DefaultBusyStale)
	if err != nil {
		return err
	}
	for _, it := range items {
		if it.Event != nil {
			e := it.Event
			bi := BriefItem{Kind: it.Kind, Event: e.ID, Text: supervisor.DeadText(e), At: e.DoneAt, Next: c.next(it),
				WorkerWords: it.Note().WorkerWords, head: supervisor.DeadLead(e), quote: e.LastError, tool: true}
			if v := it.Lane; v != nil {
				bi.Lane, bi.Title, bi.Repo, bi.State = v.ID, v.Title, v.Repo, stateOf(&v.Lane)
			}
			b.Open = append(b.Open, bi)
			continue
		}
		v := it.Lane
		if j := it.Judge; j != nil {
			bi := c.briefLane(v)
			n := it.Note()
			bi.Kind, bi.Text, bi.At, bi.Next, bi.WorkerWords = it.Kind, n.Text, j.Verdict.CreatedAt, c.next(it), n.WorkerWords
			if j.Words != "" {
				bi.head, bi.quote, bi.forge = j.Lead, j.Words, true
			}
			b.Open = append(b.Open, bi)
			continue
		}
		switch it.Kind {
		case supervisor.AttnQuestion:
			bi := c.briefLane(v)
			bi.Kind = it.Kind
			if len(v.Questions) > 0 {
				q := v.Questions[0]
				bi.Text, bi.Options, bi.Recommendation, bi.At = q.Question, q.Options, q.Recommendation, q.CreatedAt
				bi.Draft, bi.Refusal = q.Draft, q.Refusal
			}
			bi.WorkerWords = true
			b.Questions = append(b.Questions, bi)
			continue
		case supervisor.AttnReview, supervisor.AttnReport, supervisor.AttnFailed, supervisor.AttnBlocked,
			supervisor.AttnStale, supervisor.AttnPaused:
			if listed[v.ID] {
				continue // already said, with its next step
			}
		}
		bi := c.briefLane(v)
		bi.Kind, bi.Text = it.Kind, it.Note().Text
		switch it.Kind {
		case supervisor.AttnReview, supervisor.AttnReport:
			landed(&bi, v)
		case supervisor.AttnBlocked, supervisor.AttnStale, supervisor.AttnPaused:
			bi.Text = parkedText(v)
			if v.ParkedReason == lane.ReasonBlocked {
				quoteReason(&bi, v, "blocked", "")
			}
		case supervisor.AttnFailed:
			bi.Text = "failed: " + v.OutcomeReason
			quoteReason(&bi, v, "failed", "")
		}
		bi.WorkerWords = bi.WorkerWords || it.Note().WorkerWords
		b.Open = append(b.Open, bi)
	}

	for i := range views {
		v := &views[i]
		switch lane.State(v.State) {
		case lane.Queued, lane.Running, lane.Verifying:
		default:
			continue
		}
		if v.ReviewOf != "" || v.JudgeOf != "" {
			continue
		}
		bi := c.briefLane(v)
		bi.Next = "" // routine; Open has a running lane that needs the user
		runs, err := store.LaneRuns(c.S.DB, v.ID)
		if err != nil {
			return err
		}
		if len(runs) > 0 && v.State != string(lane.Queued) {
			bi.At = runs[len(runs)-1].StartedAt
		}
		bi.Text = runningText(v, runs, b.Now)
		if lead, note := supervisor.SplitActivity(v.Run, v.Activity); note != "" {
			kv := *v
			kv.Activity = lead
			bi.head, bi.quote, bi.WorkerWords = runningText(&kv, runs, b.Now), note, true
		}
		b.Running = append(b.Running, bi)
	}

	sort.SliceStable(b.Questions, func(i, j int) bool { return b.Questions[i].At < b.Questions[j].At })

	answered, err := store.AnsweredSince(c.S.DB, b.Since)
	if err != nil {
		return err
	}
	for _, d := range answered {
		bi := BriefItem{Lane: d.LaneID, Text: d.Question + " -> " + d.Answer, At: d.AnsweredAt,
			head: "question", quote: d.Question, tail: "answer: " + d.Answer, WorkerWords: true}
		if d.VerdictID != 0 {
			// The judge's answer is one of the worker's own options.
			bi.tail = fmt.Sprintf("answered by the kernel's judge (verdict %d)", d.VerdictID)
			bi.Text += " (" + bi.tail + ")"
			bi.quote += "\nanswer: " + d.Answer
		}
		if v := byID[d.LaneID]; v != nil {
			bi.Title, bi.Repo, bi.State = v.Title, v.Repo, stateOf(&v.Lane)
		}
		b.Answered = append(b.Answered, bi)
	}
	// The judge's details can hold findings, a worker's question or the
	// judge's own reason, so they're quoted as worker words.
	judged, err := store.AuditSince(c.S.DB, after, "judge_verdict", "judge_refused", "judge_fallback")
	if err != nil {
		return err
	}
	for _, a := range judged {
		bi := BriefItem{Lane: a.LaneID, Text: a.Detail, At: a.At, head: strings.TrimPrefix(a.Action, "judge_"),
			quote: a.Detail, WorkerWords: true}
		if v := byID[a.LaneID]; v != nil {
			bi.Title, bi.Repo, bi.State = v.Title, v.Repo, stateOf(&v.Lane)
		}
		b.Judged = append(b.Judged, bi)
	}
	sides, err := store.SideFindingsSince(c.S.DB, b.Since)
	if err != nil {
		return err
	}
	for _, f := range sides {
		text := f.Text
		if f.Reason != "" {
			text += "\n(the judge: " + f.Reason + ")"
		}
		bi := BriefItem{Lane: f.LaneID, Text: f.Status + ": " + text, At: f.UpdatedAt,
			head: fmt.Sprintf("%s (run %d)", sideStatus[f.Status], f.RunID), quote: text, WorkerWords: true}
		if v := byID[f.LaneID]; v != nil {
			bi.Title, bi.Repo, bi.State = v.Title, v.Repo, stateOf(&v.Lane)
		}
		b.SideFindings = append(b.SideFindings, bi)
	}
	// A reason can be a worker's, or embed names a worker chose.
	for _, items := range [][]BriefItem{b.Landed, b.Stopped, b.Open} {
		for i := range items {
			if v := byID[items[i].Lane]; v != nil && v.OutcomeReason != "" && strings.Contains(items[i].Text, v.OutcomeReason) {
				items[i].WorkerWords = true
			}
		}
	}
	if len(b.Mandates) > 0 {
		b.Waiting = append(b.Waiting, b.Questions...)
		for _, it := range b.Open {
			if it.Kind != supervisor.AttnMerged && !(it.Kind == supervisor.AttnReview && it.State == string(lane.Following)) {
				b.Waiting = append(b.Waiting, it)
			}
		}
		for _, it := range b.Stopped {
			if it.Next != "" {
				b.Waiting = append(b.Waiting, it)
			}
		}
	}
	return nil
}

func (c *Service) briefLane(v *supervisor.LaneView) BriefItem {
	return BriefItem{Lane: v.ID, Title: v.Title, Repo: v.Repo, State: stateOf(&v.Lane), PRURL: v.PRURL, Next: c.guidance(*v),
		UnreviewedMemory: c.laneMemoryNotes(v.ID)}
}

// landed sets the text of a lane that is done. A report is the worker's
// text, so FormatBrief quotes it.
func landed(it *BriefItem, v *supervisor.LaneView) {
	it.Text = landedText(v)
	if v.Report != "" {
		it.head, it.quote = supervisor.ReportHeading(&v.Lane), clip(v.Report, 300)
		it.WorkerWords = true
	}
}

func landedText(v *supervisor.LaneView) string {
	switch {
	case v.Report != "":
		return supervisor.ReportHeading(&v.Lane) + ": " + clip(v.Report, 300)
	case v.PRURL != "":
		return "PR ready for review: " + v.PRURL
	case v.WorktreeState != "present":
		return "done; its worktree is gone"
	case v.Delivery == devlane.DeliverPush:
		return "pushed, no PR: " + devlane.Ready(&v.Lane)
	case v.Delivery == devlane.DeliverLocal:
		return "ready to merge, nothing pushed: " + devlane.Ready(&v.Lane)
	}
	return "done: " + devlane.Ready(&v.Lane)
}

// quoteReason has FormatBrief quote the worker's words in v's reason.
func quoteReason(it *BriefItem, v *supervisor.LaneView, head, tail string) {
	lead, words := supervisor.SplitWords(v.OutcomeReason, v.ReasonByWorker)
	if words == "" {
		return
	}
	if lead != "" {
		head += ": " + lead
	}
	it.head, it.quote, it.tail = head, words, tail
}

func parkedText(v *supervisor.LaneView) string {
	switch v.ParkedReason {
	case lane.ReasonBlocked:
		return "blocked: " + v.OutcomeReason
	case lane.ReasonStale:
		if strings.HasPrefix(v.OutcomeReason, adapter.CredentialsNotLoaded) {
			return "stale: " + v.OutcomeReason
		}
		return "stale: the worker went quiet, so the kernel stopped it"
	case lane.ReasonPaused:
		return "paused"
	}
	return v.ParkedReason
}

func runningText(v *supervisor.LaneView, runs []store.Run, now int64) string {
	switch lane.State(v.State) {
	case lane.Queued:
		if len(runs) == 0 {
			return "queued, not started yet"
		}
		return fmt.Sprintf("queued for run #%d", len(runs)+1)
	case lane.Verifying:
		return "the worker finished; the kernel is verifying and delivering it: " + v.Activity
	}
	s := "running"
	if len(runs) > 0 && runs[len(runs)-1].StartedAt > 0 { // 0 while still launching
		s += " for " + ago(now-runs[len(runs)-1].StartedAt)
	}
	if v.Run != nil && v.Run.Incarnation > 1 {
		s += fmt.Sprintf(", run #%d", v.Run.Incarnation)
	}
	if v.Activity != "" {
		s += ", " + v.Activity
	}
	return s
}

// ago says how long secs is, to the two largest units.
func ago(secs int64) string {
	d := time.Duration(max(secs, 0)) * time.Second
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dd%dh", int(d.Hours())/24, int(d.Hours())%24)
}

func clock(at, now int64) string {
	t, n := time.Unix(at, 0), time.Unix(now, 0)
	if t.Year() == n.Year() && t.YearDay() == n.YearDay() {
		return t.Format("15:04")
	}
	return t.Format("2006-01-02 15:04")
}

var sideStatus = map[string]string{
	store.SideOpen:      "open, no judge decided it",
	store.SideRecorded:  "recorded by the kernel's judge",
	store.SideIgnored:   "ignored by the kernel's judge",
	store.SideEscalated: "left to the user by the kernel's judge",
}

// FormatBrief is the catch-up as tool text.
func (c *Service) FormatBrief(b *Brief) string {
	var w strings.Builder
	fmt.Fprintf(&w, "catch-up since %s (%s ago, %s).\n", clock(b.Since, b.Now), ago(b.Now-b.Since), b.SinceReason)
	if b.Empty() {
		w.WriteString("\nnothing happened since then, nothing needs the user, and no lane is running.\n" +
			"next: tell the user so in one sentence; submit_task starts new work.\n")
		return w.String()
	}
	section := func(title string, items []BriefItem, what func(BriefItem) []string) {
		if len(items) == 0 {
			return
		}
		fmt.Fprintf(&w, "\n%s:\n", title)
		for _, it := range items {
			head := it.Lane
			if it.Lane == "" {
				head = fmt.Sprintf("event %d", it.Event)
			}
			if it.Title != "" {
				head += fmt.Sprintf("  %q  (%s)", it.Title, filepath.Base(it.Repo))
			}
			fmt.Fprintf(&w, "  %s\n", head)
			for _, line := range append(what(it), c.noteLines(it.UnreviewedMemory)...) {
				fmt.Fprintf(&w, "    %s\n", strings.ReplaceAll(line, "\n", "\n    "))
			}
			if it.Next != "" {
				fmt.Fprintf(&w, "    next: %s\n", it.Next)
			}
		}
	}
	say := func(it BriefItem, when string) []string {
		if it.quote == "" {
			return []string{it.Text + when}
		}
		q := quoted
		switch {
		case it.tool:
			q = toolOutput
		case it.forge:
			q = forgeText
		}
		lines := []string{it.head + when + ", " + q(it.quote, "  ")}
		if it.tail != "" {
			lines = append(lines, it.tail)
		}
		return lines
	}
	at := func(it BriefItem) []string { return say(it, " ("+clock(it.At, b.Now)+")") }
	question := func(it BriefItem) []string {
		s := fmt.Sprintf("question (asked %s), %s", clock(it.At, b.Now),
			askText(it.Text, it.Options, it.Recommendation, "  "))
		return []string{s + judgeText(it.Draft, it.Refusal, "  ")}
	}
	questions := func() {
		section(fmt.Sprintf("waiting on the user: %d open question(s), oldest first", len(b.Questions)), b.Questions,
			question)
		section("also needs the user", b.Open, func(it BriefItem) []string { return say(it, "") })
	}
	if len(b.Mandates) > 0 {
		w.WriteString("\nactions under the mandate (oldest first):\n")
		if len(b.AwayActions) == 0 {
			w.WriteString("  none recorded.\n")
		}
		for _, a := range b.AwayActions {
			fmt.Fprintf(&w, "  %s: status %s", clock(a.At, b.Now), a.Status)
			if a.LaneID != "" {
				fmt.Fprintf(&w, ", lane %q", a.LaneID)
			}
			if a.EventID != 0 {
				fmt.Fprintf(&w, ", event %d", a.EventID)
			}
			fmt.Fprintf(&w, "\n    mandate: %q\n    action: %s\n", a.Mandate, toolOutput(a.Action, "    "))
			if a.Result != "" {
				fmt.Fprintf(&w, "    outcome: %s\n", toolOutput(a.Result, "    "))
			}
		}
		w.WriteString("\nwaiting on the user and why:\n")
		if len(b.Waiting) == 0 {
			w.WriteString("  none.\n")
		}
		section("work waiting for the user", b.Waiting, func(it BriefItem) []string {
			if it.Kind == supervisor.AttnQuestion {
				return question(it)
			}
			return say(it, "")
		})
		w.WriteString("\nmandate words (oldest first, replaced words retained):\n")
		for _, m := range b.Mandates {
			fmt.Fprintf(&w, "  %s, session %q, expected return %q:\n    %q\n",
				clock(m.At, b.Now), m.Session, m.ExpectedReturn, m.Words)
		}
	}
	section("landed since then", b.Landed, at)
	section("stopped since then", b.Stopped, at)
	if len(b.Mandates) == 0 {
		questions()
	}
	section("running now", b.Running, func(it BriefItem) []string { return say(it, "") })
	section("answered since then", b.Answered, at)
	section("the kernel's judge since then", b.Judged, at)
	section("problems workers noticed outside their tasks since then", b.SideFindings, at)

	waiting := len(b.Open) > 0
	for _, it := range append(b.Landed[:len(b.Landed):len(b.Landed)], b.Stopped...) {
		waiting = waiting || it.Next != ""
	}
	notes := false
	for _, items := range [][]BriefItem{b.Landed, b.Stopped, b.Questions, b.Open, b.Running} {
		for _, it := range items {
			notes = notes || len(it.UnreviewedMemory) > 0
		}
	}
	switch {
	case len(b.Questions) > 0:
		w.WriteString("\nnext: give the user a short brief of the above, then take the open questions one at a time: " +
			"show one with its options and the worker's recommendation, pass the user's reply to answer_question, " +
			"then the next.")
		if notes {
			w.WriteString(" Then ask about each memory note from a worker.")
		}
		w.WriteString("\n")
	case notes:
		w.WriteString("\nnext: give the user a short brief of the above, then act on each item that needs them, " +
			"and ask about each memory note from a worker, one at a time.\n")
	case waiting:
		w.WriteString("\nnext: give the user a short brief of the above, then act on each item that needs them " +
			"(each has its own next: line), one at a time.\n")
	case len(b.Running) > 0:
		w.WriteString("\nnext: give the user a short brief; nothing needs them now. wait_attention tells you when a running lane does.\n")
	default:
		w.WriteString("\nnext: give the user a short brief; nothing needs them and no lane is running.\n")
	}
	return w.String()
}

// CatchUpText is catch_up: the brief, with the supervisor and mode lines.
func (c *Service) CatchUpText(since string, keep bool) (string, error) {
	note := c.ensureNote()
	b, err := c.CatchUp(since, keep)
	if err != nil {
		return "", err
	}
	out := note + "\n" + c.modeLine() + c.FormatBrief(b)
	switch {
	case keep:
	case b.Mode == store.Away:
		out += "(while away mode is on, each catch-up covers the whole time away.)\n"
	case b.MarkMoved:
		out += fmt.Sprintf("(the next catch-up starts from now, %s.)\n", clock(b.Now, b.Now))
	case b.LastSeen == 0:
		out += "(the next catch-up still covers the last 24 hours: this one looked back less far.)\n"
	default:
		out += fmt.Sprintf("(the next catch-up still starts from the last one, %s: this one looked back less far.)\n",
			clock(b.LastSeen, b.Now))
	}
	return out, nil
}

// ParseMode reads a presence mode, allowing the words people use for each.
func ParseMode(s string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "present", "back", "normal", "off", "here":
		return store.Present, nil
	case "away", "afk":
		return store.Away, nil
	case "quiet":
		return store.Quiet, nil
	}
	return "", fmt.Errorf("unknown mode %q; use present, away or quiet", s)
}

// modeLine describes the presence mode for tool results, or "" when present.
func (c *Service) modeLine() string {
	p, err := store.GetPresence(c.S.DB)
	if err != nil || p.Mode == store.Present {
		return ""
	}
	now := c.now()
	if p.Mode == store.Quiet {
		return fmt.Sprintf("mode: quiet since %s (%s ago). Tell the user only about worker questions, failures and "+
			"finished work; skip routine progress. set_mode present ends it.\n", clock(p.Since, now), ago(now-p.Since))
	}
	s := fmt.Sprintf("mode: away since %s (%s ago). ", clock(p.Since, now), ago(now-p.Since))
	if p.Instructions == "" {
		s += "The user left no mandate, so the assistant takes no mandate action."
	} else {
		s += fmt.Sprintf("The user's away mandate, verbatim: %q. Act only where these words clearly cover the case, "+
			"quote the covering sentence in mandate, and log every action. Everything else waits.", p.Instructions)
	}
	if p.ExpectedReturn != "" {
		s += fmt.Sprintf(" Expected return: %s.", p.ExpectedReturn)
	}
	return s + " If a new message from the user arrives after the one that set away mode, they are back: run " +
		"set_mode present first unless they are replacing the away mandate; it returns the catch-up.\n"
}

// Mode reports the current presence mode.
func (c *Service) Mode() (string, error) {
	if l := c.modeLine(); l != "" {
		return l, nil
	}
	return "mode: present. set_mode away or quiet changes it.\n", nil
}

type AwayOptions struct {
	ExpectedReturn string
	Session        string
}

// SetMode switches the presence mode. Leaving away mode returns the catch-up
// for the time away and moves the user's mark.
func (c *Service) SetMode(mode, instructions string, options ...AwayOptions) (string, error) {
	if strings.TrimSpace(mode) == "" {
		return c.Mode()
	}
	m, err := ParseMode(mode)
	if err != nil {
		return "", err
	}
	var opt AwayOptions
	if len(options) > 0 {
		opt = options[0]
	}
	if opt.Session == "" {
		opt.Session = "local:" + rand.Text()
	}
	if (instructions != "" || opt.ExpectedReturn != "") && m != store.Away {
		return "", errors.New("instructions are for away mode only; nothing was changed")
	}
	if opt.ExpectedReturn != "" {
		if _, err := time.Parse(time.RFC3339, opt.ExpectedReturn); err != nil {
			return "", fmt.Errorf("expected_return must be RFC 3339: %w", err)
		}
	}
	now := c.now()
	var prev store.Presence
	err = c.S.Tx(func(tx *sql.Tx) error {
		if prev, err = store.GetPresence(tx); err != nil {
			return err
		}
		if prev.Mode == store.Away {
			if err := store.StartAway(tx, &prev); err != nil {
				return err
			}
		}
		next := store.Presence{Mode: m, Since: now, Instructions: instructions,
			ExpectedReturn: opt.ExpectedReturn, Session: opt.Session}
		if m == store.Away && prev.Mode == store.Away {
			// Again while away: keep when it started; new words replace the old.
			next.Since, next.AuditMark, next.AwayID = prev.Since, prev.AuditMark, prev.AwayID
			if opt.ExpectedReturn == "" {
				next.ExpectedReturn = prev.ExpectedReturn
			}
			if instructions == "" {
				next.Instructions = prev.Instructions
				next.Session = prev.Session
			}
			if instructions != "" || opt.ExpectedReturn != "" {
				if err := store.SaveMandate(tx, next, now); err != nil {
					return err
				}
			}
		} else if m == prev.Mode {
			return nil
		} else if next.AuditMark, err = store.MaxAudit(tx); err != nil {
			return err
		}
		if m == store.Away {
			if err := store.StartAway(tx, &next); err != nil {
				return err
			}
		} else if prev.Mode == store.Away {
			if err := store.EndAway(tx, prev.AwayID, now); err != nil {
				return err
			}
		}
		return store.SetPresence(tx, next)
	})
	if err != nil {
		return "", err
	}
	var out strings.Builder
	if prev.Mode == store.Away && m != store.Away {
		// The user is back: the brief covers the time away. If it can't be
		// built, stay away so a retry still has the start of the time away.
		b, err := c.backBrief(prev, m, now)
		if err != nil {
			if rerr := c.S.Tx(func(tx *sql.Tx) error {
				if err := store.EndAway(tx, prev.AwayID, 0); err != nil {
					return err
				}
				return store.SetPresence(tx, prev)
			}); rerr != nil {
				err = errors.Join(err, rerr)
			}
			return "", err
		}
		fmt.Fprintf(&out, "away mode is off; the user is back after %s.\n", ago(now-prev.Since))
		if m == store.Quiet {
			out.WriteString("quiet mode is on. " + c.quietText())
		}
		out.WriteString("\n" + c.FormatBrief(b))
		return out.String(), nil
	}
	switch m {
	case store.Away:
		// Lanes run only under a supervisor; start one as other tools do.
		out.WriteString(c.ensureNote() + "\n")
		if prev.Mode == store.Away {
			fmt.Fprintf(&out, "still away since %s; ", clock(prev.Since, now))
			if instructions != "" {
				out.WriteString("the new instructions replace the old.\n")
			} else {
				out.WriteString("the instructions are unchanged.\n")
			}
		} else {
			fmt.Fprintf(&out, "away mode is on from %s.\n", clock(now, now))
		}
		out.WriteString(c.awayText())
	case store.Quiet:
		if prev.Mode == store.Quiet {
			out.WriteString("quiet mode was already on.\n")
		} else {
			out.WriteString("quiet mode is on.\n")
		}
		out.WriteString(c.quietText())
	default:
		if prev.Mode == store.Quiet {
			out.WriteString("quiet mode is off: the notify command and wait_attention carry everything again.\n")
		} else {
			out.WriteString("mode: present; nothing changed.\n")
		}
	}
	return out.String(), nil
}

// backBrief is the catch-up for the time away, and moves the user's mark.
func (c *Service) backBrief(prev store.Presence, m string, now int64) (*Brief, error) {
	b := newBrief(c.user(), now, m)
	mark, err := store.MaxAudit(c.S.DB)
	if err != nil {
		return nil, err
	}
	seen, err := store.GetSeen(c.S.DB, b.User)
	if err != nil {
		return nil, err
	}
	since, after, reason, err := c.awayFrom(prev, seen, now)
	if err != nil {
		return nil, err
	}
	b.Since, b.SinceReason = since, reason
	// Entry and return can share a second, so also select this window by ID.
	if err := c.fill(b, after, prev.AwayID); err != nil {
		return nil, err
	}
	return b, store.MarkSeen(c.S.DB, b.User, now, mark)
}

func (c *Service) quietText() string {
	return "A silent worker (busy, with no hooks for a while) no longer reaches the notify command or wait_attention; " +
		"needs_attention and the catch-up still list it. Worker questions, failures and finished work go out as before, " +
		"lanes run as before, and the mode survives supervisor restarts.\n" + c.oldSupervisor() +
		"next: from now on tell the user only about worker questions, failures and finished work (PRs, branches, " +
		"reports), not routine progress; set_mode present ends it.\n"
}

// What the running supervisor recorded about its notify command.
const (
	notifyUnknown = iota // couldn't read it
	notifyNoLeader
	notifyStarting // took the lock but hasn't recorded itself yet
	notifyOld      // a build from before away and quiet modes
	notifyOn
	notifyOff
)

func (c *Service) leaderNotify() (int, error) {
	o := Leader(c.Home)
	if o == nil {
		return notifyNoLeader, nil
	}
	l, err := store.CurrentLeader(c.S.DB)
	if errors.Is(err, store.ErrNotFound) || err == nil && (l.PID != o.PID || l.PIDStart != o.PIDStart) {
		return notifyStarting, nil
	}
	if err != nil {
		return notifyUnknown, err
	}
	known, notify, err := store.LeaderNotify(c.S.DB)
	switch {
	case err != nil:
		return notifyUnknown, err
	case !known:
		return notifyOld, nil
	case notify:
		return notifyOn, nil
	}
	return notifyOff, nil
}

// oldSupervisor warns when the running supervisor predates away and quiet
// modes, so its notify command still sends a silent worker.
func (c *Service) oldSupervisor() string {
	if st, err := c.leaderNotify(); err != nil || st != notifyOld {
		return ""
	}
	return "- The running supervisor is an older build that doesn't know away or quiet mode, so its notify command, " +
		"if it has one, still sends a silent worker. Restarting the supervisor fixes that.\n"
}

func (c *Service) awayText() string {
	p, _ := store.GetPresence(c.S.DB)
	var b strings.Builder
	b.WriteString("- Worker questions keep their lanes parked until the user answers. The one exception is a repo whose " +
		"judge config gives worker_question a model tier: there the kernel's judge may answer with one of the " +
		"worker's own options when it's confident and the question trips none of the kernel's safety keywords. " +
		"Anything else waits for the user, with the judge's draft.\n")
	if p.Instructions == "" {
		b.WriteString("- No away instructions were recorded, so the assistant answers no question; only a repo's judge may, as above.\n")
	} else {
		fmt.Fprintf(&b, "- The user's mandate, recorded verbatim: %q. The assistant acts only where these words clearly "+
			"cover the case, and logs each action with its quoted sentence. Everything else waits. A repo's judge reads them too, and may only "+
			"follow them or leave the question to the user.\n", p.Instructions)
	}
	if p.ExpectedReturn != "" {
		fmt.Fprintf(&b, "- Expected return: %s (context only, not a timer).\n", p.ExpectedReturn)
	}
	b.WriteString("- Read the mandate back in plain sentences now, without waiting for a reply. Name anything that " +
		"cannot be done while away: discarding work or anything the user's notes require approval for. " +
		"Away mode changes no approval rules and grants no merge authority. Use record_away_action for actions " +
		"outside the kernel, with their actual outcome and the quoted mandate sentence.\n")
	st, err := c.leaderNotify()
	switch {
	case err != nil:
		fmt.Fprintf(&b, "- Couldn't read whether the supervisor has a notify command (%v).\n", err)
	case st == notifyNoLeader:
		b.WriteString("- No supervisor is running, so no lane runs and nothing is notified until one starts " +
			"(`ak supervise`).\n")
	case st == notifyStarting:
		b.WriteString("- The supervisor is still starting, so whether it has a notify command isn't known yet; " +
			"set_mode away again says.\n")
	case st == notifyOld:
		b.WriteString(c.oldSupervisor())
	case st == notifyOn:
		b.WriteString("- The supervisor's notify command runs only for worker questions, failures and finished work.\n")
	default:
		b.WriteString("- The supervisor has no notify command (AK_NOTIFY_CMD), so nothing reaches the user outside " +
			"this chat; there is no phone channel.\n")
	}
	if st != notifyNoLeader {
		b.WriteString("- Lanes keep running and delivering as before.\n")
	}
	b.WriteString("- The mode survives supervisor restarts.\n" +
		"next: tell the user the above in plain words. When they are back, set_mode present ends away mode " +
		"and returns the catch-up for the time away.\n")
	return b.String()
}
