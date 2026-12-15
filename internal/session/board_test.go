package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// boardServer starts a scratch tmux server standing in for the user's, with
// one session of the user's own. Tests never touch the real user server.
func boardServer(t *testing.T, name string) string {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	sock := fmt.Sprintf("ak-test-%s-%d", name, os.Getpid())
	t.Cleanup(func() { exec.Command("tmux", "-L", sock, "kill-server").Run() })
	if out, err := exec.Command("tmux", "-L", sock, "-f", os.DevNull, "new-session", "-d", "-s", "mine", "-n", "mine",
		"sleep 600").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return sock
}

var ctx = context.Background()

func tmuxOut(t *testing.T, sock string, args ...string) string {
	t.Helper()
	out, _ := exec.Command("tmux", append([]string{"-L", sock}, args...)...).Output()
	return strings.TrimSpace(string(out))
}

// boardWindows lists every pane on sock as
// session/window name/@ak-lane/@ak-session.
func boardWindows(t *testing.T, sock string) string {
	t.Helper()
	l := strings.Split(tmuxOut(t, sock, "list-panes", "-a", "-F",
		"#{session_name}/#{window_name}/#{@ak-lane}/#{@ak-session}"), "\n")
	sort.Strings(l)
	return strings.Join(l, " ")
}

// The windows run a real read-only attach to sessions on a private server.
func TestBoardSync(t *testing.T) {
	user := boardServer(t, "user")
	priv := boardServer(t, "priv")
	for _, s := range []string{"ak-l1-1", "ak-l1-2", "ak-l2-1"} {
		if out, err := exec.Command("tmux", "-L", priv, "new-session", "-d", "-s", s, "sleep 600").CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	b := Board{Socket: user, Private: priv}
	n, err := b.Sync(ctx, []BoardWindow{{Lane: "l1", Session: "ak-l1-1", Name: "l1-fix"}, {Lane: "l2", Session: "ak-l2-1", Name: "l2-add"}})
	if err != nil || n != 2 {
		t.Fatalf("sync: %d %v", n, err)
	}
	if got := boardWindows(t, user); got != "ak/l1-fix/l1/ak-l1-1 ak/l2-add/l2/ak-l2-1 mine/mine//" {
		t.Fatalf("windows %s", got)
	}
	// Each window is a read-only client on the private server.
	deadline := time.Now().Add(5 * time.Second)
	for tmuxOut(t, priv, "list-clients", "-F", "#{client_flags}") == "" && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	for _, f := range strings.Split(tmuxOut(t, priv, "list-clients", "-F", "#{client_flags}"), "\n") {
		if !strings.Contains(f, "read-only") {
			t.Fatalf("client flags %q", f)
		}
	}

	// A window the user adds to the board session stays.
	tmuxOut(t, user, "new-window", "-d", "-t", "=ak:", "-n", "theirs", "sleep 600")
	// A relaunch replaces l1's window; l2 ended.
	if n, err := b.Sync(ctx, []BoardWindow{{Lane: "l1", Session: "ak-l1-2", Name: "l1-fix"}}); err != nil || n != 1 {
		t.Fatalf("sync: %d %v", n, err)
	}
	if got := boardWindows(t, user); got != "ak/l1-fix/l1/ak-l1-2 ak/theirs// mine/mine//" {
		t.Fatalf("windows %s", got)
	}
	if err := b.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	if got := boardWindows(t, user); got != "ak/theirs// mine/mine//" {
		t.Fatalf("windows after clear %s", got)
	}
	tmuxOut(t, user, "kill-window", "-t", "=ak:theirs")
	// With the session gone, the next sync makes it again.
	if n, err := b.Sync(ctx, []BoardWindow{{Lane: "l2", Session: "ak-l2-1", Name: "l2-add"}}); err != nil || n != 1 {
		t.Fatalf("sync: %d %v", n, err)
	}
	if got := boardWindows(t, user); got != "ak/l2-add/l2/ak-l2-1 mine/mine//" {
		t.Fatalf("windows %s", got)
	}
}

// A session named ak that the kernel didn't make is the user's: the board
// neither adds to it nor removes from it.
func TestBoardLeavesUserAkSession(t *testing.T) {
	user := boardServer(t, "user")
	tmuxOut(t, user, "new-session", "-d", "-s", "ak", "-n", "work", "sleep 600")
	b := Board{Socket: user, Private: "none", Cmd: func(string) string { return "sleep 600" }}
	if _, err := b.Sync(ctx, []BoardWindow{{Lane: "l1", Session: "ak-l1-1", Name: "l1"}}); !errors.Is(err, ErrNotOurs) {
		t.Fatalf("sync: %v", err)
	}
	if err := b.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	if got := boardWindows(t, user); got != "ak/work// mine/mine//" {
		t.Fatalf("windows %s", got)
	}
}

// Without a server the board says so and starts none.
func TestBoardNoServer(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	sock := fmt.Sprintf("ak-test-none-%d", os.Getpid())
	b := Board{Socket: sock, Private: "none"}
	if _, err := b.Sync(ctx, []BoardWindow{{Lane: "l1", Session: "ak-l1-1", Name: "l1"}}); !errors.Is(err, ErrNoServer) {
		t.Fatalf("sync: %v", err)
	}
	if err := b.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	dir := os.Getenv("TMUX_TMPDIR")
	if dir == "" {
		dir = "/tmp"
	}
	if m, _ := filepath.Glob(filepath.Join(dir, "tmux-*", sock)); len(m) > 0 {
		t.Fatalf("a server started: %v", m)
	}
}

// A server that stops after the board looked for its session isn't started
// again by the new-session that makes it.
// A pane the user splits off a board window stays when the board removes
// the window's attach, and so does the window.
func TestBoardLeavesSplitPanes(t *testing.T) {
	user := boardServer(t, "split")
	b := Board{Socket: user, Private: "home1", Cmd: func(string) string { return "sleep 600" }}
	if _, err := b.Sync(ctx, []BoardWindow{{Lane: "l1", Session: "ak-l1-1", Name: "l1"}}); err != nil {
		t.Fatal(err)
	}
	tmuxOut(t, user, "split-window", "-d", "-t", "=ak:l1", "sleep 600")
	if got := boardWindows(t, user); got != "ak/l1// ak/l1/l1/ak-l1-1 mine/mine//" {
		t.Fatalf("panes %s", got)
	}
	if err := b.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	if got := boardWindows(t, user); got != "ak/l1// mine/mine//" {
		t.Fatalf("panes after clear %s", got)
	}
}

// Pane ids are reused after a server restart, so a pane the board listed
// is killed only if it is still that pane.
func TestBoardKillChecksThePane(t *testing.T) {
	user := boardServer(t, "reuse")
	b := Board{Socket: user, Private: "home1"}
	id := tmuxOut(t, user, "display-message", "-p", "-t", "=mine:", "#{pane_id}")
	tmuxOut(t, user, "set-option", "-p", "-t", id, "@ak-id", "theirs")
	if err := b.kill(ctx, boardPane{id: id, nonce: "ours", lane: "l1", session: "ak-l1-1"}); err != nil {
		t.Fatal(err)
	}
	if got := boardWindows(t, user); got != "mine/mine//" {
		t.Fatalf("panes %s", got)
	}
	if err := b.kill(ctx, boardPane{id: "%999", nonce: "ours"}); err != nil {
		t.Fatalf("kill of a gone pane: %v", err)
	}
}

// Kernels with different homes share the ak session, and each removes only
// its own windows.
func TestBoardHomesKeepToTheirOwn(t *testing.T) {
	user := boardServer(t, "homes")
	cmd := func(string) string { return "sleep 600" }
	b1 := Board{Socket: user, Private: "home1", Cmd: cmd}
	b2 := Board{Socket: user, Private: "home2", Cmd: cmd}
	if _, err := b1.Sync(ctx, []BoardWindow{{Lane: "l1", Session: "ak-l1-1", Name: "l1"}}); err != nil {
		t.Fatal(err)
	}
	if n, err := b2.Sync(ctx, []BoardWindow{{Lane: "l1", Session: "ak-l1-1", Name: "l1"}}); err != nil || n != 1 {
		t.Fatalf("sync: %d %v", n, err)
	}
	if got := boardWindows(t, user); got != "ak/l1/l1/ak-l1-1 ak/l1/l1/ak-l1-1 mine/mine//" {
		t.Fatalf("panes %s", got)
	}
	if err := b1.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	if got := tmuxOut(t, user, "list-panes", "-s", "-t", "=ak:", "-F", "#{@ak-home}"); got != "home2" {
		t.Fatalf("left %q", got)
	}
}

// Under base-index 1 the session's first window isn't index 0.
func TestBoardBaseIndex(t *testing.T) {
	user := boardServer(t, "base")
	tmuxOut(t, user, "set-option", "-g", "base-index", "1")
	b := Board{Socket: user, Private: "home1", Cmd: func(string) string { return "sleep 600" }}
	want := []BoardWindow{{Lane: "l1", Session: "ak-l1-1", Name: "l1"}, {Lane: "l2", Session: "ak-l2-1", Name: "l2"},
		{Lane: "l3", Session: "ak-l3-1", Name: "l3"}}
	if n, err := b.Sync(ctx, want); err != nil || n != 3 {
		t.Fatalf("sync: %d %v", n, err)
	}
	if got := tmuxOut(t, user, "list-windows", "-t", "=ak:", "-F", "#{window_index}/#{window_name}"); got != "1/l1\n2/l2\n3/l3" {
		t.Fatalf("windows %q", got)
	}
}

func TestBoardAddStartsNoServer(t *testing.T) {
	sock := boardServer(t, "gone")
	b := Board{Socket: sock, Private: "none", Cmd: func(string) string { return "sleep 600" }}
	if _, last, err := b.panes(ctx); err != nil || last != -1 {
		t.Fatalf("windows: %d %v", last, err)
	}
	exec.Command("tmux", "-L", sock, "kill-server").Run()
	if _, err := b.add(ctx, BoardWindow{Lane: "l1", Session: "ak-l1-1", Name: "l1"}, -1); !errors.Is(err, ErrNoServer) {
		t.Fatalf("add: %v", err)
	}
	if exec.Command("tmux", "-L", sock, "list-sessions").Run() == nil {
		t.Fatal("the board started a tmux server")
	}
}

func TestBoardName(t *testing.T) {
	for _, c := range []struct{ id, title, want string }{
		{"l1a2b3c", "Fix the flaky login test, again!", "l1a2b3c-fix-the-flaky-login"},
		{"l1a2b3c-r1", "Review: #12", "l1a2b3c-r1-review-12"},
		{"l1", "  ", "l1"},
		{"l1", "a.b:c'd$(x)", "l1-a-b-c-d-x"},
	} {
		if got := BoardName(c.id, c.title); got != c.want {
			t.Errorf("BoardName(%q, %q) = %q, want %q", c.id, c.title, got, c.want)
		}
	}
}
