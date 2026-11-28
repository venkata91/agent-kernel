package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/session"
	"github.com/venkata91/agent-kernel/internal/supervisor"
)

func TestEndToEndTmux(t *testing.T) {
	needTmux(t)
	endToEnd(t, nil, func(home string) string { return "(tmux -L " + homeTag(home) + ")" }, func(home string) string {
		out, _ := exec.Command("tmux", "-L", homeTag(home), "list-sessions").CombinedOutput()
		if strings.Contains(string(out), "no server") {
			return ""
		}
		return string(out)
	}, func(home string) { exec.Command("tmux", "-L", homeTag(home), "kill-server").Run() })
}

// TestEndToEndHc runs on a scratch hc core named by AK_HC_LIVE_SESSION and
// AK_HC_LIVE_SOCKET; see TestHcLive in internal/session.
func TestEndToEndHc(t *testing.T) {
	s, sock := os.Getenv("AK_HC_LIVE_SESSION"), os.Getenv("AK_HC_LIVE_SOCKET")
	if testing.Short() || s == "" || sock == "" {
		t.Skip("set AK_HC_LIVE_SESSION and AK_HC_LIVE_SOCKET to run against a scratch hc core")
	}
	hcOf := func(home string) session.Hc {
		return session.Hc{Bin: envOr("AK_HC", "hc"), Session: s, Socket: sock, Owner: homeTag(home)}
	}
	endToEnd(t, []string{"AK_SESSION_BACKEND=hc", "AK_HC_SESSION=" + s, "AK_HC_SOCKET=" + sock},
		func(string) string { return "(hc session " + s + ")" }, func(home string) string {
			l, err := hcOf(home).List()
			if err != nil {
				return err.Error()
			}
			return strings.Join(l, " ")
		}, func(home string) {
			h := hcOf(home)
			l, _ := h.List()
			for _, name := range l {
				h.Kill(name)
			}
		})
}

// endToEnd drives the real binary and Claude Code adapter on a session
// backend, with demo/fake-claude in place of the model and demo/fake-gh in
// place of GitHub. banner is how the supervisor names its backend; sessions
// lists the kernel's live sessions; cleanup ends them.
func endToEnd(t *testing.T, extraEnv []string, banner, sessions func(home string) string, cleanup func(home string)) {
	d := newDemo(t, extraEnv...)
	bin, home, env, run, repo, origin := d.bin, d.home, d.env, d.run, d.repo, d.origin

	var svLog syncBuf
	var sv *exec.Cmd
	startSV := func() {
		sv = exec.Command(bin, "supervise", "-interval", "200ms")
		sv.Env, sv.Stdout, sv.Stderr = env, &svLog, &svLog
		if err := sv.Start(); err != nil {
			t.Fatal(err)
		}
		// Wait until it holds the lock, or a submit would find no supervisor.
		deadline := time.Now().Add(10 * time.Second)
		for !strings.Contains(svLog.String(), "supervising") {
			if time.Now().After(deadline) {
				t.Fatalf("supervisor did not start:\n%s", svLog.String())
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	stopSV := func() {
		sv.Process.Signal(syscall.SIGTERM)
		sv.Wait()
	}
	t.Cleanup(func() {
		if sv.ProcessState == nil {
			stopSV()
		}
		cleanup(home)
		if t.Failed() {
			t.Logf("supervisor log:\n%s", svLog.String())
		}
	})
	startSV()
	if !strings.Contains(svLog.String(), banner(home)) {
		t.Fatalf("supervisor is not on the expected backend %s:\n%s", banner(home), svLog.String())
	}

	lane := func() supervisor.LaneView {
		t.Helper()
		var vs []supervisor.LaneView
		if err := json.Unmarshal([]byte(run(bin, "status", "-json")), &vs); err != nil || len(vs) != 1 {
			t.Fatalf("status: %v (%d lanes)", err, len(vs))
		}
		return vs[0]
	}
	waitFor := func(state string) supervisor.LaneView {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			v := lane()
			got := v.State
			if v.ParkedReason != "" {
				got += "/" + v.ParkedReason
			}
			if got == state {
				return v
			}
			if time.Now().After(deadline) {
				t.Fatalf("lane is %s, want %s\n%s", got, state, run(bin, "show", v.ID))
			}
			time.Sleep(200 * time.Millisecond)
		}
	}

	out := run(bin, "submit", "-repo", repo, "ASK FIRST: add a greeting file")
	id := strings.Fields(out)[0]
	if !strings.Contains(out, "queued lane "+id) {
		t.Fatalf("submit printed %q", out)
	}
	v := waitFor("parked/decision")
	if len(v.Questions) != 1 || v.Questions[0].Question != "Which greeting?" {
		t.Fatalf("questions: %+v", v.Questions)
	}

	// A restarted supervisor picks the lane up where it was.
	stopSV()
	startSV()
	if out := run(bin, "answer", id, "hi"); !strings.Contains(out, "answered") {
		t.Fatalf("answer printed %q", out)
	}
	v = waitFor("done")
	if v.PRURL != "https://example.invalid/pull/1" {
		t.Fatalf("PR %q", v.PRURL)
	}
	if got := run("git", "-C", origin, "show", "ak/"+id+":GREETING.txt"); got != "hi from lane "+id+"\n" {
		t.Fatalf("pushed GREETING.txt is %q", got)
	}
	// The kernel stopped each session when its worker reported.
	if left := sessions(home); left != "" {
		t.Fatalf("sessions left: %s", left)
	}

	if out := run(bin, "cleanup", id); !strings.Contains(out, "worktree removed") {
		t.Fatalf("cleanup printed %q", out)
	}
	if _, err := os.Stat(v.Worktree); !os.IsNotExist(err) {
		t.Fatalf("worktree %s still there: %v", v.Worktree, err)
	}
	if v := lane(); v.State != "closed" {
		t.Fatalf("after cleanup lane is %s", v.State)
	}
}

// demo is a built ak binary, a kernel home, and a scratch repo with a local
// bare origin, wired to demo/fake-claude and demo/fake-gh.
type demo struct {
	tmp, bin, home, repo, origin string
	env                          []string
	run                          func(name string, args ...string) string
}

func needTmux(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
}

func newDemo(t *testing.T, extraEnv ...string) *demo {
	t.Helper()
	if testing.Short() {
		t.Skip("builds the binary and runs it")
	}
	tmp := t.TempDir()
	d := &demo{tmp: tmp, bin: filepath.Join(tmp, "ak"), home: filepath.Join(tmp, "home"),
		repo: filepath.Join(tmp, "repo"), origin: filepath.Join(tmp, "origin.git")}
	build := exec.Command("go", "build", "-o", d.bin, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	fakes, _ := filepath.Abs("../../demo")
	d.env = append(noLoginEnv(os.Environ()), "AK_HOME="+d.home, "AK_CLAUDE="+fakes+"/fake-claude", "AK_GH="+fakes+"/fake-gh",
		"FAKE_GH_DIR="+filepath.Join(tmp, "gh"), "CLAUDE_CONFIG_DIR="+tmp,
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=ak test", "GIT_COMMITTER_NAME=ak test",
		"GIT_AUTHOR_EMAIL=ak@example.invalid", "GIT_COMMITTER_EMAIL=ak@example.invalid")
	d.env = append(d.env, extraEnv...)
	d.run = func(name string, args ...string) string {
		t.Helper()
		c := exec.Command(name, args...)
		c.Env = d.env
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	d.run("git", "init", "-q", "--bare", "-b", "main", d.origin)
	d.run("git", "init", "-q", "-b", "main", d.repo)
	os.WriteFile(filepath.Join(d.repo, "README"), []byte("demo\n"), 0o644)
	d.run("git", "-C", d.repo, "add", "README")
	d.run("git", "-C", d.repo, "commit", "-qm", "init")
	d.run("git", "-C", d.repo, "remote", "add", "origin", d.origin)
	d.run("git", "-C", d.repo, "push", "-q", "-u", "origin", "main")
	d.run("git", "-C", d.repo, "remote", "set-head", "origin", "main")
	return d
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// TestLoginFailureTmux runs the real binary with a harness the API rejects,
// then with one that has no login: the first run fails at its StopFailure hook
// and the second never launches. Both say why in status and show.
func TestLoginFailureTmux(t *testing.T) {
	needTmux(t)
	for _, c := range []struct{ mode, reason string }{
		{"rejected", "worker not logged in: Invalid API key · Fix external API key"},
		{"none", "worker not logged in: claude reports no login (login variables set: "},
	} {
		t.Run(c.mode, func(t *testing.T) {
			// FAKE_CLAUDE_LOGIN reaches the worker only through AK_PASS_ENV.
			d := newDemo(t, "FAKE_CLAUDE_LOGIN="+c.mode, "AK_PASS_ENV=FAKE_CLAUDE_LOGIN")
			var svLog syncBuf
			sv := exec.Command(d.bin, "supervise", "-interval", "200ms")
			sv.Env, sv.Stdout, sv.Stderr = noLoginEnv(d.env), &svLog, &svLog
			if err := sv.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				sv.Process.Signal(syscall.SIGTERM)
				sv.Wait()
				exec.Command("tmux", "-L", homeTag(d.home), "kill-server").Run()
				if t.Failed() {
					t.Logf("supervisor log:\n%s", svLog.String())
				}
			})
			for deadline := time.Now().Add(10 * time.Second); !strings.Contains(svLog.String(), "supervising"); {
				if time.Now().After(deadline) {
					t.Fatal("supervisor did not start")
				}
				time.Sleep(50 * time.Millisecond)
			}
			if !regexp.MustCompile(`workers get .*FAKE_CLAUDE_LOGIN.* from this environment`).MatchString(svLog.String()) {
				t.Fatalf("names not logged:\n%s", svLog.String())
			}
			id := strings.Fields(d.run(d.bin, "submit", "-repo", d.repo, "add a file"))[0]
			start := time.Now()
			var v supervisor.LaneView
			for {
				var vs []supervisor.LaneView
				json.Unmarshal([]byte(d.run(d.bin, "status", "-json")), &vs)
				if v = vs[0]; v.State == "failed" {
					break
				}
				if time.Since(start) > 20*time.Second {
					t.Fatalf("lane is %s\n%s", v.State, d.run(d.bin, "show", id))
				}
				time.Sleep(100 * time.Millisecond)
			}
			if !strings.HasPrefix(v.OutcomeReason, c.reason) {
				t.Fatalf("reason %q", v.OutcomeReason)
			}
			if !strings.Contains(d.run(d.bin, "status"), "worker not logged in") ||
				!strings.Contains(d.run(d.bin, "show", id), c.reason) {
				t.Fatalf("status/show lack the reason:\n%s\n%s", d.run(d.bin, "status"), d.run(d.bin, "show", id))
			}
			if out, err := exec.Command("tmux", "-L", homeTag(d.home), "list-sessions", "-F", "#S").Output(); err == nil && len(out) > 0 {
				t.Fatalf("sessions left: %s", out)
			}
			if strings.Contains(svLog.String(), "nudge") {
				t.Fatal("nudged a worker that cannot log in")
			}
		})
	}
}

// noLoginEnv drops the caller's real login so a test never uses it.
func noLoginEnv(env []string) []string {
	var out []string
	for _, kv := range env {
		if !strings.HasPrefix(kv, "ANTHROPIC_") && !strings.HasPrefix(kv, "CLAUDE_CODE_") && !strings.HasPrefix(kv, "AWS_") {
			out = append(out, kv)
		}
	}
	return out
}
