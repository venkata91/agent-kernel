package store

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestForgeDue(t *testing.T) {
	s := open(t)
	lane := func(id, state, pr string) {
		l := &Lane{ID: id, Pack: "dev", Title: "t", Task: "do", Repo: "/r", BaseBranch: "main", Branch: "ak/" + id,
			WorktreeState: "none", State: state, Delivery: "pr", PRURL: pr}
		if err := InsertLane(s.DB, l); err != nil {
			t.Fatal(err)
		}
	}
	lane("a", "done", "https://x/o/r/pull/1")
	lane("b", "running", "https://x/o/r/pull/2")
	lane("c", "closed", "https://x/o/r/pull/3")
	lane("d", "done", "")
	lane("e", "failed", "https://x/o/r/pull/5")
	due := func(now int64) []string {
		t.Helper()
		ls, err := ForgeDue(s.DB, now)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, l := range ls {
			ids = append(ids, l.ID)
		}
		return ids
	}
	if got := due(0); !reflect.DeepEqual(got, []string{"a", "c", "e"}) {
		t.Fatalf("due %q", got)
	}
	if _, err := GetForgePR(s.DB, "a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get: %v", err)
	}
	f := &ForgePR{LaneID: "a", PRURL: "https://x/o/r/pull/1", Status: `{"state":"OPEN"}`, ReadAt: 5, PolledAt: 5, NextAt: 10,
		Failures: 1, LastError: "e"}
	if err := SaveForgePR(s.DB, f); err != nil {
		t.Fatal(err)
	}
	if got, err := GetForgePR(s.DB, "a"); err != nil || !reflect.DeepEqual(got, f) {
		t.Fatalf("got %+v %v", got, err)
	}
	if got := due(9); !reflect.DeepEqual(got, []string{"c", "e"}) {
		t.Fatalf("due %q", got)
	}
	if got := due(10); !reflect.DeepEqual(got, []string{"c", "e", "a"}) {
		t.Fatalf("due %q", got)
	}
	// Finished stops reads, unless the lane names another PR.
	f.Finished = true
	if err := SaveForgePR(s.DB, f); err != nil {
		t.Fatal(err)
	}
	if got := due(100); !reflect.DeepEqual(got, []string{"c", "e"}) {
		t.Fatalf("due %q", got)
	}
	if open, err := OpenForgePRs(s.DB); err != nil || len(open) != 0 {
		t.Fatalf("open %+v %v", open, err)
	}
	f.PRURL = "https://x/o/r/pull/9"
	if err := SaveForgePR(s.DB, f); err != nil {
		t.Fatal(err)
	}
	if got := due(100); !reflect.DeepEqual(got, []string{"c", "e", "a"}) {
		t.Fatalf("due %q", got)
	}
}

// An ak from before following bumps the epoch but not follow_epoch. It may
// not lead while a lane follows its PR, is parked on it, or is in a round.
func TestPreFollowLeaderRefused(t *testing.T) {
	const old = `INSERT INTO leader (id, epoch, pid, pid_start, boot_id, host, acquired_at, kinds_epoch, verify_epoch,
		judge_epoch, act_epoch) VALUES (1, 1, 9, 's', 'b', 'h', 1, 1, 1, 1, 1)
		ON CONFLICT(id) DO UPDATE SET epoch = epoch + 1, kinds_epoch = epoch + 1, verify_epoch = epoch + 1,
		judge_epoch = epoch + 1, act_epoch = epoch + 1, pid = excluded.pid`
	refused := func(err error) bool { return err != nil && strings.Contains(err.Error(), "follow their PR") }
	s := open(t)
	l := &Lane{ID: "l1", Pack: "dev", Title: "t", Task: "do", Repo: "/r", BaseBranch: "main", Branch: "ak/l1",
		WorktreeState: "present", State: "done", Delivery: "pr"}
	if err := InsertLane(s.DB, l); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(old); err != nil {
		t.Fatalf("done lane: %v", err)
	}
	for _, c := range []struct{ state, reason, round, follow, pr string }{
		{"following", "", "", "", ""}, {"parked", "follow", "", "", ""}, {"running", "", "comments", "", ""},
		{"queued", "", "", "on", ""}, {"running", "", "", "on", ""}, {"cancelled", "", "", "", "https://x/pull/1"}} {
		l.State, l.ParkedReason, l.FollowRound, l.Follow, l.PRURL = c.state, c.reason, c.round, c.follow, c.pr
		if err := SaveLane(s.DB, l, 2); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(old); !refused(err) {
			t.Fatalf("%+v: %v", c, err)
		}
		if _, err := BumpEpoch(s.DB, Leader{PID: 2}); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ state, reason, round, follow string }{
		{"parked", "paused", "", ""}, {"closed", "", "comments", "on"}, {"done", "", "", "on"}} {
		l.State, l.ParkedReason, l.FollowRound, l.Follow, l.PRURL = c.state, c.reason, c.round, c.follow, ""
		if err := SaveLane(s.DB, l, 2); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(old); err != nil {
			t.Fatalf("%+v: %v", c, err)
		}
	}
	for _, p := range []struct{ typ, payload string }{
		{"captain.follow", `{}`}, {"captain.submit", `{"task":"x","follow":"on"}`}} {
		if _, err := s.DB.Exec(`UPDATE events SET status = 'done'`); err != nil {
			t.Fatal(err)
		}
		if _, _, err := InsertEvent(s.DB, 1, NewEvent{Source: "captain", Type: p.typ, DedupKey: p.typ,
			Payload: json.RawMessage(p.payload)}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(old); !refused(err) {
			t.Fatalf("%s pending: %v", p.typ, err)
		}
	}
	if _, err := BumpEpoch(s.DB, Leader{PID: 2}); err != nil {
		t.Fatal(err)
	}
	if ld, _ := CurrentLeader(s.DB); !ld.Follow {
		t.Fatalf("%+v", ld)
	}
}
