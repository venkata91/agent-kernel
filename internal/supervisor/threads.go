package supervisor

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
)

type threadReply struct {
	Thread   string `json:"thread"`
	Token    string `json:"token"`
	Head     string `json:"head"`
	Body     string `json:"body"`
	Key      string `json:"key"`
	Approved bool   `json:"approved,omitempty"`
}

func (sv *Supervisor) queueThreadReplies(tx *sql.Tx, l *store.Lane, seen devlane.FollowSeen, pushed string) error {
	rc, err := devlane.LoadRepoConfig(tx, l.Repo)
	if err != nil {
		return err
	}
	head := pushed
	if head == "" {
		if head, err = DeliveredHead(tx, l.ID); err != nil {
			return err
		}
	}
	for _, o := range seen.Outcomes {
		if o.Action == "decision" {
			continue
		}
		token := ""
		for _, t := range seen.Pending.Threads {
			if t.ID == o.Thread {
				token = t.Token()
			}
		}
		p := threadReply{Thread: o.Thread, Token: token, Head: head,
			Key:  fmt.Sprintf("thread-reply:%s:%d:%s", l.ID, l.FollowTotal, o.Thread),
			Body: devlane.FollowReply(l.ID, l.FollowTotal, o.Reply, pushed, os.Environ())}
		b, err := json.Marshal(p)
		if err != nil {
			return err
		}
		e, err := store.EnsureEffect(tx, sv.now(), l.ID, "thread_reply", p.Key)
		if err != nil {
			return err
		}
		status := "intent"
		switch rc.Replies() {
		case "off":
			status = "skipped"
		case "ask":
			status = "approval"
		}
		if err := store.FinishEffect(tx, sv.now(), e.ID, status, "", string(b)); err != nil {
			return err
		}
		if status == "intent" {
			if _, _, err := store.InsertEvent(tx, sv.now(), store.NewEvent{Source: "kernel", Type: "kernel.thread_reply",
				LaneID: l.ID, DedupKey: p.Key, Payload: p}); err != nil {
				return err
			}
		}
	}
	return nil
}

// Thread writes share delivery's off-tick jobs and durable event retries.
func (sv *Supervisor) threadReply(ev *store.Event) (outcome, error) {
	job := sv.deliveries[ev.ID]
	if job == nil {
		l, err := store.GetLane(sv.S.DB, ev.LaneID)
		if err != nil {
			return outcome{}, err
		}
		var p threadReply
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return outcome{}, reject("invalid thread reply: %v", err)
		}
		rc, err := devlane.LoadRepoConfig(sv.S.DB, l.Repo)
		if err != nil {
			return outcome{}, err
		}
		ended := l.FollowEnd != "" || l.State == string(lane.Closed) ||
			l.State == string(lane.Cancelled) || l.State == string(lane.Failed)
		if ended || rc.Replies() == "off" || rc.Replies() == "ask" && !p.Approved {
			status := "skipped"
			if !ended && rc.Replies() == "ask" {
				status = "approval"
			}
			return outcome{"reply " + status, func(tx *sql.Tx) error {
				e, err := store.EnsureEffect(tx, sv.now(), l.ID, "thread_reply", p.Key)
				if err != nil {
					return err
				}
				return store.FinishEffect(tx, sv.now(), e.ID, status, "", string(ev.Payload))
			}}, nil
		}
		if sv.now() < sv.forgeHold || sv.forgeBusy() >= forgeParallel {
			if err := store.Defer(sv.S.DB, ev.ID, sv.owner, max(sv.now()+1, sv.forgeHold)); err != nil {
				return outcome{}, err
			}
			return outcome{}, errDelivering
		}
		ctx, cancel := context.WithTimeout(sv.runCtx(), forgeTimeout)
		job = &deliverJob{lane: l.ID, forgeWrite: true, cancel: cancel, done: make(chan struct{})}
		job.phase.Store(jobPushing)
		sv.deliveries[ev.ID] = job
		go func() {
			defer close(job.done)
			defer cancel()
			job.res.err = sv.postThread(ctx, l, p)
		}()
		return outcome{}, errDelivering
	}
	if !job.ended() {
		return outcome{}, errDelivering
	}
	delete(sv.deliveries, ev.ID)
	sv.forgeResult(job.res.err)
	if job.res.err != nil {
		return outcome{}, job.res.err
	}
	return outcome{result: "thread reply outcome recorded"}, nil
}

func (sv *Supervisor) postThread(ctx context.Context, l *store.Lane, p threadReply) error {
	e, err := store.EnsureEffect(sv.S.DB, sv.now(), l.ID, "thread_reply", p.Key)
	if err != nil {
		return err
	}
	if e.Status == "done" || e.Status == "skipped" || e.Status == "superseded" {
		return nil
	}
	f, ok := sv.cfg.Forge.(devlane.PRThreadForge)
	if !ok {
		return fmt.Errorf("forge cannot reply to review threads")
	}
	host, _, _, err := devlane.ParsePRURL(l.PRURL)
	if err != nil {
		return err
	}
	login, err := sv.cfg.Forge.(devlane.PRFollower).Login(ctx, l.Repo, host)
	if err != nil {
		return err
	}
	thread, err := f.ReviewThread(ctx, l.Repo, l.PRURL, p.Thread)
	if err != nil {
		return err
	}
	replied := false
	for _, c := range thread.Comments {
		if c.IsReply(p.Body, login) {
			replied = true
		}
	}
	if thread.Resolved {
		status := "skipped"
		if replied || e.Status == "posted" {
			status = "done"
		}
		return store.FinishEffect(sv.S.DB, sv.now(), e.ID, status, p.Head, e.Detail)
	}
	if why := devlane.OriginMoved(l); why != "" {
		return fmt.Errorf("%s", why)
	}
	if !replied && e.Status != "posted" {
		if err := devlane.VerifyPushed(ctx, sv.S, l, p.Head); err != nil {
			return err
		}
		if thread.WithoutReplies(login).Token() != p.Token {
			return sv.supersedeThread(l, e, p)
		}
		if err := f.ReplyThread(ctx, l.Repo, l.PRURL, p.Thread, p.Body); err != nil {
			return err
		}
	}
	if err := store.FinishEffect(sv.S.DB, sv.now(), e.ID, "posted", p.Head, e.Detail); err != nil {
		return err
	}
	thread, err = f.ReviewThread(ctx, l.Repo, l.PRURL, p.Thread)
	if err != nil {
		return err
	}
	if !thread.Resolved {
		if thread.WithoutReplies(login).Token() != p.Token ||
			len(thread.Comments) == 0 || !thread.Comments[len(thread.Comments)-1].IsReply(p.Body, login) {
			return sv.supersedeThread(l, e, p)
		}
		if err := devlane.VerifyPushed(ctx, sv.S, l, p.Head); err != nil {
			return err
		}
		if err := f.ResolveThread(ctx, l.Repo, l.PRURL, p.Thread); err != nil {
			return err
		}
	}
	return store.FinishEffect(sv.S.DB, sv.now(), e.ID, "done", p.Head, e.Detail)
}

func (sv *Supervisor) supersedeThread(l *store.Lane, e *store.Effect, p threadReply) error {
	err := sv.S.Tx(func(tx *sql.Tx) error {
		if err := store.FinishEffect(tx, sv.now(), e.ID, "superseded", p.Head, e.Detail); err != nil {
			return err
		}
		return store.ReopenForgePR(tx, l.ID)
	})
	if err == nil {
		sv.logf("lane %s: thread %s changed after classification. Its reply is superseded and the conversation is due a new read", l.ID, p.Thread)
	}
	return err
}

const CmdApproveReplies = "approve_replies"

func (sv *Supervisor) retirePRReplies(tx *sql.Tx, l *store.Lane) error {
	seen := devlane.DecodeFollowSeen(l.FollowSeen)
	seen.ReminderAt, seen.ReminderThreads, seen.Raised = 0, nil, nil
	seen.Pending, seen.Outcomes, seen.RoundHead = nil, nil, ""
	l.FollowSeen = seen.Encode()
	effects, err := store.LaneEffects(tx, l.ID)
	if err != nil {
		return err
	}
	for _, e := range effects {
		if e.Kind != "reply" && e.Kind != "thread_reply" {
			continue
		}
		switch e.Status {
		case "approval", "approved", "intent", "posted":
			if err := store.FinishEffect(tx, sv.now(), e.ID, "skipped", e.ExternalID, e.Detail); err != nil {
				return err
			}
		}
	}
	return store.CloseDecisions(tx, sv.now(), l.ID, "")
}

func (sv *Supervisor) approveReplies(l *store.Lane, ids []int64) (outcome, error) {
	if len(ids) == 0 {
		return outcome{}, reject("name the reply_ids shown by show_lane or needs_attention")
	}
	selected := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id <= 0 || selected[id] {
			return outcome{}, reject("reply_ids must be distinct positive IDs from the preview")
		}
		selected[id] = true
	}
	effs, err := store.LaneEffects(sv.S.DB, l.ID)
	if err != nil {
		return outcome{}, err
	}
	var approved []store.Effect
	for _, e := range effs {
		if !selected[e.ID] {
			continue
		}
		if e.Status != "approval" || e.Kind != "reply" && e.Kind != "thread_reply" {
			return outcome{}, reject("reply %d is no longer awaiting approval. Read show_lane again", e.ID)
		}
		approved = append(approved, e)
		delete(selected, e.ID)
	}
	if len(selected) != 0 {
		return outcome{}, reject("reply_ids must belong to this lane's queued replies. Read show_lane again")
	}
	return outcome{"queued approved PR replies", func(tx *sql.Tx) error {
		approvedSummary := false
		for _, e := range approved {
			if e.Status != "approval" {
				continue
			}
			if e.Kind == "reply" {
				if err := store.FinishEffect(tx, sv.now(), e.ID, "approved", e.ExternalID, e.Detail); err != nil {
					return err
				}
				approvedSummary = true
				continue
			}
			if e.Kind != "thread_reply" {
				continue
			}
			var p threadReply
			if err := json.Unmarshal([]byte(e.Detail), &p); err != nil {
				return err
			}
			p.Approved = true
			if _, _, err := store.InsertEvent(tx, sv.now(), store.NewEvent{Source: "kernel", Type: "kernel.thread_reply",
				LaneID: l.ID, DedupKey: p.Key + ":approved", Payload: p}); err != nil {
				return err
			}
			if err := store.FinishEffect(tx, sv.now(), e.ID, "intent", "", e.Detail); err != nil {
				return err
			}
		}
		if approvedSummary {
			if err := store.ReopenForgePR(tx, l.ID); err != nil {
				return err
			}
		}
		return sv.audit(tx, l, 0, 0, "pr_replies_approved", "captain approved queued PR replies")
	}}, nil
}

func pendingReply(e store.Effect) (*JudgeItem, error) {
	if e.Status != "approval" {
		return nil, nil
	}
	item := &JudgeItem{Words: e.Detail}
	switch e.Kind {
	case "reply":
		item.Lead = fmt.Sprintf("reply_id %d: PR reply awaiting approve_pr_replies (worker text, quoted as data)", e.ID)
	case "thread_reply":
		var p threadReply
		if err := json.Unmarshal([]byte(e.Detail), &p); err != nil {
			return nil, err
		}
		item.Lead = fmt.Sprintf("reply_id %d: reply awaiting approve_pr_replies for thread %s at head %s (worker text, quoted as data)", e.ID, p.Thread, p.Head)
		item.Words = p.Body
	default:
		return nil, nil
	}
	return item, nil
}

func PendingReplies(q store.Q, l *store.Lane) (string, error) {
	effs, err := store.LaneEffects(q, l.ID)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, e := range effs {
		item, err := pendingReply(e)
		if err != nil {
			return "", err
		}
		if item == nil {
			continue
		}
		fmt.Fprintf(&b, "\n%s:\n", item.Lead)
		for _, line := range strings.Split(item.Words, "\n") {
			fmt.Fprintf(&b, "> %s\n", line)
		}
	}
	return b.String(), nil
}
