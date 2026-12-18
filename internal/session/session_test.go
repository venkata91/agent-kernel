package session

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/proc"
	"github.com/venkata91/agent-kernel/internal/testenv"
)

func TestTmuxIgnoresUserConfig(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	if err := os.WriteFile(filepath.Join(home, ".tmux.conf"),
		[]byte("set-option -g @ak-test-user-config loaded\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tm := Tmux{Socket: fmt.Sprintf("ak-test-config-%d", os.Getpid())}
	testenv.CleanupTmux(t, tm.Socket)
	if _, err := tm.Start(Spec{Name: "ak-config", Argv: []string{"sleep", "600"}}); err != nil {
		t.Fatal(err)
	}
	if got, err := tm.run("show-options", "-gqv", "@ak-test-user-config"); err != nil || got != "" {
		t.Fatalf("test server loaded user config: %q, %v", got, err)
	}
}

func TestTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	tm := Tmux{Socket: fmt.Sprintf("ak-test-%d", os.Getpid()), Settle: 50 * time.Millisecond}
	testenv.CleanupTmux(t, tm.Socket)

	if l, err := tm.List(); err != nil || len(l) != 0 {
		t.Fatalf("list before start: %v %v", l, err)
	}
	dir := filepath.Join(t.TempDir(), "a#{session_name}b")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	script := `pwd; while read -r line; do echo "got:$line"; done`
	pid, err := tm.Start(Spec{Name: "ak-a", Dir: dir, Argv: []string{"sh", "-c", script}})
	if err != nil {
		t.Fatal(err)
	}
	start := proc.StartTime(pid)
	if !proc.Alive(pid, start) {
		t.Fatal("pane process not alive")
	}
	// A session whose name is a prefix of ours must not match it.
	if !tm.Has("ak-a") || tm.Has("ak") {
		t.Fatal("Has is not exact")
	}
	if l, _ := tm.List(); strings.Join(l, ",") != "ak-a" {
		t.Fatalf("list %v", l)
	}
	if err := tm.Send("ak-a", "hello\nworld"); err != nil {
		t.Fatal(err)
	}
	var screen string
	for i := 0; i < 50; i++ {
		screen, _ = tm.Capture("ak-a", 50)
		if strings.Contains(screen, "got:hello - world") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(screen, "got:hello - world") || !strings.Contains(screen, dir) {
		t.Fatalf("screen:\n%s", screen)
	}
	if err := tm.Kill("ak-a"); err != nil {
		t.Fatal(err)
	}
	if tm.Has("ak-a") || !proc.WaitGone(pid, start, 3*time.Second) {
		t.Fatal("session or process survived kill")
	}
	if err := tm.Kill("ak-a"); err != nil {
		t.Fatal("killing a missing session must be a no-op")
	}

	// A session whose process exited keeps its screen until Kill.
	if _, err := tm.Start(Spec{Name: "ak-dead", Argv: []string{"sh", "-c", "echo last words; exit 3"}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50 && !strings.Contains(screen, "last words"); i++ {
		time.Sleep(50 * time.Millisecond)
		screen, _ = tm.Capture("ak-dead", 50)
	}
	if strings.TrimSpace(screen) != "last words" || !tm.Has("ak-dead") {
		t.Fatalf("dead session: has %v, screen %q", tm.Has("ak-dead"), screen)
	}
	if l, _ := tm.List(); strings.Join(l, ",") != "ak-dead" {
		t.Fatalf("list %v", l)
	}
	if err := tm.Kill("ak-dead"); err != nil || tm.Has("ak-dead") {
		t.Fatalf("kill dead session: %v", err)
	}
}
