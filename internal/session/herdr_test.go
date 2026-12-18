package session

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/hcfake"
)

// fakeHerdr is a Herdr board on the fake hc, whose socket stands in for the
// user's running core. Viewers run sleep in place of their attach.
// The kernel's core gets a listening socket of its own.
func fakeHerdr(t *testing.T) (Herdr, string) {
	t.Helper()
	h, dir := fakeHc(t)
	return Herdr{Bin: h.Bin, Socket: h.Socket, Env: append(h.Env, "AK_FAKE_HC_STANDIN=exec sleep 600"),
		Home: "ak-home", Private: "ak-priv", Kernel: Hc{Bin: "/opt/hc", Session: "ak-k", Socket: listenSock(t)},
		Settle: 200 * time.Millisecond}, dir
}

// listenSock is a socket a fake core listens on.
func listenSock(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "akhc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "core.sock")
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
	return sock
}

// viewersIn lists the fake's live terminals as name/herdr.tab/ak.run.
func viewersIn(t *testing.T, dir string) string {
	t.Helper()
	var l []string
	for _, ft := range fakeTerms(t, dir) {
		if ft.State == "live" {
			l = append(l, ft.Name+"/"+ft.Labels["herdr.tab"]+"/"+ft.Labels["ak.run"])
		}
	}
	slices.Sort(l)
	return strings.Join(l, " ")
}

func TestHerdrBoard(t *testing.T) {
	b, dir := fakeHerdr(t)
	// The supervisor may run inside one of the user's own hc terminals, or
	// pinned to the kernel's core; neither may route the board's calls.
	t.Setenv("HC_SESSION", "ak-k")
	t.Setenv("HC_SOCKET", "/nonexistent/kernel.sock")
	t.Setenv("HC_TERMINAL_ID", "t34")
	t.Setenv("HC_TERMINAL_SOCKET", "/nonexistent/other.sock")
	t.Setenv("HC_SCOPE", "x")
	ctx := context.Background()
	want := []BoardWindow{{Lane: "l1", Session: "ak-l1-1", Name: "l1-fix-it", Backend: "tmux"},
		{Lane: "l2", Session: "ak-l2-1", Name: "l2-review", Backend: "hc"}}
	if n, err := b.Sync(ctx, want); n != 2 || err != nil {
		t.Fatalf("sync %d %v", n, err)
	}
	if got := viewersIn(t, dir); got != "ak-l1/l1-fix-it/ak-l1-1 ak-l2/l2-review/ak-l2-1" {
		t.Fatal(got)
	}
	home, _ := os.UserHomeDir()
	for _, ft := range fakeTerms(t, dir) {
		wantLabels := map[string]string{"herdr.space": "agent-kernel", "ak.home": "ak-home"}
		for k, v := range wantLabels {
			if ft.Labels[k] != v {
				t.Fatalf("%s labels %v", ft.Name, ft.Labels)
			}
		}
		if ft.Cwd != home {
			t.Fatalf("%s cwd %q", ft.Name, ft.Cwd)
		}
		argv := strings.Join(ft.Argv, " ")
		switch ft.Name {
		case "ak-l1":
			// Viewers run in the user's core's environment, so the sockets
			// are the paths the supervisor finds.
			if ft.Labels["ak.view"] != "l1" || argv != "env -u TMUX tmux -S "+tmuxSocketPath("ak-priv")+
				" attach -r -t =ak-l1-1" {
				t.Fatalf("%v %s", ft.Labels, argv)
			}
		case "ak-l2":
			if ft.Labels["ak.view"] != "l2" || argv != "env -u HC_TERMINAL_ID -u HC_TERMINAL_SOCKET -u HC_SCOPE "+
				"HC_SOCKET="+b.Kernel.Socket+" HC_SESSION=ak-k /opt/hc attach --observe --history 10000 ak-l2-1" {
				t.Fatalf("%v %s", ft.Labels, argv)
			}
		}
	}
	// In sync, a second pass changes nothing.
	if n, err := b.Sync(ctx, want); n != 2 || err != nil {
		t.Fatalf("sync %d %v", n, err)
	}
	// A run that ends loses its viewer, and a relaunch replaces one.
	want = []BoardWindow{{Lane: "l1", Session: "ak-l1-2", Name: "l1-fix-it", Backend: "tmux"}}
	if n, err := b.Sync(ctx, want); n != 1 || err != nil {
		t.Fatalf("sync %d %v", n, err)
	}
	if got := viewersIn(t, dir); got != "ak-l1/l1-fix-it/ak-l1-2" {
		t.Fatal(got)
	}
	if err := b.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	if got := viewersIn(t, dir); got != "" {
		t.Fatal(got)
	}

	runs := 0
	for _, c := range fakeCalls(t, dir) {
		if c.Env["HC_SESSION"] != "default" || c.Env["HC_SOCKET"] != b.Socket || c.Env["HC_TERMINAL_ID"] != "" ||
			c.Env["HC_TERMINAL_SOCKET"] != "" || c.Env["HC_SCOPE"] != "" {
			t.Fatalf("call %v ran with hc env %v", c.Args, c.Env)
		}
		if c.Args[0] != "run" {
			continue
		}
		runs++
		if a := strings.Join(c.Args, " "); !strings.HasPrefix(a, "run --bg --json --no-parent --outlive-parent --rm "+
			"--no-notify --name ak-l") {
			t.Fatalf("run %s", a)
		}
	}
	if runs != 3 {
		t.Fatalf("%d runs", runs)
	}
}

// The board kills only viewers this kernel home made, and a terminal in the
// way of a viewer's name stays.
func TestHerdrBoardLabelGuard(t *testing.T) {
	b, dir := fakeHerdr(t)
	foreign := seedForeign(t, dir)
	for _, labels := range []map[string]string{
		{"herdr.space": "agent-kernel", "herdr.tab": "l7-x", "ak.home": "ak-other", "ak.view": "l7"},
		{"herdr.space": "agent-kernel", "herdr.tab": "l8-x", "ak.home": "ak-home"},
	} {
		foreign = append(foreign, &fakeTerm{Address: "t9" + labels["herdr.tab"], Name: "ak-" + labels["herdr.tab"][:2],
			State: "live", PID: foreign[0].PID, Labels: labels})
	}
	foreign[0].Name = "ak-l9"
	if err := hcfake.SetTerms(dir, foreign); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	n, err := b.Sync(ctx, []BoardWindow{{Lane: "l9", Session: "ak-l9-1", Name: "l9-x", Backend: "tmux"}})
	if n != 0 || err == nil || !strings.Contains(err.Error(), "ak-l9 that agent-kernel didn't make is in the way") {
		t.Fatalf("sync %d %v", n, err)
	}
	if err := b.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	terms := fakeTerms(t, dir)
	if len(terms) != len(foreign) {
		t.Fatalf("%d terminals, want %d", len(terms), len(foreign))
	}
	for i, ft := range terms {
		if ft.Address != foreign[i].Address || ft.State != "live" {
			t.Fatalf("foreign terminal touched: %+v", ft)
		}
	}
	for _, c := range fakeCalls(t, dir) {
		if c.Args[0] == "kill" || c.Args[0] == "rm" {
			t.Fatalf("killed %v", c.Args)
		}
	}
}

// With the user's core down, the board starts none and makes no hc call;
// pointed at the kernel's own core, it refuses.
func TestHerdrBoardNoCore(t *testing.T) {
	b, dir := fakeHerdr(t)
	sock := b.Socket
	b.Socket = filepath.Join(t.TempDir(), "none.sock")
	w := []BoardWindow{{Lane: "l1", Session: "ak-l1-1", Name: "l1", Backend: "tmux"}}
	if _, err := b.Sync(context.Background(), w); !errors.Is(err, ErrNoCore) {
		t.Fatal(err)
	}
	if err := b.Clear(context.Background()); err != nil {
		t.Fatal(err)
	}
	b.Socket, b.Kernel.Socket = sock, sock
	if _, err := b.Sync(context.Background(), w); err == nil || !strings.Contains(err.Error(), "kernel's own") {
		t.Fatal(err)
	}
	if c := fakeCalls(t, dir); len(c) != 0 {
		t.Fatalf("hc called: %v", c)
	}
}

func TestHerdrDefaultSocket(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("XDG_STATE_HOME", "/s")
	if p := (Herdr{}).SocketPath(); p != "/s/herdr-core/default/default.sock" {
		t.Fatal(p)
	}
}

// A viewer of a run on hc watches with --observe and starts with History
// lines of scrollback, the default unless set, none below 0. A viewer of a
// run on tmux gets none.
func TestHerdrViewerHistory(t *testing.T) {
	hcRun := BoardWindow{Lane: "l1", Session: "ak-l1-1", Name: "l1", Backend: "hc"}
	for _, c := range []struct {
		history int
		want    string
	}{{0, "--observe --history 10000 ak-l1-1"}, {500, "--observe --history 500 ak-l1-1"}, {-1, "--observe ak-l1-1"}} {
		b := Herdr{Home: "ak-home", Kernel: Hc{Session: "ak-k"}, History: c.history}
		argv, err := b.argv(hcRun)
		if err != nil {
			t.Fatal(err)
		}
		if a := strings.Join(argv, " "); !strings.HasSuffix(a, " hc attach "+c.want) {
			t.Fatalf("history %d: %s", c.history, a)
		}
	}
	b := Herdr{Home: "ak-home", Private: "ak-priv", History: 500}
	argv, err := b.argv(BoardWindow{Lane: "l1", Session: "ak-l1-1", Name: "l1", Backend: "tmux"})
	if err != nil || slices.Contains(argv, "--history") {
		t.Fatalf("%v %v", argv, err)
	}
}

// A socket that names the kernel's core through an alias is the kernel's.
func TestHerdrBoardRefusesKernelAlias(t *testing.T) {
	b, dir := fakeHerdr(t)
	b.Kernel.Socket = b.Socket
	link := filepath.Join(t.TempDir(), "link.sock")
	if err := os.Symlink(b.Socket, link); err != nil {
		t.Fatal(err)
	}
	w := []BoardWindow{{Lane: "l1", Session: "ak-l1-1", Name: "l1", Backend: "tmux"}}
	for _, alias := range []string{filepath.Dir(b.Kernel.Socket) + "/./" + filepath.Base(b.Kernel.Socket), link} {
		b.Socket = alias
		if _, err := b.Sync(context.Background(), w); err == nil || !strings.Contains(err.Error(), "kernel's own") {
			t.Fatalf("%s: %v", alias, err)
		}
	}
	if c := fakeCalls(t, dir); len(c) != 0 {
		t.Fatalf("hc called: %v", c)
	}
}

// A dial error that doesn't prove the core is down is an error, so removing
// the viewers stays owed.
func TestHerdrBoardDialError(t *testing.T) {
	b, dir := fakeHerdr(t)
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	b.Socket = filepath.Join(file, "core.sock") // ENOTDIR
	if _, err := b.Sync(context.Background(), nil); err == nil || errors.Is(err, ErrNoCore) {
		t.Fatalf("sync: %v", err)
	}
	if err := b.Clear(context.Background()); err == nil {
		t.Fatal("clear succeeded without reaching the core")
	}
	if c := fakeCalls(t, dir); len(c) != 0 {
		t.Fatalf("hc called: %v", c)
	}
}

// A viewer whose attach ends at once isn't counted as shown, and says why.
func TestHerdrBoardViewerEndsAtOnce(t *testing.T) {
	b, dir := fakeHerdr(t)
	b.Env = append(b.Env, "AK_FAKE_HC_STANDIN=exit 1")
	n, err := b.Sync(context.Background(), []BoardWindow{{Lane: "l1", Session: "ak-l1-1", Name: "l1", Backend: "tmux"}})
	if n != 0 || err == nil || !strings.Contains(err.Error(), "viewer of l1 ended at once") {
		t.Fatalf("sync %d %v", n, err)
	}
	if got := viewersIn(t, dir); got != "" {
		t.Fatal(got)
	}
}

// A viewer of a run on hc is never added while the kernel's core is down,
// since its hc attach would start it.
func TestHerdrBoardKernelCoreDown(t *testing.T) {
	b, dir := fakeHerdr(t)
	b.Kernel.Socket = filepath.Join(t.TempDir(), "none.sock")
	want := []BoardWindow{{Lane: "l1", Session: "ak-l1-1", Name: "l1", Backend: "hc"},
		{Lane: "l2", Session: "ak-l2-1", Name: "l2", Backend: "tmux"}}
	n, err := b.Sync(context.Background(), want)
	if n != 1 || err == nil || !strings.Contains(err.Error(), "kernel's hc core isn't running") {
		t.Fatalf("sync %d %v", n, err)
	}
	if got := viewersIn(t, dir); got != "ak-l2/l2/ak-l2-1" {
		t.Fatal(got)
	}
}
