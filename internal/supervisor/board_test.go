package supervisor

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/session"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/testenv"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// boardUser starts a scratch tmux server standing in for the user's, with a
// session of the user's own. Tests never touch the real user server.
func boardUser(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	sock := fmt.Sprintf("ak-test-board-%d-%s", os.Getpid(), strings.ReplaceAll(t.Name(), "/", "-"))
	testenv.CleanupTmux(t, sock)
	if out, err := exec.Command("tmux", "-L", sock, "-f", os.DevNull, "new-session", "-d", "-s", "mine", "-n", "mine",
		"sleep 600").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return sock
}

// fakeTmux puts a tmux on PATH that records its calls and fails, and
// returns the record's path.
func fakeTmux(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	script := fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %s\necho boom >&2\nexit 1\n", calls)
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return calls
}

func boardEnv(t *testing.T, backend, sock string) *env {
	return newEnv(t, hooked, func(c *Config) {
		c.Backend = backend
		c.Board = &session.Board{Socket: sock, Private: "unused", Cmd: func(string) string { return "sleep 600" }}
	})
}

func (e *env) setBoard(v string) {
	e.t.Helper()
	if err := store.SetMeta(e.sv.S.DB, store.BoardMeta, v); err != nil {
		e.t.Fatal(err)
	}
}

var boardMark = regexp.MustCompile(`AK_BOARD=[^/]+/[0-9a-f]{32}/([^/ ]+)/([^/ ]+) `)

// windowsOn lists every pane on sock as session/window name/lane/session,
// with lane and session from a board pane's mark.
func windowsOn(sock string) string {
	out, _ := exec.Command("tmux", "-L", sock, "list-panes", "-a", "-F",
		"#{session_name}/#{window_name}/#{pane_start_command}").Output()
	var l []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.SplitN(line, "/", 3)
		if len(f) < 3 {
			continue
		}
		lane, sess := "", ""
		if m := boardMark.FindStringSubmatch(f[2]); m != nil {
			lane, sess = m[1], m[2]
		}
		l = append(l, f[0]+"/"+f[1]+"/"+lane+"/"+sess)
	}
	sort.Strings(l)
	return strings.Join(l, " ")
}

// waitWindows waits for the board's goroutine to leave sock with want.
func waitWindows(t *testing.T, sock, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for windowsOn(sock) != want {
		if time.Now().After(deadline) {
			t.Fatalf("windows %q, want %q", windowsOn(sock), want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitStatus ticks until the leader's tmux board status contains want.
func (e *env) waitStatus(want string) string {
	e.t.Helper()
	return e.waitStatusOf(store.BoardStatusMeta, want)
}

// waitStatusOf ticks until the leader's board status under key contains
// want.
func (e *env) waitStatusOf(key, want string) string {
	e.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		e.tick()
		s, _, err := store.LeaderBoard(e.sv.S.DB, key)
		if err != nil {
			e.t.Fatal(err)
		}
		if strings.Contains(s, want) {
			return s
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("board status %q, want %q", s, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A window comes with a worker's session and goes with it; switching the
// board off removes the rest.
func TestBoardFollowsRuns(t *testing.T) {
	sock := boardUser(t)
	e := boardEnv(t, "tmux", sock)
	e.setBoard("on")
	id := e.submit("Add hello.txt")
	e.tick()
	e.want(id, "running")
	r := e.launches(1)
	waitWindows(t, sock, fmt.Sprintf("ak/%s-add-hello-txt/%s/ak-%s-1 mine/mine//", id, id, id))
	e.waitStatus("on, 1 live workers in tmux session ak")

	e.hook(r, adapter.HookBusy)
	e.commit(r, "hello.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete, Note: "added hello.txt"})
	e.tick()
	e.want(id, "done")
	waitWindows(t, sock, "mine/mine//")

	id2 := e.submit("Second")
	e.tick()
	waitWindows(t, sock, fmt.Sprintf("ak/%s-second/%s/ak-%s-1 mine/mine//", id2, id2, id2))
	e.setBoard("off")
	e.tick()
	waitWindows(t, sock, "mine/mine//")
	e.want(id2, "running")
}

// A new supervisor reconciles the board: it removes windows for sessions
// that are gone and adds those missing.
func TestBoardReconcilesOnStart(t *testing.T) {
	sock := boardUser(t)
	e := boardEnv(t, "tmux", sock)
	e.setBoard("on")
	id := e.submit("Fix it")
	e.tick()
	want := fmt.Sprintf("ak/%s-fix-it/%s/ak-%s-1 mine/mine//", id, id, id)
	waitWindows(t, sock, want)

	// The board's windows outlive the supervisor; meanwhile one stale window
	// appears and the lane's window goes.
	e.sv.Close()
	tm := func(args ...string) {
		if out, err := exec.Command("tmux", append([]string{"-L", sock}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	tm("new-window", "-d", "-t", "=ak:", "-n", "ghost",
		"env AK_BOARD=unused/"+strings.Repeat("0", 32)+"/lgone/ak-lgone-1 sleep 600")
	tm("kill-window", "-t", fmt.Sprintf("=ak:%s-fix-it", id))
	waitWindows(t, sock, "ak/ghost/lgone/ak-lgone-1 mine/mine//")

	e.open()
	e.tick()
	waitWindows(t, sock, want)
	e.want(id, "running")
}

// A board that can't reach the user's tmux never holds a lane up, and
// starts no tmux server.
func TestBoardFailuresAreNonFatal(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	sock := fmt.Sprintf("ak-test-board-none-%d", os.Getpid())
	testenv.CleanupTmux(t, sock)
	e := boardEnv(t, "tmux", sock)
	e.setBoard("on")
	id := e.submit("Add hello.txt")
	e.tick()
	e.want(id, "running")
	e.waitStatus("your tmux server isn't running")
	r := e.launches(1)
	e.hook(r, adapter.HookBusy)
	e.commit(r, "hello.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete, Note: "added hello.txt"})
	e.tick()
	e.want(id, "done")
	if exec.Command("tmux", "-L", sock, "list-sessions").Run() == nil {
		t.Fatal("the board started a tmux server")
	}

	// Every tmux call failing doesn't fail a tick or a lane either.
	calls := fakeTmux(t)
	e.reopen()
	id2 := e.submit("Second")
	e.tick()
	e.want(id2, "running")
	e.waitStatus("a board update failed")
	if b, _ := os.ReadFile(calls); !strings.Contains(string(b), "list-panes") {
		t.Fatalf("calls %q", b)
	}
}

// Off, the default, and on with the hc backend, the board makes no tmux
// calls at all.
func TestBoardOffAndHcMakeNoCalls(t *testing.T) {
	calls := fakeTmux(t)
	for _, c := range []struct{ backend, setting string }{{"tmux", ""}, {"tmux", "off"}, {"hc", "on"}} {
		t.Run(c.backend+c.setting, func(t *testing.T) {
			e := boardEnv(t, c.backend, "unused")
			if c.setting != "" {
				e.setBoard(c.setting)
			}
			id := e.submit("Add hello.txt")
			e.tick()
			e.want(id, "running")
			time.Sleep(200 * time.Millisecond)
			e.tick()
			if b, err := os.ReadFile(calls); err == nil {
				t.Fatalf("tmux calls: %q", b)
			}
			if c.backend == "hc" {
				if s, ok, _ := store.LeaderBoard(e.sv.S.DB, store.BoardStatusMeta); !ok || !strings.Contains(s, "workers run on hc here") {
					t.Fatalf("status %q", s)
				}
			}
		})
	}
}

// Closing the board stops a tmux call in flight rather than waiting it out.
func TestBoardCloseStopsAStalledCall(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	script := fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %s\nexec sleep 30\n", calls)
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	bs := startBoard(targetTmux, session.Board{Socket: "unused", Private: "unused"}, t.Logf)
	bs.request([]session.BoardWindow{{Lane: "l1", Session: "ak-l1-1", Name: "l1"}}, false)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(calls); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no tmux call")
		}
		time.Sleep(10 * time.Millisecond)
	}
	start := time.Now()
	bs.close()
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("close took %v", d)
	}
}

// Removing the board's windows after it is switched off is retried until it
// succeeds, by the next supervisor too, and the failure shows meanwhile.
func TestBoardOffRetriesRemoval(t *testing.T) {
	defer func(lo, hi time.Duration) { boardRetryMin, boardRetryMax = lo, hi }(boardRetryMin, boardRetryMax)
	boardRetryMin, boardRetryMax = 20*time.Millisecond, 100*time.Millisecond
	sock := boardUser(t)
	e := boardEnv(t, "tmux", sock)
	e.setBoard("on")
	id := e.submit("Fix it")
	e.tick()
	waitWindows(t, sock, fmt.Sprintf("ak/%s-fix-it/%s/ak-%s-1 mine/mine//", id, id, id))

	path := os.Getenv("PATH")
	fakeTmux(t)
	e.setBoard("off")
	e.waitStatus("off, but removing the board's windows failed; retrying: ")
	owed := func() bool {
		ok, err := store.Meta(e.sv.S.DB, store.BoardCleanupMeta)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !owed() {
		t.Fatal("removal not recorded as owed")
	}
	// A new supervisor takes the removal up, and it succeeds once tmux works.
	e.reopen()
	e.waitStatus("off, but removing")
	t.Setenv("PATH", path)
	waitWindows(t, sock, "mine/mine//")
	deadline := time.Now().Add(10 * time.Second)
	for {
		e.tick()
		if s, _, _ := store.LeaderBoard(e.sv.S.DB, store.BoardStatusMeta); s == "off" && !owed() {
			break
		}
		if time.Now().After(deadline) {
			s, _, _ := store.LeaderBoard(e.sv.S.DB, store.BoardStatusMeta)
			t.Fatalf("status %q, owed %v", s, owed())
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.want(id, "running")
}

// Switched off while no supervisor runs, the board's windows are removed by
// the next one.
func TestBoardOffWhileStopped(t *testing.T) {
	sock := boardUser(t)
	e := boardEnv(t, "tmux", sock)
	e.setBoard("on")
	id := e.submit("Fix it")
	e.tick()
	waitWindows(t, sock, fmt.Sprintf("ak/%s-fix-it/%s/ak-%s-1 mine/mine//", id, id, id))
	e.sv.Close()
	// What set_board off writes.
	s, err := store.Open(DBPath(e.cfg.Home))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{store.BoardMeta: "off", store.BoardCleanupMeta: "1"} {
		if err := store.SetMeta(s.DB, k, v); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	e.open()
	e.tick()
	waitWindows(t, sock, "mine/mine//")
	e.want(id, "running")
}
