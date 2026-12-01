package store

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestFindingsRoundTrip(t *testing.T) {
	s := open(t)
	l := &Lane{ID: "l1-r1", Pack: "review", Title: "t", Task: "do", Repo: "/r", BaseBranch: "main", WorktreeState: "none",
		State: "running", Delivery: "none", Severities: true}
	if err := InsertLane(s.DB, l); err != nil {
		t.Fatal(err)
	}
	l.Findings = []Finding{{Where: "a.go:3", Text: "nil deref", Severity: "blocking"}, {Text: "naming", Severity: "nit"}}
	if err := SaveLane(s.DB, l, 2); err != nil {
		t.Fatal(err)
	}
	got, err := GetLane(s.DB, l.ID)
	if err != nil || !got.Severities || !reflect.DeepEqual(got.Findings, l.Findings) {
		t.Fatalf("%+v, %v", got, err)
	}
}

func TestGetVerdict(t *testing.T) {
	s := open(t)
	v := &Verdict{LaneID: "l1", EventID: 4, JudgeLane: "l1-j1", Class: "review_done", Tier: "cheap", Model: "haiku",
		SubjectOccurrence: "l1-r1", Action: "fix", Items: []VerdictItem{{Ref: 2, Disposition: "nit", Note: "style"}},
		Status: VerdictPassedUp}
	if err := InsertVerdict(s.DB, v); err != nil {
		t.Fatal(err)
	}
	got, err := GetVerdict(s.DB, v.ID)
	if err != nil || got.JudgeLane != "l1-j1" || got.Model != "haiku" || got.Status != VerdictPassedUp ||
		!reflect.DeepEqual(got.Items, v.Items) {
		t.Fatalf("%+v, %v", got, err)
	}
	if _, err := GetVerdict(s.DB, 99); err != ErrNotFound {
		t.Fatalf("missing verdict: %v", err)
	}
}

func TestGetDecision(t *testing.T) {
	s := open(t)
	d := &Decision{LaneID: "l1", Question: "which?", Options: []string{"a", "b"}, CreatedAt: 1}
	if err := InsertDecision(s.DB, d); err != nil {
		t.Fatal(err)
	}
	if got, err := GetDecision(s.DB, d.ID); err != nil || got.Question != "which?" || len(got.Options) != 2 {
		t.Fatalf("%+v, %v", got, err)
	}
	if _, err := GetDecision(s.DB, d.ID+1); err != ErrNotFound {
		t.Fatalf("missing decision: %v", err)
	}
}

func TestJudgeRuns(t *testing.T) {
	s := open(t)
	add := func(id, of, class, repo string, at int64) {
		t.Helper()
		if err := InsertLane(s.DB, &Lane{ID: id, Pack: "judge", Title: "t", Task: "x", Repo: repo, WorktreeState: "none",
			State: "done", Delivery: "none", JudgeOf: of, Judge: `{"class":"` + class + `"}`, CreatedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	add("a-j1", "a", "review_done", "/r", 10)
	add("a-j2", "a", "worker_stuck", "/r", 20)
	add("b-j1", "b", "review_done", "/r", 5)
	add("c-j1", "c", "review_done", "/other", 30)
	lane, class, repo, err := JudgeRuns(s.DB, "a", "review_done", "/r", 10)
	if err != nil || lane != 2 || class != 1 || repo != 2 {
		t.Fatalf("lane %d class %d repo %d, %v", lane, class, repo, err)
	}
}

// An ak from before judge_epoch bumps the epoch as below. It may not lead
// while a judge lane, a review with severities, or a judge event is open.
func TestPreJudgeLeaderRefused(t *testing.T) {
	const old = `INSERT INTO leader (id, epoch, pid, pid_start, boot_id, host, acquired_at, kinds_epoch, verify_epoch)
		VALUES (1, 1, 9, 's', 'b', 'h', 1, 1, 1)
		ON CONFLICT(id) DO UPDATE SET epoch = epoch + 1, kinds_epoch = epoch + 1, verify_epoch = epoch + 1,
		pid = excluded.pid`
	refused := func(err error) bool { return err != nil && strings.Contains(err.Error(), "judge lanes") }
	for _, tweak := range []func(*Lane){
		func(l *Lane) { l.Pack, l.Delivery, l.JudgeOf = "judge", "none", "x" },
		func(l *Lane) { l.Pack, l.Delivery, l.Severities = "review", "none", true },
	} {
		s := open(t)
		l := &Lane{ID: "l1", Pack: "dev", Title: "t", Task: "do", Repo: "/r", BaseBranch: "main", Branch: "ak/l1",
			WorktreeState: "none", State: "running", Delivery: "pr"}
		tweak(l)
		if err := InsertLane(s.DB, l); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(old); !refused(err) {
			t.Fatalf("%+v: %v", l, err)
		}
		l.State = "done"
		if err := SaveLane(s.DB, l, 2); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(old); err != nil {
			t.Fatalf("done lane: %v", err)
		}
	}
	for _, typ := range []string{"kernel.decide", "kernel.judged", "timer.judge_deadline"} {
		s := open(t)
		if _, _, err := InsertEvent(s.DB, 1, NewEvent{Source: "kernel", Type: typ, DedupKey: "k",
			Payload: json.RawMessage(`{}`)}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(old); !refused(err) {
			t.Fatalf("%s pending: %v", typ, err)
		}
		if _, err := BumpEpoch(s.DB, Leader{PID: 2}); err != nil {
			t.Fatal(err)
		}
		if ld, _ := CurrentLeader(s.DB); !ld.Judge {
			t.Fatalf("%+v", ld)
		}
	}
}

// An ak from rollout step 2 bumps judge_epoch but not act_epoch. It may not
// lead while a lane waits on a verdict it would never apply.
func TestPreActLeaderRefused(t *testing.T) {
	const old = `INSERT INTO leader (id, epoch, pid, pid_start, boot_id, host, acquired_at, kinds_epoch, verify_epoch,
		judge_epoch) VALUES (1, 1, 9, 's', 'b', 'h', 1, 1, 1, 1)
		ON CONFLICT(id) DO UPDATE SET epoch = epoch + 1, kinds_epoch = epoch + 1, verify_epoch = epoch + 1,
		judge_epoch = epoch + 1, pid = excluded.pid`
	refused := func(err error) bool { return err != nil && strings.Contains(err.Error(), "judge's verdict") }
	s := open(t)
	l := &Lane{ID: "l1", Pack: "dev", Title: "t", Task: "do", Repo: "/r", BaseBranch: "main", Branch: "ak/l1",
		WorktreeState: "present", State: "verifying", Delivery: "pr", VerifyStep: "judge"}
	if err := InsertLane(s.DB, l); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(old); !refused(err) {
		t.Fatalf("held lane: %v", err)
	}
	l.VerifyStep = ""
	if err := SaveLane(s.DB, l, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(old); err != nil {
		t.Fatalf("no held lane: %v", err)
	}
	// The decide event is done, but its judge lane runs and its deadline is armed.
	j := &Lane{ID: "l1-j1", Pack: "judge", Title: "t", Task: "judge", Repo: "/r", WorktreeState: "none",
		State: "running", Delivery: "none", JudgeOf: "l1"}
	if err := InsertLane(s.DB, j); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(old); !refused(err) {
		t.Fatalf("live judge lane: %v", err)
	}
	if err := ArmTimer(s.DB, 1, NewTimer{FireAt: 100, Type: "judge_deadline", LaneID: j.ID,
		DedupKey: "judge_deadline:" + j.ID}); err != nil {
		t.Fatal(err)
	}
	j.State = "closed"
	if err := SaveLane(s.DB, j, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(old); !refused(err) {
		t.Fatalf("armed deadline: %v", err)
	}
	if _, err := s.DB.Exec(`UPDATE timers SET fired_at = 100`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(old); err != nil {
		t.Fatalf("deadline fired, lane closed: %v", err)
	}
	if _, _, err := InsertEvent(s.DB, 1, NewEvent{Source: "kernel", Type: "kernel.decide", DedupKey: "k",
		Payload: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(old); !refused(err) {
		t.Fatalf("decide pending: %v", err)
	}
	if _, err := BumpEpoch(s.DB, Leader{PID: 2}); err != nil {
		t.Fatal(err)
	}
}

// A database that kept an older leader_act gets the current one on open.
func TestOpenReplacesActGuard(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ak.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"DROP TRIGGER leader_act",
		"CREATE TRIGGER leader_act BEFORE INSERT ON leader WHEN 0 BEGIN SELECT 1; END"} {
		if _, err := s.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var sql string
	if err := s.DB.QueryRow(`SELECT sql FROM sqlite_master WHERE name = 'leader_act'`).Scan(&sql); err != nil ||
		!strings.Contains(sql, "judge_deadline") {
		t.Fatalf("leader_act: %q %v", sql, err)
	}
}
