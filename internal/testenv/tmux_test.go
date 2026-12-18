package testenv

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/proc"
)

func TestTmuxCleanupOnFailure(t *testing.T) {
	if socket := os.Getenv("AK_TEST_TMUX_CLEANUP_SOCKET"); socket != "" {
		CleanupTmux(t, socket)
		if out, err := exec.Command("tmux", "-f", os.DevNull, "-L", socket,
			"new-session", "-d", "-s", "cleanup", "sleep 600").CombinedOutput(); err != nil {
			t.Fatalf("start tmux: %v: %s", err, out)
		}
		out, err := exec.Command("tmux", "-f", os.DevNull, "-L", socket, "display-message", "-p", "#{pid}").Output()
		if err != nil {
			t.Fatal(err)
		}
		var pid int
		if _, err := fmt.Sscanf(string(out), "%d", &pid); err != nil {
			t.Fatal(err)
		}
		fmt.Printf("server-pid=%d start=%s\n", pid, proc.StartTime(pid))
		switch os.Getenv("AK_TEST_TMUX_CLEANUP_MODE") {
		case "fatal":
			t.Fatal("intentional fatal")
		case "panic":
			panic("intentional panic")
		}
		t.Fatal("missing failure mode")
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	for _, mode := range []string{"fatal", "panic"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("TMUX_TMPDIR", t.TempDir())
			socket := fmt.Sprintf("ak-test-cleanup-%d-%s", os.Getpid(), mode)
			CleanupTmux(t, socket) // Failsafe if the child's cleanup regresses.
			cmd := exec.Command(os.Args[0], "-test.run=^TestTmuxCleanupOnFailure$", "-test.count=1")
			cmd.Env = append(os.Environ(), "AK_TEST_TMUX_CLEANUP_SOCKET="+socket, "AK_TEST_TMUX_CLEANUP_MODE="+mode)
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), "intentional "+mode) {
				t.Fatalf("child did not reach %s: %v: %s", mode, err, out)
			}
			var pid int
			var start string
			for _, line := range strings.Split(string(out), "\n") {
				if strings.HasPrefix(line, "server-pid=") {
					if _, err := fmt.Sscanf(line, "server-pid=%d start=%s", &pid, &start); err != nil {
						t.Fatal(err)
					}
				}
			}
			if pid == 0 || start == "" {
				t.Fatalf("child did not report its server: %s", out)
			}
			if !proc.WaitGone(pid, start, 5*time.Second) {
				t.Errorf("tmux pid %d survived %s", pid, mode)
			}
			if out, err := exec.Command("tmux", "-f", os.DevNull, "-N", "-L", socket, "ls").CombinedOutput(); err == nil {
				t.Errorf("tmux %s survived %s: %s", socket, mode, out)
			}
		})
	}
}
