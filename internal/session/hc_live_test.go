package session

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/proc"
)

// liveHc returns an Hc on a scratch core named by AK_HC_LIVE_SESSION and
// AK_HC_LIVE_SOCKET, or skips. Point them at a throwaway core with its own
// XDG dirs, never at a core you use.
func liveHc(t *testing.T, owner string) Hc {
	t.Helper()
	s, sock := os.Getenv("AK_HC_LIVE_SESSION"), os.Getenv("AK_HC_LIVE_SOCKET")
	if s == "" || sock == "" {
		t.Skip("set AK_HC_LIVE_SESSION and AK_HC_LIVE_SOCKET to run against a scratch hc core")
	}
	bin := os.Getenv("AK_HC")
	if bin == "" {
		bin = "hc"
	}
	return Hc{Bin: bin, Session: s, Socket: sock, Owner: owner}
}

func TestHcLive(t *testing.T) {
	h := liveHc(t, fmt.Sprintf("ak-live-%d", os.Getpid()))
	other := h
	other.Owner = h.Owner + "-other"
	// The same session name under another owner, as a second kernel home
	// sharing the core would have; only the name differs, since hc names are
	// unique among live terminals.
	if _, err := other.Start(Spec{Name: "ak-other-1", Argv: []string{"sleep", "60"}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Kill("ak-other-1") })

	dir := t.TempDir()
	script := filepath.Join(dir, "worker.sh")
	// Ignores the hangup so Kill has to escalate, like a busy harness.
	os.WriteFile(script, []byte("trap '' HUP\nwhile IFS= read -r l; do echo \"got:$l\"; done\n"), 0o755)
	pid, err := h.Start(Spec{Name: "ak-l1-1", Dir: dir, Argv: []string{"bash", script}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Kill("ak-l1-1") })
	start := proc.StartTime(pid)
	if !proc.Alive(pid, start) {
		t.Fatal("terminal pid not alive")
	}
	if !h.Has("ak-l1-1") || h.Has("ak-other-1") || !other.Has("ak-other-1") {
		t.Fatal("Has crosses owners")
	}
	if l, err := h.List(); err != nil || strings.Join(l, ",") != "ak-l1-1" {
		t.Fatalf("list %v %v", l, err)
	}
	if err := h.Send("ak-l1-1", "hello\nworld"); err != nil {
		t.Fatal(err)
	}
	var screen string
	for i := 0; i < 50 && !strings.Contains(screen, "got:hello - world"); i++ {
		time.Sleep(100 * time.Millisecond)
		screen, _ = h.Capture("ak-l1-1", 20)
	}
	if !strings.Contains(screen, "got:hello - world") {
		t.Fatalf("screen %q", screen)
	}
	if err := h.Keys("ak-l1-1", "C-u"); err != nil {
		t.Fatal(err)
	}
	if err := h.Send("ak-other-1", "x"); err == nil {
		t.Fatal("sent to another owner's terminal")
	}
	if err := h.Kill("ak-l1-1"); err != nil {
		t.Fatal(err)
	}
	if h.Has("ak-l1-1") || !proc.WaitGone(pid, start, 5*time.Second) {
		t.Fatal("terminal or process survived kill")
	}
	if !other.Has("ak-other-1") {
		t.Fatal("kill reached another owner's terminal")
	}
	// A finished name can be reused, as a relaunch does.
	if _, err := h.Start(Spec{Name: "ak-l1-1", Argv: []string{"sleep", "60"}}); err != nil {
		t.Fatal(err)
	}
	if err := h.Kill("ak-l1-1"); err != nil {
		t.Fatal(err)
	}
	if err := other.Kill("ak-other-1"); err != nil || other.Has("ak-other-1") {
		t.Fatalf("kill other: %v", err)
	}
}
