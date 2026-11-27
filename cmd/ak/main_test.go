package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	if os.Getenv("AK_TEST_MAIN") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// ak runs this test binary as the ak command.
func ak(t *testing.T, env []string, stdin string, args ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(append(os.Environ(), "AK_TEST_MAIN=1"), env...)
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatal(err)
	}
	return out.String(), errb.String(), cmd.ProcessState.ExitCode()
}

func TestCLI(t *testing.T) {
	home := t.TempDir()
	env := []string{"AK_HOME=" + home}

	// Hooks never fail the harness, whatever the token or environment.
	if _, _, code := ak(t, append(env, "AK_TOKEN=nope"), `{"x":1}`, "hook", "claude", "Stop"); code != 0 {
		t.Fatalf("hook with a stale token exited %d", code)
	}
	if _, _, code := ak(t, nil, "", "hook", "claude", "Stop"); code != 0 {
		t.Fatalf("hook without env exited %d", code)
	}

	_, stderr, code := ak(t, append(env, "AK_TOKEN=nope"), "", "worker", "progress", "-note", "x")
	if code != 3 || !strings.Contains(stderr, "stale token") {
		t.Fatalf("worker with a stale token: code %d, stderr %q", code, stderr)
	}

	if _, _, code := ak(t, env, "", "frobnicate"); code != 2 {
		t.Fatalf("unknown command exited %d", code)
	}

	// With no supervisor, submit queues the event and says so.
	out, stderr, code := ak(t, env, "fix the frobnicator\nmore detail", "submit", "-repo", home, "-")
	if code != 0 || !strings.Contains(stderr, "no supervisor is running") {
		t.Fatalf("submit: code %d, stderr %q", code, stderr)
	}
	id := strings.TrimSpace(out)
	if out, _, _ := ak(t, env, "", "events", "-status", "pending"); !strings.Contains(out, "captain.submit") ||
		!strings.Contains(out, id) {
		t.Fatalf("events missing the submit for %s:\n%s", id, out)
	}
}
