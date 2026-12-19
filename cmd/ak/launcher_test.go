package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/supervisor"
	"github.com/venkata91/agent-kernel/internal/testenv"
)

// lclient speaks JSON-RPC to the plugin's launcher, plugins/agent-kernel/scripts/ak-mcp,
// and keeps the notifications it sees.
type lclient struct {
	t      *testing.T
	exited chan struct{}
	in     io.WriteCloser
	lines  chan string
	next   int
	mu     sync.Mutex
	notes  []string
	init   string
}

type launchEnv struct {
	dir, script, bin, akHome, src string
	env                           []string
}

// newLaunchEnv copies the launcher into a plugin dir that sits in no
// checkout, with a HOME that has no marketplaces, so it finds only the
// source a test names.
func newLaunchEnv(t *testing.T, bin string) *launchEnv {
	dir := t.TempDir()
	e := &launchEnv{dir: dir, bin: bin, akHome: filepath.Join(dir, "akhome"), src: filepath.Join(dir, "src"),
		script: filepath.Join(dir, "plugins", "p", "scripts", "ak-mcp")}
	b, err := os.ReadFile("../../plugins/agent-kernel/scripts/ak-mcp")
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Dir(e.script), 0o755)
	os.WriteFile(e.script, b, 0o755)
	os.MkdirAll(filepath.Join(e.src, "cmd", "ak"), 0o755)
	os.WriteFile(filepath.Join(e.src, "go.mod"), []byte("module github.com/venkata91/agent-kernel\n\ngo 1.26\n"), 0o644)
	goBin := filepath.Join(dir, "gobin")
	os.MkdirAll(goBin, 0o755)
	os.WriteFile(filepath.Join(goBin, "go"), []byte(`#!/bin/sh
[ "$1" = version ] && { echo "go version fake"; exit 0; }
echo "$* GOWORK=${GOWORK:-}" >> "$FAKE_GO_LOG"
while [ -n "${FAKE_GO_WAIT:-}" ] && [ -e "$FAKE_GO_WAIT" ]; do sleep 0.1; done
sleep "${FAKE_GO_SLEEP:-0}"
[ -z "${FAKE_GO_FAIL:-}" ] || { echo "boom: compile error" >&2; exit 1; }
cp "$FAKE_GO_BIN" "$3"
`), 0o755)
	fakes, _ := filepath.Abs("../../demo")
	var path []string
	for _, p := range filepath.SplitList(os.Getenv("PATH")) {
		if _, err := os.Stat(filepath.Join(p, "ak")); err != nil {
			path = append(path, p) // no ak here, so the launcher must look elsewhere
		}
	}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch {
		case k == "PATH" || k == "HOME" || k == "XDG_CACHE_HOME" || strings.HasPrefix(k, "AK_") ||
			strings.HasPrefix(k, "CLAUDE_") || strings.HasPrefix(k, "COPILOT_") || k == "PLUGIN_ROOT":
		default:
			e.env = append(e.env, kv)
		}
	}
	e.env = append(e.env, "PATH="+strings.Join(path, string(os.PathListSeparator)), "HOME="+filepath.Join(dir, "home"),
		"AK_HOME="+e.akHome, "AK_GO="+filepath.Join(goBin, "go"), "FAKE_GO_BIN="+bin, "FAKE_GO_LOG="+filepath.Join(dir, "go.log"),
		"AK_CLAUDE="+fakes+"/fake-claude", "AK_GH="+fakes+"/fake-gh", "FAKE_GH_DIR="+filepath.Join(dir, "gh"))
	return e
}

func (e *launchEnv) start(t *testing.T, extra ...string) *lclient {
	t.Helper()
	// Keep the final WAL checkpoint outside the client's EOF deadline: fsync
	// on a busy shared disk can stall even after the MCP session has ended.
	if err := os.MkdirAll(e.akHome, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(supervisor.DBPath(e.akHome))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	cmd := exec.Command("bash", e.script, "-no-autostart")
	cmd.Env = append(append([]string{}, e.env...), extra...)
	cmd.Dir = e.dir
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	var stderr syncBuf
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	c := &lclient{t: t, in: in, lines: make(chan string, 100), exited: make(chan struct{})}
	// Wait returns once the launcher exits and every copy of its stdout and
	// stderr is closed.
	go func() { cmd.Wait(); close(c.exited) }()
	go func() {
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			c.lines <- sc.Text()
		}
		close(c.lines)
	}()
	t.Cleanup(func() {
		in.Close()
		select {
		case <-c.exited:
		case <-time.After(10 * time.Second):
			cmd.Process.Kill()
			t.Error("launcher did not exit on EOF")
		}
		if t.Failed() {
			t.Logf("launcher stderr:\n%s", stderr.String())
		}
	})
	init := c.request("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "test", "version": "0"}})
	c.init = string(init)
	c.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	return c
}

func (c *lclient) send(msg map[string]any) {
	c.t.Helper()
	b, _ := json.Marshal(msg)
	if _, err := c.in.Write(append(b, '\n')); err != nil {
		c.t.Fatal(err)
	}
}

// request returns the result of one call; a JSON-RPC error fails the test.
func (c *lclient) request(method string, params any) json.RawMessage {
	c.t.Helper()
	c.next++
	id := c.next
	c.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	timeout := time.After(30 * time.Second)
	for {
		select {
		case line, ok := <-c.lines:
			if !ok {
				c.t.Fatalf("%s: the launcher closed its output", method)
			}
			var m struct {
				ID     *int            `json:"id"`
				Method string          `json:"method"`
				Result json.RawMessage `json:"result"`
				Error  json.RawMessage `json:"error"`
			}
			if err := json.Unmarshal([]byte(line), &m); err != nil {
				c.t.Fatalf("bad line %q: %v", line, err)
			}
			if m.ID == nil {
				c.mu.Lock()
				c.notes = append(c.notes, m.Method)
				c.mu.Unlock()
				continue
			}
			if *m.ID != id {
				continue
			}
			if m.Error != nil {
				c.t.Fatalf("%s: %s", method, m.Error)
			}
			return m.Result
		case <-timeout:
			c.t.Fatalf("%s: no answer in 30s", method)
		}
	}
}

func (c *lclient) tools() string {
	c.t.Helper()
	var r struct{ Tools []struct{ Name string } }
	json.Unmarshal(c.request("tools/list", map[string]any{}), &r)
	var names []string
	for _, tl := range r.Tools {
		names = append(names, tl.Name)
	}
	return strings.Join(names, " ")
}

func (c *lclient) call(tool string) (string, bool) {
	c.t.Helper()
	var r struct {
		Content []struct{ Text string }
		IsError bool
	}
	json.Unmarshal(c.request("tools/call", map[string]any{"name": tool, "arguments": map[string]any{}}), &r)
	if len(r.Content) == 0 {
		c.t.Fatalf("%s: no content", tool)
	}
	return r.Content[0].Text, r.IsError
}

// waitNote waits for a notification, reading lines that arrive meanwhile.
func (c *lclient) waitNote(method string, d time.Duration) {
	c.t.Helper()
	deadline := time.After(d)
	for {
		c.mu.Lock()
		for _, n := range c.notes {
			if n == method {
				c.mu.Unlock()
				return
			}
		}
		c.mu.Unlock()
		select {
		case line, ok := <-c.lines:
			if !ok {
				c.t.Fatalf("closed while waiting for %s", method)
			}
			var m struct {
				ID     *int   `json:"id"`
				Method string `json:"method"`
			}
			if json.Unmarshal([]byte(line), &m) == nil && m.ID == nil {
				c.mu.Lock()
				c.notes = append(c.notes, m.Method)
				c.mu.Unlock()
			}
		case <-deadline:
			c.t.Fatalf("no %s in %s", method, d)
		}
	}
}

func (e *launchEnv) waitBuild(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(e.akHome, "bin", "build.lock")); os.IsNotExist(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("build still running")
		}
	}
}

// build is the file the plugin's ak symlink points at.
func (e *launchEnv) build(t *testing.T) string {
	t.Helper()
	p, err := filepath.EvalSymlinks(filepath.Join(e.akHome, "bin", "ak"))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func must(t *testing.T, s string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(s, w) {
			t.Fatalf("missing %q in:\n%s", w, s)
		}
	}
}

func TestLauncher(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary and runs it")
	}
	bin := filepath.Join(t.TempDir(), "ak")
	buildAK(t, bin)
	const realInstr = "runs each task as a lane"

	t.Run("AK_BIN", func(t *testing.T) {
		e := newLaunchEnv(t, bin)
		c := e.start(t, "AK_BIN="+bin)
		must(t, c.init, realInstr)
		must(t, c.tools(), "submit_task", "check_setup")
		out, _ := c.call("check_setup")
		must(t, out, bin+" (AK_BIN)")
	})

	t.Run("worker", func(t *testing.T) {
		e := newLaunchEnv(t, bin)
		cmd := exec.Command("bash", e.script)
		cmd.Env = append(append([]string{}, e.env...), "AK_BIN="+bin, "AK_TOKEN="+testenv.Token(t))
		cmd.Stdin = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n")
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err == nil || len(out) > 0 || !strings.Contains(stderr.String(), "AK_TOKEN is set") {
			t.Fatalf("launcher in a worker: %v, stdout %q, stderr %q", err, out, stderr.String())
		}
		if _, err := os.Stat(e.akHome); err == nil {
			t.Fatal("launcher in a worker touched the kernel home")
		}
	})

	t.Run("no source", func(t *testing.T) {
		e := newLaunchEnv(t, bin)
		c := e.start(t)
		must(t, c.init, "only check_setup is available")
		if got := c.tools(); got != "check_setup" {
			t.Fatalf("tools: %s", got)
		}
		out, isErr := c.call("check_setup")
		must(t, out, "could not find its own source", "AK_SRC")
		if isErr {
			t.Fatal("check_setup's report is not an error")
		}
		out, isErr = c.call("submit_task")
		must(t, out, "submit_task is not available yet.")
		if !isErr {
			t.Fatal("submit_task on the stub must be an error")
		}

		// The reply takes the request's id, not one inside params, and the
		// protocol version the real server would pick.
		for line, want := range map[string]string{
			`{"jsonrpc":"2.0","method":"initialize","params":{"protocolVersion":"2026-07-28","x":{"id":9}},"id":101}`: `"id":101,"result":{"protocolVersion":"2025-11-25"`,
			`{"jsonrpc":"2.0","id":102,"method":"initialize","params":{"protocolVersion":"2025-03-26","id":9}}`:       `"id":102,"result":{"protocolVersion":"2025-03-26"`,
		} {
			c.in.Write([]byte(line + "\n"))
			select {
			case got := <-c.lines:
				must(t, got, want)
			case <-time.After(10 * time.Second):
				t.Fatalf("no answer to %s", line)
			}
		}
	})

	t.Run("no go", func(t *testing.T) {
		e := newLaunchEnv(t, bin)
		c := e.start(t, "AK_SRC="+e.src, "AK_GO="+filepath.Join(e.dir, "no-such-go"))
		out, _ := c.call("check_setup")
		must(t, out, "AK_GO is set to "+filepath.Join(e.dir, "no-such-go")+", where there is no go command", "https://go.dev/dl")
	})

	t.Run("build fails", func(t *testing.T) {
		e := newLaunchEnv(t, bin)
		c := e.start(t, "AK_SRC="+e.src, "FAKE_GO_FAIL=1", "AK_LAUNCH_WAIT=3")
		out, _ := c.call("check_setup")
		must(t, out, "building ak from "+e.src+" failed (failed 1)", "boom: compile error", "call check_setup again")
	})

	// The stub answers at once; when the build finishes it hands over to the
	// real server, which the client hears as a changed tool list.
	t.Run("build then hand over", func(t *testing.T) {
		e := newLaunchEnv(t, bin)
		c := e.start(t, "AK_SRC="+e.src, "FAKE_GO_SLEEP=3", "AK_LAUNCH_WAIT=0")
		must(t, c.init, "only check_setup is available")
		out, _ := c.call("check_setup")
		must(t, out, "is building its ak binary from "+e.src)
		c.waitNote("notifications/tools/list_changed", 15*time.Second)
		must(t, c.tools(), "submit_task", "answer_question")
		out, _ = c.call("check_setup")
		first := e.build(t)
		must(t, out, first+" (built by the plugin from "+e.src+")")

		// The next session runs the kept build at once.
		c2 := e.start(t, "AK_SRC="+e.src)
		must(t, c2.init, realInstr)

		// A changed source, here one outside git, is rebuilt in the background
		// for the session after.
		os.WriteFile(filepath.Join(e.src, "cmd", "ak", "main.go"), []byte("package main\n"), 0o644)
		c3 := e.start(t, "AK_SRC="+e.src, "FAKE_GO_SLEEP=2")
		must(t, c3.init, realInstr)
		out, _ = c3.call("check_setup")
		must(t, out, "has changed, so a new build for the next session is under way")
		e.waitBuild(t)
		if b, _ := os.ReadFile(filepath.Join(e.akHome, "bin", "ak.stamp")); !strings.HasPrefix(string(b), e.src+" ") {
			t.Fatalf("stamp %q", b)
		}
		if b, _ := os.ReadFile(filepath.Join(e.dir, "go.log")); strings.Count(string(b), "build -o") != 2 ||
			strings.Count(string(b), "GOWORK=off") != 2 {
			t.Fatalf("go calls:\n%s", b)
		}
		// A supervisor started from the first build keeps running that file.
		if second := e.build(t); second == first {
			t.Fatalf("the rebuild reused %s", first)
		} else if _, err := os.Stat(first); err != nil {
			t.Fatalf("the rebuild removed the build a running supervisor uses: %v", err)
		}

		// A background build that fails is a warning in its own session and
		// the next, until a retry succeeds.
		os.WriteFile(filepath.Join(e.akHome, "bin", "ak.stamp"), []byte("old\n"), 0o644)
		c4 := e.start(t, "AK_SRC="+e.src, "FAKE_GO_FAIL=1")
		must(t, c4.init, realInstr)
		e.waitBuild(t)
		out, _ = c4.call("check_setup")
		must(t, out, "warn  ak", "the background build of ak for the next session failed (failed 1)", "fix: read "+filepath.Join(e.akHome, "bin", "build.log"))
		c5 := e.start(t, "AK_SRC="+e.src, "FAKE_GO_SLEEP=2")
		out, _ = c5.call("check_setup")
		must(t, out, "warn  ak", "the last rebuild from "+e.src+" failed (failed 1)", "AK_GO")
		// Only the five newest builds are kept.
		for i := 1; i <= 6; i++ {
			os.WriteFile(filepath.Join(e.akHome, "bin", fmt.Sprintf("ak.1.%d", i)), nil, 0o755)
		}
		e.waitBuild(t)
		out, _ = c5.call("check_setup")
		must(t, out, "ok    ak", "(built by the plugin. A new build from the plugin's source is ready for the next session)")
		builds, _ := filepath.Glob(filepath.Join(e.akHome, "bin", "ak.[0-9]*"))
		if len(builds) != 5 || builds[0] != filepath.Join(e.akHome, "bin", "ak.1.5") {
			t.Fatalf("kept %q", builds)
		}

		// Without Go a changed source can't be rebuilt, and check_setup says so.
		os.WriteFile(filepath.Join(e.akHome, "bin", "ak.stamp"), []byte("old\n"), 0o644)
		c6 := e.start(t, "AK_SRC="+e.src, "AK_GO="+filepath.Join(e.dir, "no-such-go"))
		out, _ = c6.call("check_setup")
		must(t, out, "warn  ak", "has changed since this ak was built, but there is no go command to rebuild it")
	})

	// An ak on PATH serves while the plugin builds its own for the next session.
	t.Run("PATH ak", func(t *testing.T) {
		e := newLaunchEnv(t, bin)
		pathDir := filepath.Join(e.dir, "pathbin")
		os.MkdirAll(pathDir, 0o755)
		os.Symlink(bin, filepath.Join(pathDir, "ak"))
		for i, kv := range e.env {
			if strings.HasPrefix(kv, "PATH=") {
				e.env[i] = "PATH=" + pathDir + string(os.PathListSeparator) + kv[len("PATH="):]
			}
		}
		buildWait := filepath.Join(e.dir, "build.wait")
		if err := os.WriteFile(buildWait, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Remove(buildWait) })
		c := e.start(t, "AK_SRC="+e.src, "FAKE_GO_WAIT="+buildWait)
		must(t, c.init, realInstr)
		out, _ := c.call("check_setup")
		must(t, out, "(found on PATH; a build from "+e.src+" for the next session is under way")
		if err := os.Remove(buildWait); err != nil {
			t.Fatal(err)
		}
		e.waitBuild(t)
		out, _ = c.call("check_setup")
		must(t, out, "(found on PATH. A new build from the plugin's source is ready")
		c2 := e.start(t, "AK_SRC="+e.src)
		out, _ = c2.call("check_setup")
		must(t, out, e.build(t)+" (built by the plugin from "+e.src+")")
	})

	t.Run("PATH ak without go", func(t *testing.T) {
		e := newLaunchEnv(t, bin)
		pathDir := filepath.Join(e.dir, "pathbin")
		os.MkdirAll(pathDir, 0o755)
		os.Symlink(bin, filepath.Join(pathDir, "ak"))
		for i, kv := range e.env {
			if strings.HasPrefix(kv, "PATH=") {
				e.env[i] = "PATH=" + pathDir + string(os.PathListSeparator) + kv[len("PATH="):]
			}
		}
		c := e.start(t, "AK_SRC="+e.src, "AK_GO="+filepath.Join(e.dir, "no-such-go"))
		out, _ := c.call("check_setup")
		must(t, out, "warn  ak", "with no go command the plugin can't build its own ak")

		ro := filepath.Join(e.akHome, "bin")
		os.MkdirAll(ro, 0o555)
		os.Chmod(ro, 0o555)
		t.Cleanup(func() { os.Chmod(ro, 0o755) })
		c2 := e.start(t, "AK_SRC="+e.src)
		out, _ = c2.call("check_setup")
		must(t, out, "warn  ak", "the plugin can't write to "+ro+" to build its own ak")
	})

	t.Run("read-only AK_HOME", func(t *testing.T) {
		e := newLaunchEnv(t, bin)
		ro := filepath.Join(e.akHome, "bin")
		os.MkdirAll(ro, 0o755)
		os.Chmod(ro, 0o555)
		t.Cleanup(func() { os.Chmod(ro, 0o755) })
		c := e.start(t, "AK_SRC="+e.src, "AK_LAUNCH_WAIT=soon")
		out, _ := c.call("check_setup")
		must(t, out, "can't create or write to "+ro)

		// A kept build whose source changed can't be rebuilt there either.
		os.Chmod(ro, 0o755)
		b, _ := os.ReadFile(bin)
		os.WriteFile(filepath.Join(ro, "ak"), b, 0o755)
		os.WriteFile(filepath.Join(ro, "ak.stamp"), []byte("old\n"), 0o644)
		os.Chmod(ro, 0o555)
		c2 := e.start(t, "AK_SRC="+e.src)
		out, _ = c2.call("check_setup")
		must(t, out, "warn  ak", "can't write to "+ro+" to rebuild it")
	})

	t.Run("relative AK_HOME", func(t *testing.T) {
		e := newLaunchEnv(t, bin)
		c := e.start(t, "AK_SRC="+e.src, "AK_HOME=rel")
		must(t, c.init, realInstr)
		if _, err := os.Stat(filepath.Join(e.dir, "rel", "bin", "ak")); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("AK_GO not executable", func(t *testing.T) {
		e := newLaunchEnv(t, bin)
		c := e.start(t, "AK_SRC="+e.src, "AK_GO="+e.src)
		out, _ := c.call("check_setup")
		must(t, out, "AK_GO is set to "+e.src+", where there is no go command")
	})

	// A server that dies after the hand-over closes the client's stream at
	// once, with no tool-list change announced.
	t.Run("server exits after hand over", func(t *testing.T) {
		dead := filepath.Join(t.TempDir(), "ak")
		os.WriteFile(dead, []byte("#!/bin/sh\nexit 1\n"), 0o755)
		e := newLaunchEnv(t, dead)
		c := e.start(t, "AK_SRC="+e.src, "FAKE_GO_SLEEP=1", "AK_LAUNCH_WAIT=0")
		must(t, c.init, "only check_setup is available")
		timeout := time.After(15 * time.Second)
		for {
			select {
			case line, ok := <-c.lines:
				if !ok {
					select {
					case <-c.exited:
					case <-time.After(5 * time.Second):
						t.Fatal("the launcher's stdout closed but its stderr stayed open")
					}
					return
				}
				if strings.Contains(line, "list_changed") {
					t.Fatalf("announced tools from a dead server: %s", line)
				}
			case <-timeout:
				t.Fatal("the launcher kept the client's stream open after the server exited")
			}
		}
	})

	// A request the stub takes after a fix goes to the real server, which
	// answers it in the same call.
	t.Run("fix then check_setup", func(t *testing.T) {
		e := newLaunchEnv(t, bin)
		goPath := filepath.Join(e.dir, "later", "go")
		c := e.start(t, "AK_SRC="+e.src, "AK_GO="+goPath)
		out, _ := c.call("check_setup")
		must(t, out, "where there is no go command")
		os.MkdirAll(filepath.Dir(goPath), 0o755)
		b, _ := os.ReadFile(filepath.Join(e.dir, "gobin", "go"))
		os.WriteFile(goPath, b, 0o755)
		out, _ = c.call("check_setup")
		must(t, out, "worker login", "(built by the plugin from "+e.src+")")
		must(t, c.tools(), "submit_task")
	})
}

// The plugin's SessionStart hook runs an ak that is already there, in the
// launcher's order, and never fails the session: no ak, an older ak without
// session-context, or a worker's session prints nothing.
func TestSessionStartHook(t *testing.T) {
	var hooks struct {
		Hooks map[string][]struct {
			Matcher string
			Hooks   []struct{ Command string }
		}
	}
	b, err := os.ReadFile("../../plugins/agent-kernel/hooks/hooks.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &hooks); err != nil {
		t.Fatal(err)
	}
	ss := hooks.Hooks["SessionStart"]
	if len(ss) != 1 || ss[0].Matcher != "startup|resume|clear|compact" || len(ss[0].Hooks) != 1 ||
		!strings.Contains(ss[0].Hooks[0].Command, "${CLAUDE_PLUGIN_ROOT}/scripts/ak-session-start") {
		t.Fatalf("hooks.json: %s", b)
	}
	script, _ := filepath.Abs("../../plugins/agent-kernel/scripts/ak-session-start")
	dir := t.TempDir()
	fake := func(name, body string) string {
		p := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte("#!/bin/sh\ncat >/dev/null\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	fake("home/bin/ak", `echo "managed $1"`)
	onPath := fake("path/ak", `echo "path $1"`)
	old := fake("old/ak", `echo 'ak: unknown command "session-context"' >&2; exit 2`)
	base := []string{"HOME=" + dir, "PATH=" + filepath.Dir(onPath) + ":/usr/bin:/bin", "AK_TOKEN=", "AK_BIN=", "AK_HOME="}
	run := func(env ...string) string {
		t.Helper()
		cmd := exec.Command("bash", script)
		cmd.Env = append(append(os.Environ(), base...), env...)
		cmd.Stdin = strings.NewReader(`{"source":"startup"}`)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil || stderr.Len() > 0 {
			t.Fatalf("%v: %v, stderr %q", env, err, stderr.String())
		}
		return string(out)
	}
	for _, c := range []struct {
		env  []string
		want string
	}{
		{nil, "path session-context\n"},
		{[]string{"AK_HOME=" + filepath.Join(dir, "home")}, "managed session-context\n"},
		{[]string{"AK_HOME=" + filepath.Join(dir, "home"), "AK_BIN=" + onPath}, "path session-context\n"},
		{[]string{"AK_BIN=" + old}, ""},
		{[]string{"AK_BIN=" + filepath.Join(dir, "none")}, ""},
		{[]string{"PATH=/usr/bin:/bin"}, ""},
		{[]string{"AK_HOME=" + filepath.Join(dir, "home"), "AK_TOKEN=" + testenv.Token(t)}, ""},
	} {
		if got := run(c.env...); got != c.want {
			t.Fatalf("%v: got %q, want %q", c.env, got, c.want)
		}
	}
}
