package captain

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/store"
)

func TestAwayMandateRecord(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "ak.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := int64(100)
	c := &Service{S: s, Home: t.TempDir(), Clock: func() int64 { return now }}
	words := "  Retry flaky tests once.\nRedrive after gh recovers.  \n"
	if _, err := c.SetMode("away", words, AwayOptions{ExpectedReturn: "2026-12-19T10:00:00Z", Session: "session-one"}); err != nil {
		t.Fatal(err)
	}
	p, err := store.GetPresence(s.DB)
	if err != nil || p.Instructions != words || p.Since != 100 || p.Session != "session-one" ||
		p.ExpectedReturn != "2026-12-19T10:00:00Z" {
		t.Fatalf("record: %+v, %v", p, err)
	}
	now = 110
	if _, err := c.SetMode("away", "Use hi.", AwayOptions{Session: "session-two"}); err != nil {
		t.Fatal(err)
	}
	b, err := c.CatchUp("", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Mandates) != 2 || b.Mandates[0].Words != words || b.Mandates[1].Words != "Use hi." ||
		b.Mandates[0].Session != "session-one" || b.Mandates[1].Session != "session-two" {
		t.Fatalf("mandates: %+v", b.Mandates)
	}
	out, err := c.SetMode("present", "")
	if err != nil || !strings.Contains(out, "mandate words") || !strings.Contains(out, "Retry flaky tests once.") ||
		!strings.Contains(out, "Use hi.") {
		t.Fatalf("return: %s, %v", out, err)
	}
	b, err = c.CatchUp("", true)
	if err != nil || len(b.Mandates) != 2 {
		t.Fatalf("archived catch-up: %+v, %v", b, err)
	}
}
