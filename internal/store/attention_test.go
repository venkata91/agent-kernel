package store

import "testing"

func TestAttentionRecordOnce(t *testing.T) {
	s := open(t)
	a, added, err := RecordAttention(s.DB, 1, "question:1", "l1", "question")
	if err != nil || !added {
		t.Fatalf("first record: %d %v %v", a, added, err)
	}
	again, added, err := RecordAttention(s.DB, 2, "question:1", "l1", "question")
	if err != nil || added || again != a {
		t.Fatalf("second record of the same key: %d %v %v", again, added, err)
	}
	b, _, _ := RecordAttention(s.DB, 3, "dead:7:3", "", "dead")
	if max, _ := MaxAttention(s.DB); max != b || b <= a {
		t.Fatalf("max %d, ids %d %d", max, a, b)
	}
	got, err := AttentionBetween(s.DB, a, b)
	if err != nil || len(got) != 1 || got["dead:7:3"] != b {
		t.Fatalf("between %d and %d: %v %v", a, b, got, err)
	}
}

func TestLastMove(t *testing.T) {
	s := open(t)
	Audit(s.DB, AuditRow{At: 1, Actor: "kernel", LaneID: "l1", Action: "launch", Before: "queued", After: "running"})
	Audit(s.DB, AuditRow{At: 2, Actor: "kernel", LaneID: "l1", Action: "nudge", Before: "running", After: "running"})
	rows, _ := AuditLog(s.DB, "l1", 2)
	if id, err := LastMove(s.DB, "l1"); err != nil || id != rows[1].ID {
		t.Fatalf("last move %d %v, want %d", id, err, rows[1].ID)
	}
	if id, _ := LastMove(s.DB, "nope"); id != 0 {
		t.Fatalf("unknown lane: %d", id)
	}
}
