package supervisor

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/hcfake"
	"github.com/venkata91/agent-kernel/internal/session"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// herdrEnv is a supervisor on backend whose Herdr board reaches the fake hc,
// with a listening socket standing in for the user's running core. Viewers
// run sleep in place of their attach. It returns the fake's state dir.
func herdrEnv(t *testing.T, backend string) (*env, string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	sockDir, err := os.MkdirTemp("", "akhc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "core.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	t.Cleanup(func() { hcfake.KillLive(dir) })
	e := newEnv(t, hooked, func(c *Config) {
		c.Backend = backend
		c.Board = &session.Board{Socket: "unused", Private: "unused", Cmd: func(string) string { return "sleep 600" }}
		c.Herdr = &session.Herdr{Bin: self, Socket: sock, Home: "ak-home", Private: "ak-priv",
			Kernel: session.Hc{Bin: "/opt/hc", Session: "ak-k"},
			Env:    []string{"AK_FAKE_HC_DIR=" + dir, "AK_FAKE_HC_STANDIN=exec sleep 600"}}
	})
	return e, dir
}

func (e *env) setHerdr() {
	e.t.Helper()
	e.setBoard("on")
	if err := store.SetMeta(e.sv.S.DB, store.BoardTargetMeta, "herdr"); err != nil {
		e.t.Fatal(err)
	}
}

// viewers lists the fake core's live terminals as name/herdr.tab/ak.run.
func viewers(dir string) string {
	var l []string
	for _, ft := range hcfake.Terms(dir) {
		if ft.State == "live" {
			l = append(l, ft.Name+"/"+ft.Labels["herdr.tab"]+"/"+ft.Labels["ak.run"])
		}
	}
	slices.Sort(l)
	return strings.Join(l, " ")
}

// waitViewers ticks until the fake core shows want.
func (e *env) waitViewers(dir, want string) {
	e.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		e.tick()
		if viewers(dir) == want {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("viewers %q, want %q", viewers(dir), want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A viewer comes with a worker's run, a relaunch replaces it, and it goes
// when the run ends or the board moves to tmux. The tmux board stays out.
func TestHerdrBoardFollowsRuns(t *testing.T) {
	calls := fakeTmux(t)
	e, dir := herdrEnv(t, "tmux")
	e.setHerdr()
	id := e.submit("Add hello.txt")
	e.tick()
	e.want(id, "running")
	r1 := e.launches(1)
	e.waitViewers(dir, fmt.Sprintf("ak-%s/%s-add-hello-txt/ak-%s-1", id, id, id))
	e.waitStatusOf(store.BoardHerdrStatusMeta, "on, 1 live workers in Herdr space agent-kernel")
	for _, ft := range hcfake.Terms(dir) {
		argv := strings.Join(ft.Argv, " ")
		if ft.Labels["ak.view"] != id || ft.Labels["ak.home"] != "ak-home" || ft.Labels["herdr.space"] != "agent-kernel" ||
			argv != fmt.Sprintf("env -u TMUX tmux -L ak-priv attach -r -t =ak-%s-1", id) {
			t.Fatalf("viewer %v %s", ft.Labels, argv)
		}
	}

	e.hook(r1, adapter.HookBusy)
	e.declare(r1, worker.Declaration{Kind: worker.NeedsDecision, Question: "Which file?"})
	e.tick()
	e.send(CmdAnswer, id, Command{Answer: "hello.txt"})
	r2 := e.launches(2)
	e.waitViewers(dir, fmt.Sprintf("ak-%s/%s-add-hello-txt/ak-%s-2", id, id, id))

	e.hook(r2, adapter.HookBusy)
	e.commit(r2, "hello.txt")
	e.declare(r2, worker.Declaration{Kind: worker.Complete, Note: "added hello.txt"})
	e.tick()
	e.want(id, "done")
	e.waitViewers(dir, "")

	id2 := e.submit("Second")
	e.tick()
	e.waitViewers(dir, fmt.Sprintf("ak-%s/%s-second/ak-%s-1", id2, id2, id2))
	// Moving the board to tmux owes removing the viewers.
	if err := store.SetMeta(e.sv.S.DB, store.BoardTargetMeta, "tmux"); err != nil {
		t.Fatal(err)
	}
	e.waitViewers(dir, "")
	e.waitStatusOf(store.BoardHerdrStatusMeta, "off")
	e.want(id2, "running")
	// Only once the board moved to tmux did it make tmux calls.
	b, _ := os.ReadFile(calls)
	if n := strings.Count(string(b), "\n"); n == 0 {
		t.Fatal("no tmux calls after moving the board to tmux")
	}
}

// On the hc backend, viewers watch the kernel's core with hc attach
// --observe, and the tmux board says it shows nothing.
func TestHerdrBoardHcRuns(t *testing.T) {
	e, dir := herdrEnv(t, "hc")
	e.setHerdr()
	id := e.submit("Fix it")
	e.tick()
	e.waitViewers(dir, fmt.Sprintf("ak-%s/%s-fix-it/ak-%s-1", id, id, id))
	want := "env -u HC_TERMINAL_ID -u HC_TERMINAL_SOCKET -u HC_SCOPE -u HC_SOCKET HC_SESSION=ak-k /opt/hc attach " +
		"--observe --history 10000 ak-" + id + "-1"
	if ts := hcfake.Terms(dir); len(ts) != 1 || strings.Join(ts[0].Argv, " ") != want {
		t.Fatalf("viewers %+v", ts)
	}
	if s, _, _ := store.LeaderBoard(e.sv.S.DB, store.BoardStatusMeta); !strings.Contains(s, "workers run on hc here") {
		t.Fatalf("tmux status %q", s)
	}
	for _, c := range mustCalls(t, dir) {
		if c.Env["HC_SESSION"] != "default" {
			t.Fatalf("call %v reached hc session %q", c.Args, c.Env["HC_SESSION"])
		}
	}
}

func mustCalls(t *testing.T, dir string) []hcfake.Call {
	t.Helper()
	calls, err := hcfake.Calls(dir)
	if err != nil {
		t.Fatal(err)
	}
	return calls
}

// A new supervisor reconciles what the last one left: it adds a viewer that
// went, removes one whose run is gone, and leaves terminals that aren't its
// own viewers alone, even ones that look close.
func TestHerdrBoardReconcilesOnStart(t *testing.T) {
	e, dir := herdrEnv(t, "tmux")
	e.setHerdr()
	id := e.submit("Fix it")
	e.tick()
	want := fmt.Sprintf("ak-%s/%s-fix-it/ak-%s-1", id, id, id)
	e.waitViewers(dir, want)

	// The viewers outlive the supervisor. Meanwhile the lane's viewer ends,
	// a stale viewer appears, and so do terminals the board didn't make.
	e.sv.Close()
	sleep := exec.Command("sleep", "600")
	if err := sleep.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sleep.Process.Kill(); sleep.Wait() })
	terms := hcfake.Terms(dir)
	for _, ft := range terms {
		ft.State = "finished"
	}
	view := func(addr, name string, labels map[string]string) *hcfake.Term {
		return &hcfake.Term{Address: addr, Name: name, State: "live", PID: sleep.Process.Pid, Labels: labels}
	}
	terms = append(terms,
		view("t90", "ak-lgone", map[string]string{"herdr.space": "agent-kernel", "herdr.tab": "lgone",
			"ak.home": "ak-home", "ak.view": "lgone", "ak.run": "ak-lgone-1"}),
		view("t91", "mine", map[string]string{"herdr.space": "agent-kernel", "herdr.tab": "mine"}),
		view("t92", "ak-other", map[string]string{"herdr.space": "agent-kernel", "herdr.tab": "other",
			"ak.home": "ak-other", "ak.view": "lgone", "ak.run": "ak-lgone-1"}),
		view("t93", "ak-noview", map[string]string{"herdr.space": "agent-kernel", "herdr.tab": "noview",
			"ak.home": "ak-home"}))
	if err := hcfake.SetTerms(dir, terms); err != nil {
		t.Fatal(err)
	}

	e.open()
	e.waitViewers(dir, want+" ak-noview/noview/ ak-other/other/ak-lgone-1 mine/mine/")
	for _, c := range mustCalls(t, dir) {
		if c.Args[0] == "kill" && c.Args[len(c.Args)-1] != "t90" {
			t.Fatalf("killed %v", c.Args)
		}
	}
	e.want(id, "running")
}

// With the user's hc core down, the board starts none and holds no lane
// up.
func TestHerdrBoardNoCore(t *testing.T) {
	e, dir := herdrEnv(t, "tmux")
	e.cfg.Herdr.Socket = filepath.Join(t.TempDir(), "none.sock")
	e.reopen()
	e.setHerdr()
	id := e.submit("Fix it")
	e.tick()
	e.want(id, "running")
	e.waitStatusOf(store.BoardHerdrStatusMeta, "your hc core isn't running")
	if c := mustCalls(t, dir); len(c) != 0 {
		t.Fatalf("hc called: %v", c)
	}
}
