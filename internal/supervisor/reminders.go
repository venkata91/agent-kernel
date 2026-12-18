package supervisor

import (
	"fmt"
	"slices"
	"strings"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
)

func pruneThreadRaises(st *devlane.PRStatus, seen *devlane.FollowSeen, login string) {
	live := map[string]bool{}
	ids := map[string]bool{}
	for _, t := range st.Threads {
		t = t.WithoutReplies(login)
		if !t.Resolved && len(t.Comments) > 0 && !t.Comments[len(t.Comments)-1].Ours(login) {
			live[t.Token()], ids[t.ID] = true, true
		}
	}
	for token := range seen.Raised {
		if !live[token] {
			delete(seen.Raised, token)
		}
	}
	seen.ReminderThreads = slices.DeleteFunc(seen.ReminderThreads, func(id string) bool { return !ids[id] })
	if len(seen.ReminderThreads) == 0 {
		seen.ReminderAt = 0
	}
}

func (sv *Supervisor) remindHeldThreads(q store.Q, l *store.Lane, st *devlane.PRStatus, login string) error {
	rc, err := devlane.LoadRepoConfig(q, l.Repo)
	if err != nil {
		return err
	}
	seen := devlane.DecodeFollowSeen(l.FollowSeen)
	pruneThreadRaises(st, &seen, login)
	if rc.ReplyAgeSeconds <= 0 {
		seen.ReminderAt, seen.ReminderThreads = 0, nil
		l.FollowSeen = seen.Encode()
		return store.SaveLane(q, l, sv.now())
	}
	var due []string
	for _, t := range st.Threads {
		t = t.WithoutReplies(login)
		if t.Resolved || len(t.Comments) == 0 || t.Comments[len(t.Comments)-1].Ours(login) {
			continue
		}
		at := seen.Raised[t.Token()]
		if at > 0 && sv.now()-at >= rc.ReplyAgeSeconds {
			due = append(due, t.ID)
			seen.Raised[t.Token()] = sv.now()
		}
	}
	if len(due) == 0 {
		l.FollowSeen = seen.Encode()
		return store.SaveLane(q, l, sv.now())
	}
	seen.ReminderAt, seen.ReminderThreads = sv.now(), due
	l.FollowSeen = seen.Encode()
	return store.SaveLane(q, l, sv.now())
}

func reminderItem(q store.Q, v *LaneView) (*AttentionItem, error) {
	seen := devlane.DecodeFollowSeen(v.FollowSeen)
	if seen.ReminderAt == 0 || len(seen.ReminderThreads) == 0 {
		return nil, nil
	}
	rc, err := devlane.LoadRepoConfig(q, v.Repo)
	if err != nil || rc.ReplyAgeSeconds <= 0 {
		return nil, err
	}
	return &AttentionItem{Key: fmt.Sprintf("pr_reminder:%s:%d", v.ID, seen.ReminderAt), Kind: "pr_reminder", Lane: v,
		Judge: &JudgeItem{Lead: "unanswered review threads still await the captain's decision",
			Words: strings.Join(seen.ReminderThreads, ", ")}}, nil
}
