package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/session"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/supervisor"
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

func TestBackends(t *testing.T) {
	t.Setenv("AK_HC_SESSION", "")
	t.Setenv("AK_HC_SOCKET", "")
	tag := homeTag("/h")
	bs := backends("/h")
	if bs["tmux"].(session.Tmux).Socket != tag || bs["hc"].(session.Hc).Session != tag {
		t.Fatalf("%+v", bs)
	}
	t.Setenv("AK_HC_SESSION", "lab")
	t.Setenv("AK_HC_SOCKET", "/tmp/lab.sock")
	if h := backends("/h")["hc"].(session.Hc); h.Session != "lab" || h.Socket != "/tmp/lab.sock" || h.Owner != tag {
		t.Fatalf("%+v", h)
	}
}

// show prints how to attach to a live run on the backend that launched it.
func TestShowAttach(t *testing.T) {
	home := t.TempDir()
	s, err := store.Open(supervisor.DBPath(home))
	if err != nil {
		t.Fatal(err)
	}
	tag := homeTag(home)
	for i, b := range []string{"hc", "tmux", "zellij"} {
		id := fmt.Sprintf("l%d", i)
		if err := store.InsertLane(s.DB, &store.Lane{ID: id, State: "running"}); err != nil {
			t.Fatal(err)
		}
		if err := store.InsertRun(s.DB, &store.Run{LaneID: id, Incarnation: 1, Token: id, Backend: b,
			SessionName: "ak-" + id + "-1", Phase: store.PhaseLive}); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	env := []string{"AK_HOME=" + home, "AK_HC_SESSION=", "AK_HC_SOCKET=", "AK_HC="}
	for id, want := range map[string]string{
		"l0": "attach: env -u HC_TERMINAL_ID -u HC_TERMINAL_SOCKET -u HC_SCOPE -u HC_SOCKET HC_SESSION=" + tag +
			" hc attach ak-l0-1\n",
		"l1": "attach: tmux -L " + tag + " attach -t '=ak-l1-1'\n",
		"l2": "",
	} {
		out, stderr, code := ak(t, env, "", "show", id)
		if code != 0 || (want != "" && !strings.Contains(out, want)) || (want == "" && strings.Contains(out, "attach:")) {
			t.Fatalf("show %s: code %d %s\n%s\nwant %q", id, code, stderr, out, want)
		}
	}
	for b, want := range map[string]string{"hc": `Ctrl-\`, "tmux": "Ctrl-b d", "zellij": ""} {
		if _, got := attach(home, &store.Run{Backend: b, SessionName: "x"}); got != want {
			t.Fatalf("detach keys on %s: %q, want %q", b, got, want)
		}
	}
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
	for _, cmd := range []string{"supervise", "mcp-captain"} {
		if _, stderr, code := ak(t, env, "", cmd, "-session-backend", "screen"); code == 0 ||
			!strings.Contains(stderr, `unknown session backend "screen"`) {
			t.Fatalf("%s with an unknown backend: code %d, stderr %q", cmd, code, stderr)
		}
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
