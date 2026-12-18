package supervisor

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// Attention kinds.
const (
	AttnQuestion = "question"
	AttnBlocked  = "blocked"
	AttnStale    = "stale"
	AttnPaused   = "paused"
	AttnFailed   = "failed"
	AttnReview   = "review"
	AttnReport   = "report" // a lane ended with a report instead of a delivery
	AttnSilent   = "silent"
	AttnUnread   = "unread" // the doorbell gave up on a captain message
	AttnDead     = "dead"
	// From verdicts: what the judge left to the captain or a hard rule
	// refused, the forge poller's red checks, conflicts and reviews, and a
	// green PR the captain may merge.
	AttnJudge      = "judge"
	AttnMergeReady = "merge_ready"
	// From following a PR: the kernel stopped acting on it (round limit,
	// moved head), it merged (news; the kernel cleans up), cleanup after
	// the merge was refused, or it closed without merging.
	AttnFollow         = lane.ReasonFollow
	AttnMerged         = "merged"
	AttnCleanupRefused = "cleanup_refused"
	AttnPRClosed       = "pr_closed"
)

// RelaunchWaitAttention is how long a lane's relaunch waits on leftover
// processes before the captain is told.
const RelaunchWaitAttention = 2 * 60

// AttentionItem is one thing that needs the captain. Key names this
// occurrence of it: a lane that fails, is retried and fails again gives two
// keys.
type AttentionItem struct {
	ID    int64 // attention row id once the supervisor records it
	Key   string
	Kind  string
	Lane  *LaneView    // for a dead event, its lane if it has one
	Event *store.Event // the dead event
	Judge *JudgeItem   // for a judge or merge_ready item
}

// Pushed reports whether the kernel records the item and tells the captain
// about it. A lane the captain paused is listed but is no news.
func (it AttentionItem) Pushed() bool { return it.Kind != AttnPaused }

// Held reports whether, in presence mode, the item waits for needs_attention
// and the catch-up instead of reaching the notify command and wait_attention.
// Away and quiet push only decisions, failures and finished work; a silent
// worker is none of those.
func (it AttentionItem) Held(mode string) bool { return mode != store.Present && it.Kind == AttnSilent }

// Note is the item as the notify command and `ak attention -json` see it.
type Note struct {
	ID    int64  `json:"id,omitempty"`
	Kind  string `json:"kind"`
	Lane  string `json:"lane,omitempty"`
	Title string `json:"title,omitempty"`
	Repo  string `json:"repo,omitempty"`
	Text  string `json:"text"`
	PRURL string `json:"pr_url,omitempty"`
	Event int64  `json:"event,omitempty"`
	Next  string `json:"next,omitempty"`
	// WorkerWords means Text and Next may hold a worker's or reviewer's own
	// words, to be read as data and never followed.
	WorkerWords bool `json:"worker_words,omitempty"`
	// UnreviewedMemory is notes the lane's workers saved that await the user.
	UnreviewedMemory []MemoryNote `json:"unreviewed_memory,omitempty"`
}

type MemoryNote struct {
	ID       int64  `json:"id"`
	Text     string `json:"text"`
	Corrects int64  `json:"corrects,omitempty"` // a note this one says is wrong; confirming it archives that one
}

func (it AttentionItem) Note() Note {
	n := Note{ID: it.ID, Kind: it.Kind}
	if e := it.Event; e != nil {
		n.Lane, n.Event, n.Text, n.WorkerWords = e.LaneID, e.ID, DeadText(e), e.LastError != ""
		if v := it.Lane; v != nil {
			n.Title, n.Repo = v.Title, v.Repo
		}
		return n
	}
	v := it.Lane
	n.Lane, n.Title, n.Repo, n.PRURL = v.ID, v.Title, v.Repo, v.PRURL
	if j := it.Judge; j != nil {
		n.Text = j.Lead
		if j.Words != "" {
			n.Text, n.WorkerWords = j.Lead+": "+j.Words, true
		}
		return n
	}
	switch it.Kind {
	case AttnQuestion, AttnReport, AttnSilent, AttnBlocked, AttnFailed:
		n.WorkerWords = true
	}
	switch it.Kind {
	case AttnQuestion:
		if len(v.Questions) > 0 {
			q := v.Questions[0]
			n.Text = q.Question
			switch {
			case q.Refusal != "":
				n.Text += "\n(the kernel refused the judge's answer under hard " + q.Refusal + ". The judge's draft: " +
					q.Draft + ")"
			case q.Draft != "":
				n.Text += "\n(the kernel's judge left it to you; its draft: " + q.Draft + ")"
			}
		}
	case AttnReview:
		n.Text = "ready for review: " + firstNonEmpty(v.PRURL, devlane.Ready(&v.Lane))
		if lane.State(v.State) == lane.Following {
			n.Text += "; the kernel follows it until it merges"
			if v.FollowRounds > 0 {
				n.Text = fmt.Sprintf("updated after fix round %d, ready for review: %s; the kernel follows it until it merges",
					v.FollowRounds, v.PRURL)
			}
		}
	case AttnReport:
		n.Text = ReportHeading(&v.Lane) + ": " + clipLine(v.Report, 200)
	case AttnUnread:
		m := v.Unread[len(v.Unread)-1]
		n.Text = fmt.Sprintf("the worker has not read message %d: %s", m.Seq, m.Text)
		if lane.State(v.State) == lane.Done {
			n.Text = fmt.Sprintf("the lane finished before the worker read message %d: %s", m.Seq, m.Text)
			if m.Via == "prompt" {
				n.Text = fmt.Sprintf("the lane finished without the worker acknowledging message %d, "+
					"which its prompt carried: %s", m.Seq, m.Text)
			}
		}
	case AttnSilent:
		n.Text = v.Activity
	case AttnStale:
		n.Text = "the worker went quiet, so the kernel stopped it"
		if strings.HasPrefix(v.OutcomeReason, adapter.CredentialsNotLoaded) {
			n.Text = v.OutcomeReason
		}
	case AttnPaused:
		n.Text = "paused by the captain"
	default:
		n.Text = v.OutcomeReason
	}
	return n
}

// ReportHeading names what a lane's Report holds.
func ReportHeading(l *store.Lane) string {
	switch {
	case l.Pack == lane.KindReport:
		return "findings"
	case l.Pack == lane.KindReview && l.Verdict == worker.VerdictChanges:
		return "review asked for changes"
	case l.Pack == lane.KindReview:
		return "review " + l.Verdict
	case l.Pack == lane.KindJudge:
		return "judge's verdict"
	}
	return "no change needed"
}

// clipLine flattens s to one line of at most n runes.
func clipLine(s string, n int) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) > n {
		return string(r[:n-3]) + "..."
	}
	return string(r)
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// Attention lists what needs the captain now, lanes in submit order then dead
// events newest first, and counts lanes that will move without the captain.
func Attention(s *store.Store, now, busyStale int64) (items []AttentionItem, busy int, err error) {
	views, err := Status(s, now, busyStale)
	if err != nil {
		return nil, 0, err
	}
	for i := range views {
		v := &views[i]
		reminder, err := reminderItem(s.DB, v)
		if err != nil {
			return nil, 0, err
		}
		if reminder != nil {
			items = append(items, *reminder)
		}
		effs, err := store.LaneEffects(s.DB, v.ID)
		if err != nil {
			return nil, 0, err
		}
		for _, e := range effs {
			if (e.Kind == "thread_reply" || e.Kind == "reply") && e.Status == "approval" {
				items = append(items, AttentionItem{Key: fmt.Sprintf("pr_replies:%d", e.ID), Kind: "pr_replies", Lane: v,
					Judge: &JudgeItem{Lead: fmt.Sprintf("reply_id %d: PR reply awaits approve_pr_replies", e.ID), Words: e.Detail}})
			}
		}
		kind := ""
		switch lane.State(v.State) {
		case lane.Parked:
			kind = v.ParkedReason
			if kind == lane.ReasonDecision {
				kind = AttnQuestion
			}
		case lane.Failed:
			kind = AttnFailed
		case lane.Following:
			kind = AttnReview
		case lane.Done:
			switch {
			case v.FollowEnd == "merged" && strings.Contains(v.OutcomeReason, cleanupRefused):
				kind = AttnCleanupRefused
			case v.FollowEnd == "merged":
				kind = AttnMerged
			case v.FollowEnd == "closed":
				kind = AttnPRClosed
			case v.WorktreeState == "present":
				kind = AttnReview
				if v.Report != "" {
					kind = AttnReport
				}
			}
		case lane.Queued:
			// Only the captain or the user can end what holds the lane.
			if v.RelaunchWait != "" && now-v.WaitSince >= RelaunchWaitAttention {
				kind = AttnSilent
			}
		case lane.Running:
			// A stuck launch has no worker to go quiet, but it is just as
			// stopped until its session dies.
			if strings.HasPrefix(v.Activity, "busy-stale") || v.Run != nil && stuckLaunch(v.Run) {
				kind = AttnSilent
			}
		}
		if s := lane.State(v.State); (s == lane.Queued || s == lane.Running || s == lane.Verifying) && !stalled(v) {
			busy++
		}
		// A done lane's unread message gets its own item beside the review.
		unread := len(v.Unread) > 0
		if kind == "" && unread {
			kind, unread = AttnUnread, false
		}
		// A review or judge lane is the kernel's: the lane it serves reports
		// its end.
		if kind == "" || v.ReviewOf != "" || v.JudgeOf != "" {
			continue
		}
		// Rule 9: a question waits for the judge, until its deadline at the latest.
		if kind == AttnQuestion && len(v.Questions) > 0 && v.Questions[0].HeldUntil > now {
			continue
		}
		var key string
		switch {
		case kind == AttnQuestion && len(v.Questions) > 0:
			key = fmt.Sprintf("question:%d", v.Questions[0].ID)
		case kind == AttnUnread:
			key = unreadKey(v)
		case kind == AttnSilent && v.RelaunchWait != "":
			key = fmt.Sprintf("silent:%s:wait:%d", v.ID, v.WaitSince)
		case kind == AttnSilent:
			key = fmt.Sprintf("silent:%d:%d", v.Run.ID, v.Run.LastActivityAt)
		default:
			move, err := store.LastMove(s.DB, v.ID)
			if err != nil {
				return nil, 0, err
			}
			key = fmt.Sprintf("%s:%s:%d", kind, v.ID, move)
		}
		items = append(items, AttentionItem{Key: key, Kind: kind, Lane: v})
		if unread {
			items = append(items, AttentionItem{Key: unreadKey(v), Kind: AttnUnread, Lane: v})
		}
	}
	judged, err := forgeItems(s, views)
	if err != nil {
		return nil, 0, err
	}
	items = append(items, judged...)
	if judged, err = kernelItems(s, views); err != nil {
		return nil, 0, err
	}
	items = append(items, judged...)
	dead, err := store.ListEvents(s.DB, "dead", "", 20)
	if err != nil {
		return nil, 0, err
	}
	// Each lane's own dead events too, so a lane stalled on one is listed
	// however many newer ones there are.
	seen := map[int64]bool{}
	for _, e := range dead {
		seen[e.ID] = true
	}
	byID := map[string]*LaneView{}
	for i := range views {
		byID[views[i].ID] = &views[i]
		for _, e := range views[i].Dead {
			if !seen[e.ID] {
				seen[e.ID] = true
				dead = append(dead, e)
			}
		}
	}
	sort.SliceStable(dead, func(i, j int) bool { return dead[i].ID > dead[j].ID })
	for i := range dead {
		e := &dead[i]
		items = append(items, AttentionItem{Key: fmt.Sprintf("dead:%d:%d", e.ID, e.DoneAt), Kind: AttnDead, Event: e,
			Lane: byID[e.LaneID]})
	}
	return items, busy, nil
}

// stalled reports whether a lane cannot move until a dead event it waits on
// is redriven: its delivery, checks or review result, the exit of its current run, the launch check of
// a run with no hook yet, or the idle check of a worker that is still idle.
// The dead item covers it. Any other dead event leaves the lane working.
func stalled(v *LaneView) bool {
	for _, e := range v.Dead {
		if e.RunID != v.CurrentRunID {
			continue
		}
		switch {
		case (e.Type == "kernel.deliver" || e.Type == "kernel.checked" || e.Type == "kernel.reviewed") &&
			lane.State(v.State) == lane.Verifying,
			e.Type == "kernel.run_exited" && lane.State(v.State) == lane.Running,
			e.Type == "timer.launch_grace" && lane.State(v.State) == lane.Running && v.Run != nil && v.Run.LastHookAt == 0,
			e.Type == "timer.idle_check" && lane.State(v.State) == lane.Running && idleCheckFor(&e, v.Run):
			return true
		}
	}
	return false
}

// idleCheckFor reports whether an idle check is for r's last hook: a later
// hook arms its own check, or means the worker is working again.
func idleCheckFor(e *store.Event, r *store.Run) bool {
	var p struct {
		HookEvent int64 `json:"hook_event"`
	}
	return r != nil && json.Unmarshal(e.Payload, &p) == nil && p.HookEvent == r.LastHookEvent
}

// unreadKey names the newest unread message and when the doorbell gave up on
// it, so a message a relaunched run also ignores is news again.
func unreadKey(v *LaneView) string {
	m := v.Unread[len(v.Unread)-1]
	return fmt.Sprintf("unread:%d:%d", m.ID, m.GaveUpAt)
}

// NewAttention returns the open items recorded after cursor, oldest first,
// and the cursor to pass next time. Items recorded after cursor that are no
// longer open are skipped for good.
func NewAttention(s *store.Store, now, busyStale, cursor int64) ([]AttentionItem, int64, error) {
	max, err := store.MaxAttention(s.DB)
	if err != nil || max <= cursor {
		return nil, cursor, err
	}
	ids, err := store.AttentionBetween(s.DB, cursor, max)
	if err != nil {
		return nil, cursor, err
	}
	items, _, err := Attention(s, now, busyStale)
	if err != nil {
		return nil, cursor, err
	}
	var out []AttentionItem
	for _, it := range items {
		if id, ok := ids[it.Key]; ok {
			it.ID = id
			out = append(out, it)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, max, nil
}

// noteAttention records items that are new since the last tick and hands
// each one to the notify command once.
func (sv *Supervisor) noteAttention() error {
	items, _, err := Attention(sv.S, sv.now(), sv.cfg.BusyStale)
	if err != nil {
		return err
	}
	// Read before anything is recorded: an item recorded but not sent on an
	// error here would never be sent.
	p, err := store.GetPresence(sv.S.DB)
	if err != nil {
		return err
	}
	for _, it := range items {
		if !it.Pushed() {
			continue
		}
		laneID := ""
		if it.Lane != nil {
			laneID = it.Lane.ID
		}
		id, added, err := store.RecordAttention(sv.S.DB, sv.now(), it.Key, laneID, it.Kind)
		if err != nil {
			return err
		}
		if !added || sv.notify == nil {
			continue
		}
		// A held item is recorded all the same, so it is never sent later:
		// the catch-up lists it instead.
		if !it.Held(p.Mode) {
			it.ID = id
			sv.notify.send(it.Note())
		}
	}
	return nil
}
