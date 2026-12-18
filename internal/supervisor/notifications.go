package supervisor

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
)

const followSweepSeconds = 900

type notificationState struct {
	LastModified string
	Since        string
	At           int64
	Serial       int64
	Fallback     bool
}

type notificationJob struct {
	cancel context.CancelFunc
	done   chan struct{}
	state  notificationState
	result devlane.PRNotifications
	err    error
}

func notificationKey(q store.Q, l *store.Lane) (string, string, error) {
	host, _, _, err := devlane.ParsePRURL(l.PRURL)
	if err != nil {
		return "", "", err
	}
	rc, err := devlane.LoadRepoConfig(q, l.Repo)
	return "pr_notifications:" + host + ":" + rc.Account, host, err
}

func readNotificationState(q store.Q, key string) (notificationState, error) {
	raw, _, err := store.MetaValue(q, key)
	var state notificationState
	if err == nil && raw != "" {
		err = json.Unmarshal([]byte(raw), &state)
	}
	return state, err
}

// Each account has one conditional feed read. Only explicitly owned URLs
// turn into dirty marks, atomically with advancing that account's cursor.
func (sv *Supervisor) pollNotifications() error {
	reader, ok := sv.cfg.Forge.(devlane.NotificationReader)
	if !ok {
		return nil
	}
	ls, err := store.ListLanes(sv.S.DB, "")
	if err != nil {
		return err
	}
	groups := map[string][]store.Lane{}
	hosts := map[string]string{}
	for _, l := range ls {
		if !watchingFollow(&l) && l.FollowRound == "" {
			continue
		}
		if _, _, _, err := devlane.ParsePRURL(l.PRURL); err != nil {
			key := "notifications:" + l.ID
			if sv.now() >= sv.forgeSkip[key] {
				sv.logf("lane %s: conditional notifications unavailable, using PR reads: %v", l.ID, err)
				sv.forgeSkip[key] = sv.now() + followSweepSeconds
			}
			continue
		}
		key, host, err := notificationKey(sv.S.DB, &l)
		if err != nil {
			return err
		}
		groups[key] = append(groups[key], l)
		hosts[key] = host
	}
	if sv.notificationJobs == nil {
		sv.notificationJobs = map[string]*notificationJob{}
	}
	for key, j := range sv.notificationJobs {
		select {
		case <-j.done:
		default:
			continue
		}
		delete(sv.notificationJobs, key)
		if sv.runCtx().Err() != nil {
			continue
		}
		if j.err != nil {
			sv.logf("PR notifications unavailable, using full reads: %v", j.err)
		}
		err := sv.S.Tx(func(tx *sql.Tx) error {
			state := j.state
			state.At, state.Serial, state.Fallback = sv.now(), state.Serial+1, j.err != nil || j.result.Overflow
			if j.err == nil {
				state.LastModified = j.result.LastModified
				state.Since = j.result.Since
			}
			for _, l := range groups[key] {
				if j.err == nil && !j.result.Overflow && !slices.Contains(j.result.URLs, l.PRURL) {
					continue
				}
				if err := store.SetMeta(tx, "pr_dirty:"+l.ID, fmt.Sprint(state.Serial)); err != nil {
					return err
				}
			}
			b, err := json.Marshal(state)
			if err != nil {
				return err
			}
			return store.SetMeta(tx, key, string(b))
		})
		if err != nil {
			return err
		}
	}
	for key, lanes := range groups {
		if len(sv.notificationJobs) >= forgeParallel {
			break
		}
		if sv.notificationJobs[key] != nil {
			continue
		}
		state, err := readNotificationState(sv.S.DB, key)
		if err != nil {
			return err
		}
		if state.At != 0 && sv.now() < state.At+sv.cfg.FollowEvery {
			continue
		}
		ctx, cancel := context.WithTimeout(sv.runCtx(), 10*time.Second)
		j := &notificationJob{cancel: cancel, done: make(chan struct{}), state: state}
		sv.notificationJobs[key] = j
		dir, host := lanes[0].Repo, hosts[key]
		go func() {
			defer close(j.done)
			defer cancel()
			j.result, j.err = reader.Notifications(ctx, dir, host, state.LastModified, state.Since)
		}()
	}
	return nil
}

func (sv *Supervisor) notificationDue(l *store.Lane, now int64) (bool, error) {
	if _, ok := sv.cfg.Forge.(devlane.NotificationReader); !ok {
		return true, nil
	}
	f, err := store.GetForgePR(sv.S.DB, l.ID)
	if err == store.ErrNotFound {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if f.PRURL != l.PRURL || f.NextAt == 0 || f.LastError != "" || now-f.ReadAt >= followSweepSeconds {
		return true, nil
	}
	seen := devlane.DecodeFollowSeen(l.FollowSeen)
	if seen.Moved != "" {
		return true, nil
	}
	if st := DecodePRStatus(f.Status); st != nil {
		for _, r := range st.Runs {
			if r.Result == devlane.CIPending {
				return true, nil
			}
		}
		for _, c := range st.Checks {
			if c.Result == devlane.CIPending {
				return true, nil
			}
		}
	}
	rc, err := devlane.LoadRepoConfig(sv.S.DB, l.Repo)
	if err != nil {
		return false, err
	}
	if rc.ReplyAgeSeconds > 0 {
		for _, at := range seen.Raised {
			if now-at >= rc.ReplyAgeSeconds {
				return true, nil
			}
		}
	}
	dirty, err := store.Meta(sv.S.DB, "pr_dirty:"+l.ID)
	return dirty, err
}
