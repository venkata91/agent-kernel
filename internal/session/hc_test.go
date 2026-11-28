package session

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/proc"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// fakeHc returns an Hc wired to the fake, with a listening socket standing in
// for a running core, and the fake's state dir.
func fakeHc(t *testing.T) (Hc, string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	// A short path: unix socket paths are capped near 100 bytes.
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
	h := Hc{Bin: self, Session: "ak-test", Socket: sock, Owner: "ak-test", Env: []string{"AK_FAKE_HC_DIR=" + dir}}
	t.Cleanup(func() {
		for _, ft := range fakeTerms(t, dir) {
			if ft.State == "live" {
				proc.Signal(ft.PID, proc.StartTime(ft.PID), 9)
			}
		}
	})
	return h, dir
}

func fakeCalls(t *testing.T, dir string) []fakeCall {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, "calls.jsonl"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var calls []fakeCall
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var c fakeCall
		if err := json.Unmarshal(sc.Bytes(), &c); err != nil {
			t.Fatal(err)
		}
		calls = append(calls, c)
	}
	return calls
}

func fakeTerms(t *testing.T, dir string) []*fakeTerm {
	t.Helper()
	var st fakeState
	if b, err := os.ReadFile(filepath.Join(dir, "state.json")); err == nil {
		json.Unmarshal(b, &st)
	}
	return st.Terms
}

// seedForeign adds terminals the kernel did not start: the user's own, and
// one from another kernel home.
func seedForeign(t *testing.T, dir string) []*fakeTerm {
	t.Helper()
	var st fakeState
	for i, labels := range []map[string]string{{}, {"ak.home": "ak-other", "ak.session": "ak-l1-1"}} {
		c := exec.Command("sleep", "60")
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Process.Kill(); c.Wait() })
		name := []string{"captain", "other-l1-1"}[i]
		st.Terms = append(st.Terms, &fakeTerm{Address: "t9" + name, Name: name, State: "live", PID: c.Process.Pid,
			Labels: labels})
	}
	b, _ := json.Marshal(st)
	os.WriteFile(filepath.Join(dir, "state.json"), b, 0o600)
	return st.Terms
}

func TestHcFake(t *testing.T) {
	h, dir := fakeHc(t)
	foreign := seedForeign(t, dir)
	// A caller inside the user's own hc terminal inherits these; none may
	// reach hc.
	t.Setenv("HC_SESSION", "default")
	t.Setenv("HC_SOCKET", "/nonexistent/default.sock")
	t.Setenv("HC_TERMINAL_ID", "t34")
	t.Setenv("HC_TERMINAL_SOCKET", "/nonexistent/default.sock")
	t.Setenv("HC_SCOPE", "x")

	if l, err := h.List(); err != nil || len(l) != 0 {
		t.Fatalf("list before start: %v %v", l, err)
	}
	wt := t.TempDir()
	pid, err := h.Start(Spec{Name: "ak-l1-1", Dir: wt, Argv: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}
	start := proc.StartTime(pid)
	if !proc.Alive(pid, start) {
		t.Fatal("terminal process not alive")
	}
	if _, err := h.Start(Spec{Name: "ak-l1-1", Argv: []string{"true"}}); err == nil {
		t.Fatal("a second live terminal with the same name must be refused")
	}
	if _, err := h.Start(Spec{Name: "Ak_Bad", Argv: []string{"true"}}); err == nil {
		t.Fatal("an invalid hc name must be refused")
	}
	if !h.Has("ak-l1-1") || h.Has("ak-l1") || h.Has("captain") {
		t.Fatal("Has must match only this kernel's exact session")
	}
	if l, _ := h.List(); strings.Join(l, ",") != "ak-l1-1" {
		t.Fatalf("list %v", l)
	}
	if err := h.Send("ak-l1-1", "hello\nworld  --flag"); err != nil {
		t.Fatal(err)
	}
	if err := h.Keys("ak-l1-1", "Escape"); err != nil {
		t.Fatal(err)
	}
	if screen, err := h.Capture("ak-l1-1", 50); err != nil || screen != "hello - world --flag\n<esc>" {
		t.Fatalf("capture %q %v", screen, err)
	}
	if err := h.Send("captain", "rm -rf ~"); err == nil {
		t.Fatal("send to a terminal the kernel did not start must fail")
	}
	for _, name := range []string{"captain", "ak-missing"} {
		if err := h.Kill(name); err != nil {
			t.Fatalf("kill %s: %v", name, err)
		}
	}
	if err := h.Kill("ak-l1-1"); err != nil {
		t.Fatal(err)
	}
	if h.Has("ak-l1-1") || !proc.WaitGone(pid, start, 3*time.Second) {
		t.Fatal("terminal or process survived kill")
	}

	terms := fakeTerms(t, dir)
	if len(terms) != 2 {
		t.Fatalf("kill must remove only its own terminal, left %d", len(terms))
	}
	for i, ft := range terms {
		if ft.Address != foreign[i].Address || ft.State != "live" {
			t.Fatalf("foreign terminal touched: %+v", ft)
		}
	}
	var started *fakeCall
	for _, c := range fakeCalls(t, dir) {
		if c.Env["HC_SESSION"] != "ak-test" || c.Env["HC_SOCKET"] != h.Socket || c.Env["HC_TERMINAL_ID"] != "" ||
			c.Env["HC_TERMINAL_SOCKET"] != "" || c.Env["HC_SCOPE"] != "" {
			t.Fatalf("call %v ran with hc env %v", c.Args, c.Env)
		}
		if a := strings.Join(c.Args, " "); (c.Args[0] == "kill" || c.Args[0] == "send" || c.Args[0] == "rm") &&
			strings.Contains(a, "t9") {
			t.Fatalf("acted on a foreign terminal: %s", a)
		}
		if c.Args[0] == "run" && started == nil {
			started = &c
		}
	}
	want := "run --bg --json --no-parent --outlive-parent --no-notify --name ak-l1-1 --label ak.home=ak-test " +
		"--label ak.session=ak-l1-1 --label herdr.space=ak-test --label herdr.tab=ak-l1-1 --cwd " + wt + " -- sleep 60"
	if started == nil || strings.Join(started.Args, " ") != want {
		t.Fatalf("run args:\n%v\nwant\n%s", started, want)
	}
}

// The steer doorbell reaches an hc worker as one send of one line, unchanged.
func TestHcDoorbell(t *testing.T) {
	h, dir := fakeHc(t)
	if _, err := h.Start(Spec{Name: "ak-l1-1", Dir: t.TempDir(), Argv: []string{"sleep", "60"}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Kill("ak-l1-1") })
	if err := h.Send("ak-l1-1", worker.Doorbell); err != nil {
		t.Fatal(err)
	}
	if screen, err := h.Capture("ak-l1-1", 50); err != nil || screen != worker.Doorbell {
		t.Fatalf("capture %q %v", screen, err)
	}
	var sends []string
	for _, c := range fakeCalls(t, dir) {
		if c.Args[0] == "send" {
			sends = append(sends, c.Args[len(c.Args)-1])
		}
	}
	if len(sends) != 1 || sends[0] != worker.Doorbell {
		t.Fatalf("sends %q", sends)
	}
}

func TestHcCoreDown(t *testing.T) {
	h, dir := fakeHc(t)
	h.Socket = filepath.Join(t.TempDir(), "none.sock")
	if l, err := h.List(); err != nil || l != nil {
		t.Fatalf("list %v %v", l, err)
	}
	if h.Has("ak-l1-1") || h.Kill("ak-l1-1") != nil {
		t.Fatal("a down core has no sessions")
	}
	if c := fakeCalls(t, dir); len(c) != 0 {
		t.Fatalf("hc was called with the core down, which would start one: %v", c)
	}
}

func TestHcRefusesDefault(t *testing.T) {
	h0, dir := fakeHc(t)
	for _, s := range []string{"", "default", "-x", "a b"} {
		h := h0
		h.Session = s
		if _, err := h.Start(Spec{Name: "ak-l1-1", Argv: []string{"true"}}); err == nil {
			t.Fatalf("session %q accepted", s)
		}
		if _, err := h.List(); err == nil {
			t.Fatalf("session %q accepted by list", s)
		}
		if err := h.Kill("ak-l1-1"); err == nil {
			t.Fatalf("session %q accepted by kill", s)
		}
	}
	if c := fakeCalls(t, dir); len(c) != 0 {
		t.Fatalf("hc called: %v", c)
	}
}

func TestHcSocketPath(t *testing.T) {
	h := Hc{Session: "ak-1"}
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("XDG_STATE_HOME", "/s")
	if p := h.SocketPath(); p != "/s/herdr-core/ak-1/ak-1.sock" {
		t.Fatal(p)
	}
	t.Setenv("XDG_RUNTIME_DIR", "/run/u")
	if p := h.SocketPath(); p != "/run/u/herdr-core/ak-1.sock" {
		t.Fatal(p)
	}
	h.Env = []string{"XDG_RUNTIME_DIR=/lab"}
	if p := h.SocketPath(); p != "/lab/herdr-core/ak-1.sock" {
		t.Fatal(p)
	}
	h.Socket = "/pin.sock"
	if p := h.SocketPath(); p != "/pin.sock" {
		t.Fatal(p)
	}
}

func TestAttach(t *testing.T) {
	if a := (Tmux{Socket: "ak-1"}).Attach("ak-l1-1"); a != "tmux -L ak-1 attach -t '=ak-l1-1'" {
		t.Fatal(a)
	}
	want := "env -u HC_TERMINAL_ID -u HC_TERMINAL_SOCKET -u HC_SCOPE -u HC_SOCKET HC_SESSION=ak-1 hc attach ak-l1-1"
	if a := (Hc{Session: "ak-1"}).Attach("ak-l1-1"); a != want {
		t.Fatal(a)
	}
}
