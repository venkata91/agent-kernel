package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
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

// An ak from before accounts bumps the epoch but not account_epoch. It may
// not lead while a lane of a repo with an account is open or a submit for
// one is queued; other repos' lanes don't stop it.
func TestPreAccountLeaderRefused(t *testing.T) {
	const old = `INSERT INTO leader (id, epoch, pid, pid_start, boot_id, host, acquired_at, kinds_epoch, verify_epoch,
		judge_epoch, act_epoch, follow_epoch) VALUES (1, 1, 9, 's', 'b', 'h', 1, 1, 1, 1, 1, 1)
		ON CONFLICT(id) DO UPDATE SET epoch = epoch + 1, kinds_epoch = epoch + 1, verify_epoch = epoch + 1,
		judge_epoch = epoch + 1, act_epoch = epoch + 1, follow_epoch = epoch + 1, pid = excluded.pid`
	refused := func(err error) bool { return err != nil && strings.Contains(err.Error(), "github account") }
	s := open(t)
	for _, r := range []Repo{{Name: "plain", Path: "/plain", Config: `{"review":true}`},
		{Name: "acct", Path: "/acct", Account: "bob"}} {
		if err := InsertRepo(s.DB, &r); err != nil {
			t.Fatal(err)
		}
	}
	l := &Lane{ID: "l1", Pack: "dev", Title: "t", Task: "do", Repo: "/plain", BaseBranch: "main", Branch: "ak/l1",
		WorktreeState: "present", State: "running", Delivery: "pr"}
	if err := InsertLane(s.DB, l); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(old); err != nil {
		t.Fatalf("a lane of a repo without an account: %v", err)
	}
	l = &Lane{ID: "l2", Pack: "dev", Title: "t", Task: "do", Repo: "/acct", BaseBranch: "main", Branch: "ak/l2",
		WorktreeState: "none", State: "queued", Delivery: "local"}
	if err := InsertLane(s.DB, l); err != nil {
		t.Fatal(err)
	}
	for _, st := range []string{"queued", "running", "done", "parked"} {
		l.State = st
		if err := SaveLane(s.DB, l, 2); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(old); !refused(err) {
			t.Fatalf("%s lane: %v", st, err)
		}
	}
	l.State = "closed"
	if err := SaveLane(s.DB, l, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(old); err != nil {
		t.Fatalf("closed lane: %v", err)
	}
	for _, c := range []struct {
		repo string
		ok   bool
	}{{"/plain", true}, {"/acct", false}} {
		if _, err := s.DB.Exec(`UPDATE events SET status = 'done'`); err != nil {
			t.Fatal(err)
		}
		if _, _, err := InsertEvent(s.DB, 1, NewEvent{Source: "captain", Type: "captain.submit", DedupKey: c.repo,
			Payload: json.RawMessage(`{"task":"x","repo":"` + c.repo + `"}`)}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(old); c.ok != (err == nil) || !c.ok && !refused(err) {
			t.Fatalf("submit for %s queued: %v", c.repo, err)
		}
	}
	// A dead submit counts too: redriving it queues it again.
	for st, ok := range map[string]bool{"dead": false, "done": true} {
		if _, err := s.DB.Exec(`UPDATE events SET status = ?`, st); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(old); ok != (err == nil) || !ok && !refused(err) {
			t.Fatalf("%s submit: %v", st, err)
		}
	}
	if _, err := BumpEpoch(s.DB, Leader{PID: 2}); err != nil {
		t.Fatal(err)
	}
	if ld, _ := CurrentLeader(s.DB); !ld.Accounts {
		t.Fatalf("%+v", ld)
	}
}

// An account kept in the settings JSON before it had a column moves to the
// column, and the JSON keeps the other settings.
func TestRepoAccountMigrates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ak.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []Repo{{Name: "json", Path: "/json", Config: `{"review":true,"account":"bob"}`},
		{Name: "both", Path: "/both", Config: `{"account":"old"}`, Account: "new"},
		{Name: "bad", Path: "/bad", Config: `{`}} {
		if err := InsertRepo(s.DB, &r); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for name, want := range map[string][2]string{"json": {"bob", `{"review":true}`}, "both": {"new", `{}`},
		"bad": {"", `{`}} {
		r, err := GetRepo(s.DB, name)
		if err != nil || r.Account != want[0] || r.Config != want[1] {
			t.Errorf("%s: %+v %v, want %v", name, r, err, want)
		}
	}
}

// An ak from before skills bumps the epoch but not skills_epoch. It would
// launch workers without the pack, so it may not lead while a pin is set or
// an open lane has a skills version.
func TestPreSkillsLeaderRefused(t *testing.T) {
	const old = `INSERT INTO leader (id, epoch, pid, pid_start, boot_id, host, acquired_at, kinds_epoch, verify_epoch,
		judge_epoch, act_epoch, follow_epoch, account_epoch) VALUES (1, 1, 9, 's', 'b', 'h', 1, 1, 1, 1, 1, 1, 1)
		ON CONFLICT(id) DO UPDATE SET epoch = epoch + 1, kinds_epoch = epoch + 1, verify_epoch = epoch + 1,
		judge_epoch = epoch + 1, act_epoch = epoch + 1, follow_epoch = epoch + 1, account_epoch = epoch + 1, pid = excluded.pid`
	refused := func(err error) bool { return err != nil && strings.Contains(err.Error(), "skills") }
	s := open(t)
	l := &Lane{ID: "l1", Pack: "dev", Title: "t", Task: "do", Repo: "/r", BaseBranch: "main", Branch: "ak/l1",
		WorktreeState: "present", State: "running", Delivery: "pr"}
	if err := InsertLane(s.DB, l); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(old); err != nil {
		t.Fatalf("no pin, no pinned lane: %v", err)
	}
	if err := SetMeta(s.DB, "skills_pin", `{"tag":"v1"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(old); !refused(err) {
		t.Fatalf("pinned: %v", err)
	}
	if err := ClearMeta(s.DB, "skills_pin"); err != nil {
		t.Fatal(err)
	}
	l.Skills = "v1@abc"
	if err := SaveLane(s.DB, l, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(old); !refused(err) {
		t.Fatalf("a lane with skills: %v", err)
	}
	l.State = "closed"
	if err := SaveLane(s.DB, l, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(old); err != nil {
		t.Fatalf("closed lane: %v", err)
	}
	if err := SetMeta(s.DB, "skills_pin", `{"tag":"v1"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := BumpEpoch(s.DB, Leader{PID: 2}); err != nil {
		t.Fatal(err)
	}
	if ld, _ := CurrentLeader(s.DB); !ld.Skills {
		t.Fatalf("%+v", ld)
	}
}

func TestDevOnlySkillsLeaderRefused(t *testing.T) {
	const old = `INSERT INTO leader (id, epoch, pid, pid_start, boot_id, host, acquired_at, kinds_epoch, verify_epoch,
		judge_epoch, act_epoch, follow_epoch, account_epoch, skills_epoch) VALUES (1, 1, 9, 's', 'b', 'h', 1, 1, 1, 1, 1, 1, 1, 1)
		ON CONFLICT(id) DO UPDATE SET epoch = epoch + 1, kinds_epoch = epoch + 1, verify_epoch = epoch + 1,
		judge_epoch = epoch + 1, act_epoch = epoch + 1, follow_epoch = epoch + 1, account_epoch = epoch + 1,
		skills_epoch = epoch + 1, pid = excluded.pid`
	for _, reviewer := range []string{"present", "absent", ""} {
		t.Run("pin/"+reviewer, func(t *testing.T) {
			s := open(t)
			if err := SetMeta(s.DB, "skills_pin", `{"tag":"v1","reviewer":"`+reviewer+`"}`); err != nil {
				t.Fatal(err)
			}
			_, err := s.DB.Exec(old)
			if reviewer == "absent" {
				if err != nil {
					t.Fatalf("worker-only pin: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "reviewer") {
				t.Fatalf("reviewer-capable or unknown pin: %v", err)
			}
			if _, err := BumpEpoch(s.DB, Leader{PID: 2}); err != nil {
				t.Fatal(err)
			}
			if l, err := CurrentLeader(s.DB); err != nil || !l.Skills || !l.ReviewerSkills {
				t.Fatalf("current capabilities: %+v %v", l, err)
			}
			if _, err := s.DB.Exec(old); reviewer != "absent" && err == nil {
				t.Fatal("old upsert took over from a current leader")
			}
		})
	}
	for _, kind := range []string{"report", "review"} {
		t.Run("lane/"+kind, func(t *testing.T) {
			s := open(t)
			l := &Lane{ID: "l1", Pack: kind, State: "failed", Skills: "v1@abc"}
			if err := InsertLane(s.DB, l); err != nil {
				t.Fatal(err)
			}
			if _, err := s.DB.Exec(old); err == nil || !strings.Contains(err.Error(), "reviewer") {
				t.Fatalf("old leader could retry a reviewer version: %v", err)
			}
			l.State = "closed"
			if err := SaveLane(s.DB, l, 2); err != nil {
				t.Fatal(err)
			}
			if _, err := s.DB.Exec(old); err != nil {
				t.Fatalf("closed lane: %v", err)
			}
		})
	}
}
