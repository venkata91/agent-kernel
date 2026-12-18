package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/bearings"
	"github.com/venkata91/agent-kernel/internal/store"
)

func TestBearingsCLI(t *testing.T) {
	h := t.TempDir()
	s, err := store.Open(filepath.Join(h, "ak.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := store.InsertLane(s.DB, &store.Lane{ID: "ltest", Repo: "/repo/app", Title: "Queued task",
		State: "queued"}); err != nil {
		t.Fatal(err)
	}
	env := []string{"AK_HOME=" + h}
	out, stderr, code := ak(t, env, "", "bearings", "-json", "-repo", "/repo/app", "-since", "2h")
	var b bearings.Report
	if code != 0 || json.Unmarshal([]byte(out), &b) != nil || len(b.Underway) != 1 || b.Now-b.Since != 7200 {
		t.Fatalf("bearings JSON: %d %s %s", code, out, stderr)
	}
	out, stderr, code = ak(t, env, "", "bearings")
	if code != 0 {
		t.Fatalf("bearings text: %d %s", code, stderr)
	}
	last := -1
	for _, section := range []string{"Your call:", "Recently landed:", "Underway:", "Next:"} {
		at := strings.Index(out, section)
		if at <= last {
			t.Fatalf("missing or reordered %s:\n%s", section, out)
		}
		last = at
	}
	if !strings.Contains(out, "ltest") || !strings.Contains(out, "waiting for a worker slot") {
		t.Fatalf("missing queued work: %s", out)
	}
	for _, args := range [][]string{{"bearings", "-since", "invalid"}, {"bearings", "extra"}} {
		_, stderr, code := ak(t, env, "", args...)
		if code == 0 || stderr == "" {
			t.Fatalf("%v: exit %d %s", args, code, stderr)
		}
	}
}
