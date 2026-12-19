package main

import (
	"context"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/adapter/stub"
	"github.com/venkata91/agent-kernel/internal/captain"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/supervisor"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// TestDeadDelivery runs a supervisor over the stub adapter that opens PRs
// through demo/fake-gh. While fake-gh cannot write its PR dir the delivery
// event goes dead; status, show and attention say so and how to redrive it,
// and `ak redrive` delivers the lane once fake-gh works again.
func TestDeadDelivery(t *testing.T) {
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	for k, v := range map[string]string{"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "ak test", "GIT_COMMITTER_NAME": "ak test",
		"GIT_AUTHOR_EMAIL": "ak@example.invalid", "GIT_COMMITTER_EMAIL": "ak@example.invalid"} {
		t.Setenv(k, v)
	}
	run := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	origin, repo, home := filepath.Join(tmp, "origin.git"), filepath.Join(tmp, "repo"), filepath.Join(tmp, "home")
	run("init", "-q", "--bare", "-b", "main", origin)
	run("clone", "-q", origin, repo)
	os.WriteFile(filepath.Join(repo, "README"), []byte("hi\n"), 0o644)
	run("-C", repo, "add", ".")
	run("-C", repo, "commit", "-qm", "init")
	run("-C", repo, "push", "-q", "origin", "HEAD:main")
	run("-C", repo, "remote", "set-head", "origin", "main")

	// A file where fake-gh wants its directory fails every gh call, even as root.
	blocker := filepath.Join(tmp, "not-a-dir")
	os.WriteFile(blocker, nil, 0o644)
	t.Setenv("FAKE_GH_DIR", filepath.Join(blocker, "gh"))
	fakeGH, _ := filepath.Abs("../../demo/fake-gh")

	ad := &stub.Adapter{Capability: adapter.Caps{HookLiveness: true, CanResume: true}}
	sv, err := supervisor.Open(supervisor.Config{Home: home, AKBin: "/bin/false", Adapter: ad,
		Forge: devlane.GH{Bin: fakeGH}, Log: log.New(io.Discard, "", 0), Backend: "stub",
		ExitTimeout: 3 * time.Second, MaxAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	ad.Behave = func(r *stub.Run) {
		os.WriteFile(filepath.Join(r.Spec.Worktree, "hello.txt"), []byte("hi\n"), 0o644)
		exec.Command("git", "-C", r.Spec.Worktree, "add", ".").Run()
		exec.Command("git", "-C", r.Spec.Worktree, "commit", "-qm", "add hello.txt").Run()
		title, body := "Add the greeting", "Add hello.txt with the greeting."
		if _, err := worker.Declare(sv.S, time.Now().Unix(), r.Spec.Token,
			worker.Declaration{Kind: worker.Complete, Note: "added", PRTitle: &title, PRBody: &body}); err != nil {
			t.Errorf("complete: %v", err)
		}
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { sv.Run(ctx, 50*time.Millisecond); close(done) }()
	t.Cleanup(func() {
		stop()
		<-done
		sv.Close()
	})

	env := []string{"AK_HOME=" + home}
	out, stderr, code := ak(t, env, "", "submit", "-repo", repo, "add hello.txt")
	if code != 0 {
		t.Fatalf("submit: code %d %s", code, stderr)
	}
	id := strings.Fields(out)[0]
	var dead []store.Event
	for deadline := time.Now().Add(15 * time.Second); len(dead) == 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the delivery never went dead")
		}
		dead, _ = store.ListEvents(sv.S.DB, "dead", id, 1)
	}
	ev := dead[0].ID
	if dead[0].Type != "kernel.deliver" || !strings.Contains(dead[0].LastError, "Not a directory") {
		t.Fatalf("dead %+v", dead[0])
	}
	evs := " " + itoa(ev)
	lead := "event" + evs + " kernel.deliver went dead after 1 attempts"
	head := lead + ": "

	has := func(what, got string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(got, w) {
				t.Fatalf("%s missing %q:\n%s", what, w, got)
			}
		}
	}
	out, _, _ = ak(t, env, "", "status")
	has("status", out, id, "verifying", "event"+evs+" dead, ak redrive"+evs)
	out, _, _ = ak(t, env, "", "show", id)
	has("show", out, "dead      "+head, "then ak redrive"+evs, "event_dead", "went dead after 1 attempts")
	out, _, _ = ak(t, env, "", "attention")
	has("attention", out, lead+", tool output, quoted below", "lane "+id+"  verifying  \"add hello.txt\"", "then ak redrive"+evs, "-wait -since")
	if strings.Contains(out, "redrive_event") {
		t.Fatalf("attention names an MCP tool:\n%s", out)
	}
	if strings.Contains(out, "need nothing from you") || strings.Contains(out, "opening the PR") {
		t.Fatalf("attention counts the dead lane as busy:\n%s", out)
	}
	svc := &captain.Service{S: sv.S, Home: home}
	out, _ = svc.Lanes(false)
	has("list_lanes", out, "next: "+lead+"; needs_attention quotes its error.", "Fix the cause, then redrive_event"+evs+".")
	out, _ = svc.Show(id)
	has("show_lane", out, "next: "+lead+"; needs_attention quotes its error.", "event_dead")

	os.Setenv("FAKE_GH_DIR", filepath.Join(tmp, "gh"))
	if out, stderr, code := ak(t, env, "", "redrive", itoa(ev)); code != 0 {
		t.Fatalf("redrive: code %d\n%s%s", code, out, stderr)
	}
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		l, _ := store.GetLane(sv.S.DB, id)
		if l.State == "following" && l.PRURL != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not delivered after redrive: %+v", l)
		}
	}
	out, _, _ = ak(t, env, "", "status")
	if strings.Contains(out, "redrive") {
		t.Fatalf("status still names the redriven event:\n%s", out)
	}
	out, _, _ = ak(t, env, "", "show", id)
	has("show after redrive", out, "event_redrive", "requeued")
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
