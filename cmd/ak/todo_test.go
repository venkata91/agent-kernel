package main

import (
	"strings"
	"testing"
)

func TestTodoCLI(t *testing.T) {
	env := []string{"AK_HOME=" + t.TempDir(), "AK_TOKEN="}
	run := func(want string, args ...string) {
		t.Helper()
		out, stderr, code := ak(t, env, "", append([]string{"todo"}, args...)...)
		if code != 0 || !strings.Contains(out, want) {
			t.Fatalf("todo %v: code %d, want %q\n%s%s", args, code, want, out, stderr)
		}
	}
	run("usage: ak todo", "-h")
	run("no open captain todos", "ls")
	run("saved todo #1", "add", "-blocker", "after release", "Follow", "up")
	run("#1 (waiting", "ls")
	run("done todo #1", "done", "1")
	run("done todo #1", "done", "1")
	run("no open captain todos", "ls")
	run("#1 (done", "ls", "-all")
	run("saved todo #2", "add", "--", "-literal")
	for _, args := range [][]string{{}, {"add"}, {"add", "text", "-repo", "x"}, {"ls", "extra"}, {"done", "bad"}, {"done", "99"}, {"bad"}, {"ls", "-blocker", "x"}} {
		if out, stderr, code := ak(t, env, "", append([]string{"todo"}, args...)...); code == 0 {
			t.Fatalf("accepted %v: %s%s", args, out, stderr)
		}
	}
	env = append(env, "AK_TOKEN=worker-token")
	if _, stderr, code := ak(t, env, "", "todo", "add", "unsafe"); code == 0 || !strings.Contains(stderr, "worker cannot") {
		t.Fatalf("worker mutation: %d %s", code, stderr)
	}
}
