package claude

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/adapter/term"
	"github.com/venkata91/agent-kernel/internal/proc"
	"github.com/venkata91/agent-kernel/internal/session"
	"github.com/venkata91/agent-kernel/internal/testenv"
)

func gitT(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t",
		"GIT_COMMITTER_EMAIL=t@example.invalid")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// scratch returns a primary checkout and a linked worktree of it.
func scratch(t *testing.T) (repo, wt string) {
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	repo, wt = filepath.Join(tmp, "repo"), filepath.Join(tmp, "wt")
	gitT(t, tmp, "init", "-q", "-b", "main", repo)
	gitT(t, repo, "commit", "-q", "--allow-empty", "-m", "init")
	gitT(t, repo, "worktree", "add", "-q", "-b", "ak/x", wt)
	return repo, wt
}

// Two-space indented, as Claude Code writes it.
const storeFixture = `{
  "numStartups": 3,
  "zeta": "unicode é ✓ <tag> & é",
  "big": 12345678901234567890,
  "float": 1.5e+300,
  "empty": {},
  "list": [],
  "projects": {
    "/elsewhere": {
      "allowedTools": [],
      "hasTrustDialogAccepted": false
    }
  },
  "alpha": [
    1,
    {
      "b": null
    }
  ]
}
`

func TestProfile(t *testing.T) {
	a := &Adapter{}
	p, err := a.Profile([]string{"HOME=/h", "CLAUDE_CONFIG_DIR=/old", "CLAUDE_CONFIG_DIR=/c"})
	if err != nil || !slices.Equal(p.ConfigPaths, []string{"/c"}) || p.TrustStore != "/c/.claude.json" ||
		p.ConfigEnv != "CLAUDE_CONFIG_DIR" || !slices.Equal(p.LoginVars, DefaultPassEnv) {
		t.Fatalf("with CLAUDE_CONFIG_DIR: %+v %v", p, err)
	}
	p, err = a.Profile([]string{"HOME=/h", "CLAUDE_CONFIG_DIR="})
	if err != nil || !slices.Equal(p.ConfigPaths, []string{"/h/.claude", "/h/.claude.json"}) || p.TrustStore != "/h/.claude.json" {
		t.Fatalf("HOME only: %+v %v", p, err)
	}
	if _, err := a.Profile([]string{"HOME=/h", "CLAUDE_CONFIG_DIR=relative/dir"}); err == nil || !strings.Contains(err.Error(), "relative") {
		t.Fatalf("relative CLAUDE_CONFIG_DIR: %v", err)
	}
	if _, err := a.Profile(nil); err == nil {
		t.Fatal("no HOME or CLAUDE_CONFIG_DIR")
	}
	pass, _ := PassPatterns("MY_VAR")
	if p, _ := (&Adapter{Pass: pass}).Profile([]string{"HOME=/h"}); !slices.Equal(p.LoginVars, pass) {
		t.Fatalf("login vars %v, want %v", p.LoginVars, pass)
	}
}

func TestTrust(t *testing.T) {
	repo, wt := scratch(t)
	store := filepath.Join(t.TempDir(), ".claude.json")
	if err := os.WriteFile(store, []byte(storeFixture), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := Trust(store, wt); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(store)
	entry := fmt.Sprintf(`,
    %q: {
      "hasTrustDialogAccepted": true
    }
  },
  "alpha"`, wt)
	want := strings.Replace(storeFixture, "\n  },\n  \"alpha\"", entry, 1)
	if string(got) != want {
		t.Fatalf("store changed beyond the trust entry:\n%s\nwant:\n%s", got, want)
	}
	// Idempotent, and an existing entry keeps its other fields.
	if err := Trust(store, wt); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(store); string(again) != want {
		t.Fatal("second Trust changed the store")
	}

	if err := Trust(store, repo); err == nil || !strings.Contains(err.Error(), "primary checkout") {
		t.Fatalf("primary checkout: %v", err)
	}
	os.MkdirAll(filepath.Join(wt, "sub"), 0o755)
	if err := Trust(store, filepath.Join(wt, "sub")); err == nil {
		t.Fatal("trusted a subdirectory")
	}
	if err := Trust(store, t.TempDir()); err == nil {
		t.Fatal("trusted a plain directory")
	}
}

func TestTrustNewAndBadStore(t *testing.T) {
	_, wt := scratch(t)
	store := filepath.Join(t.TempDir(), ".claude.json")
	if err := Trust(store, wt); err != nil {
		t.Fatal(err)
	}
	if !trusted(store, wt) {
		t.Fatal("new store lacks trust")
	}
	os.WriteFile(store, []byte(`[1,2]`), 0o600)
	if err := Trust(store, wt); err == nil {
		t.Fatal("accepted a non-object store")
	}
	if b, _ := os.ReadFile(store); string(b) != `[1,2]` {
		t.Fatal("a refused store was rewritten")
	}
	// A store without a trailing newline keeps it that way.
	os.WriteFile(store, []byte("{\n  \"a\": 1\n}"), 0o600)
	if err := Trust(store, wt); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(store); !strings.HasPrefix(string(b), "{\n  \"a\": 1,\n") || strings.HasSuffix(string(b), "\n") {
		t.Fatalf("store %q", b)
	}
}

func TestHookKind(t *testing.T) {
	for ev, want := range map[string]string{"UserPromptSubmit": "busy", "PostToolUse": "activity", "Stop": "idle",
		"StopFailure": "idle", "SessionEnd": "exiting"} {
		if k, ok := HookKind(ev); !ok || k != want {
			t.Errorf("%s -> %q", ev, k)
		}
	}
	if _, ok := HookKind("Notification"); ok {
		t.Error("unmapped event accepted")
	}
	data, err := settingsJSON("/opt/a k/ak")
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Hooks map[string][]struct {
			Matcher string
			Hooks   []struct {
				Command string
				Timeout int
			}
		}
		Attribution map[string]any
	}
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	for _, ev := range hookEvents {
		h := s.Hooks[ev][0].Hooks[0]
		if h.Command != `'/opt/a k/ak' hook claude `+ev {
			t.Errorf("%s command %q", ev, h.Command)
		}
		// Claude Code must not kill a hook that waits out a supervisor
		// restart before the wait ends.
		if k, _ := HookKind(ev); k == adapter.HookIdle && time.Duration(h.Timeout)*time.Second <= adapter.HookWait {
			t.Errorf("%s timeout %ds, not over the %v it can wait", ev, h.Timeout, adapter.HookWait)
		}
	}
	if s.Hooks["PostToolUse"][0].Matcher != "*" || s.Attribution["commit"] != "" {
		t.Errorf("settings %s", data)
	}
}

func TestMain(m *testing.M) {
	testenv.ScrubGit()
	os.Exit(privateTmux(m))
}

// privateTmux gives this package's tmux servers their own socket directory:
// tmux leaves a server's socket file behind after kill-server.
func privateTmux(m *testing.M) int {
	dir, err := os.MkdirTemp("", "aktmux")
	if err != nil {
		return m.Run()
	}
	defer os.RemoveAll(dir)
	os.Setenv("TMUX_TMPDIR", dir)
	return m.Run()
}

// fakeClaude records how it was started, then waits like an interactive TUI.
const fakeClaude = `#!/bin/sh
if [ "$1" = --version ]; then echo "2.1.332 (Claude Code)"; exit 0; fi
for a in "$@"; do printf '%s\n' "$a"; done > "$AK_RUN_DIR/args"
pwd > "$AK_RUN_DIR/cwd"
echo "${CLAUDE_CONFIG_DIR-unset}" > "$AK_RUN_DIR/config"
echo "token=$AK_TOKEN claudecode=${CLAUDECODE-unset} child=${CLAUDE_CODE_CHILD_SESSION-unset} suggest=$CLAUDE_CODE_ENABLE_PROMPT_SUGGESTION autoupdate=${DISABLE_AUTOUPDATER-unset} hc=${HC_SESSION-unset}${HC_TERMINAL_ID-unset} git=${GIT_DIR-unset} pane=${TMUX_PANE-unset}" > "$AK_RUN_DIR/env"
printf 'key=%s tok=%s port=%s\n' "${ANTHROPIC_API_KEY-unset}" "${ANTHROPIC_AUTH_TOKEN-unset}" "${MY_PROXY_PORT-unset}" > "$AK_RUN_DIR/login"
exec sleep 600
`

func TestLaunchWithTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	_, wt := scratch(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CLAUDECODE", "1") // must not leak into the worker
	t.Setenv("CLAUDE_CODE_CHILD_SESSION", "1")
	t.Setenv("HC_SESSION", "default")
	t.Setenv("HC_TERMINAL_ID", "t1")
	// As from a git hook or rebase -x: trust and the worker must still see the worktree.
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), ".git"))
	bin := filepath.Join(t.TempDir(), "claude")
	os.WriteFile(bin, []byte(fakeClaude), 0o755)
	tm := session.Tmux{Socket: fmt.Sprintf("ak-claude-test-%d", os.Getpid())}
	t.Cleanup(func() { exec.Command("tmux", "-L", tm.Socket, "kill-server").Run() })
	// A tmux server started earlier, from an environment with another login,
	// must not hand that login to the worker.
	keep := exec.Command("tmux", "-L", tm.Socket, "new-session", "-d", "-s", "keep", "sleep 600")
	keep.Env = append(os.Environ(), "ANTHROPIC_AUTH_TOKEN=stale-token", "MY_PROXY_PORT=1")
	if out, err := keep.CombinedOutput(); err != nil {
		t.Fatalf("tmux: %v %s", err, out)
	}
	const secret = "sk-secret 'quoted' $HOME\nline2"
	t.Setenv("ANTHROPIC_API_KEY", secret)
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "") // registers the restore
	os.Unsetenv("ANTHROPIC_AUTH_TOKEN")
	t.Setenv("MY_PROXY_PORT", "8080")
	// Patterns that name variables the launch script drops do not bring them back.
	pass, _ := PassPatterns("MY_PROXY_PORT,CLAUDE*,GIT_*,TMUX*,HC_*")
	a := &Adapter{Backend: tm, Bin: bin, Pass: pass}

	if v, err := a.Version(); err != nil || v != "2.1.332" || !a.Verified(v) || !a.Verified("2.1.349") || !a.Verified("2.1.351") || a.Verified("2.1.350") || a.Verified("2.2.0") {
		t.Fatalf("version %q %v", v, err)
	}
	runDir := filepath.Join(t.TempDir(), "run")
	spec := adapter.LaunchSpec{LaneID: "l1", Incarnation: 1, Token: fmt.Sprintf("tok'%d-%s", os.Getpid(), t.Name()), Worktree: wt, RunDir: runDir,
		SessionName: "ak-l1-1", Prompt: "Do it.\nIt's \"quoted\" $(not run)", HarnessSessionID: "sid-1",
		AKBin: "/x/ak", AKHome: "/x/home"}
	if err := a.Prepare(spec); err != nil {
		t.Fatal(err)
	}
	h, err := a.Launch(spec)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ { // login is the last file the fake writes
		if b, _ := os.ReadFile(filepath.Join(runDir, "login")); len(b) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	args, _ := os.ReadFile(filepath.Join(runDir, "args"))
	want := strings.Join([]string{"--mcp-config", filepath.Join(runDir, "mcp.json"), "--strict-mcp-config",
		"--session-id", "sid-1", "--dangerously-skip-permissions", "--settings", filepath.Join(runDir, "settings.json"),
		spec.Prompt}, "\n") + "\n"
	if string(args) != want {
		t.Fatalf("args:\n%s\nwant:\n%s", args, want)
	}
	login, _ := os.ReadFile(filepath.Join(runDir, "login"))
	if string(login) != "key="+secret+" tok=unset port=8080\n" {
		t.Fatalf("login env %q", login)
	}
	for _, f := range []string{"launch.sh", "settings.json", "mcp.json", "prompt.md"} {
		if b, _ := os.ReadFile(filepath.Join(runDir, f)); strings.Contains(string(b), "sk-secret") {
			t.Errorf("%s holds the secret", f)
		}
	}
	if _, err := os.Lstat(filepath.Join(runDir, term.EnvPipe)); !os.IsNotExist(err) {
		t.Errorf("env pipe left behind: %v", err)
	}
	cwd, _ := os.ReadFile(filepath.Join(runDir, "cwd"))
	env, _ := os.ReadFile(filepath.Join(runDir, "env"))
	if strings.TrimSpace(string(cwd)) != wt || string(env) != "token="+spec.Token+" claudecode=unset child=unset suggest=false autoupdate=1 hc=unsetunset git=unset pane=unset\n" {
		t.Fatalf("cwd %q env %q", cwd, env)
	}
	if !trusted(filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), ".claude.json"), wt) {
		t.Fatal("worktree not trusted")
	}
	if l, _ := a.Sessions(); strings.Join(l, ",") != "ak-l1-1,keep" {
		t.Fatalf("sessions %v", l)
	}
	if err := a.Exit(h, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	if proc.Alive(h.PID, h.PIDStart) {
		t.Fatal("still alive after Exit")
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatal("Exit touched the worktree")
	}

	spec.Resume = true
	if !strings.Contains(a.launchScript(spec), "--resume 'sid-1'") {
		t.Fatal("resume flag missing")
	}
}

// detachingClaude starts what a worker's Bash tool can leave behind, records
// their pids, then waits; %s is how it waits.
const detachingClaude = `#!/bin/bash
if [ "$1" = --version ]; then echo "2.1.332 (Claude Code)"; exit 0; fi
setsid sleep 600 & a=$!
nohup sleep 600 >/dev/null 2>&1 & b=$!
sleep 600 & c=$!
# Leaves the worktree and ignores SIGTERM, so only SIGKILL ends it.
(cd / && exec setsid sh -c 'trap "" TERM HUP; exec sleep 600') & d=$!
sleep 0.3
echo "$a $b $c $d" > "$AK_RUN_DIR/kids.tmp" && mv "$AK_RUN_DIR/kids.tmp" "$AK_RUN_DIR/kids"
%s
`

// Exit ends everything the run started, not only the harness's process
// group (#1).
func TestExitEndsDetachedProcesses(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid not installed")
	}
	if _, err := os.Stat("/proc/self/environ"); err != nil {
		t.Skip("needs procfs")
	}
	for name, wait := range map[string]string{
		"dies on SIGHUP": "exec sleep 600",
		"ignores SIGHUP": `trap "" HUP; while :; do sleep 1; done`,
	} {
		t.Run(name, func(t *testing.T) {
			_, wt := scratch(t)
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			bin := filepath.Join(t.TempDir(), "claude")
			os.WriteFile(bin, []byte(fmt.Sprintf(detachingClaude, wait)), 0o755)
			tm := session.Tmux{Socket: fmt.Sprintf("ak-claude-detach-%d", os.Getpid())}
			t.Cleanup(func() { exec.Command("tmux", "-L", tm.Socket, "kill-server").Run() })
			a := &Adapter{Backend: tm, Bin: bin}
			runDir := filepath.Join(t.TempDir(), "run")
			spec := adapter.LaunchSpec{LaneID: "l1", Incarnation: 1, Token: fmt.Sprintf("tok-%d-%s", os.Getpid(), strings.ReplaceAll(name, " ", "-")),
				Worktree: wt, RunDir: runDir, SessionName: "ak-l1-1", Prompt: "go", HarnessSessionID: "sid-1",
				AKBin: "/x/ak", AKHome: "/x/home"}
			if err := a.Prepare(spec); err != nil {
				t.Fatal(err)
			}
			h, err := a.Launch(spec)
			if err != nil {
				t.Fatal(err)
			}
			var kids []string
			for i := 0; i < 100 && len(kids) == 0; i++ {
				b, _ := os.ReadFile(filepath.Join(runDir, "kids"))
				kids = strings.Fields(string(b))
				time.Sleep(50 * time.Millisecond)
			}
			if len(kids) != 4 {
				t.Fatalf("kids %q", kids)
			}
			starts := map[int]string{}
			for _, k := range kids {
				var pid int
				fmt.Sscan(k, &pid)
				starts[pid] = proc.StartTime(pid)
				t.Cleanup(func() { proc.Signal(pid, starts[pid], syscall.SIGKILL) })
			}
			if err := a.Exit(h, 3*time.Second); err != nil {
				t.Fatal(err)
			}
			for pid, st := range starts {
				if proc.Alive(pid, st) {
					t.Errorf("pid %d survived Exit", pid)
				}
			}
		})
	}
}

// recBackend records which session calls reach it.
type recBackend struct {
	name  string
	calls *[]string
}

func (b recBackend) rec(op, name string) { *b.calls = append(*b.calls, b.name+":"+op+":"+name) }

func (b recBackend) Name() string                            { return b.name }
func (b recBackend) Start(session.Spec) (int, error)         { return 0, nil }
func (b recBackend) Has(string) bool                         { return false }
func (b recBackend) List() ([]string, error)                 { return []string{b.name + "-s"}, nil }
func (b recBackend) Send(n, _ string) error                  { b.rec("send", n); return nil }
func (b recBackend) Keys(n string, _ ...string) error        { b.rec("keys", n); return nil }
func (b recBackend) Capture(n string, _ int) (string, error) { b.rec("capture", n); return "", nil }
func (b recBackend) Kill(n string) error                     { b.rec("kill", n); return nil }
func (b recBackend) Attach(string) string                    { return "" }

// A run keeps using the backend it was launched on after the supervisor
// switches backends.
func TestBackendRouting(t *testing.T) {
	var calls []string
	a := &Adapter{Backend: recBackend{"hc", &calls}, Others: []session.Backend{recBackend{"tmux", &calls}}}
	gone := adapter.Handle{PID: 1 << 30, PIDStart: "x"}
	for _, h := range []adapter.Handle{{Backend: "tmux", SessionName: "a"}, {SessionName: "b"}, {Backend: "hc", SessionName: "c"}} {
		a.Send(h, "x")
		a.Interrupt(h)
		a.Capture(h)
		gone.Backend, gone.SessionName = h.Backend, h.SessionName
		if err := a.Exit(gone, 30*time.Millisecond); err != nil {
			t.Fatal(err)
		}
	}
	want := "tmux:send:a tmux:keys:a tmux:capture:a tmux:kill:a hc:send:b hc:keys:b hc:capture:b hc:kill:b " +
		"hc:send:c hc:keys:c hc:capture:c hc:kill:c"
	if got := strings.Join(calls, " "); got != want {
		t.Fatalf("calls:\n%s\nwant\n%s", got, want)
	}
	calls = nil
	odd := adapter.Handle{Backend: "screen", SessionName: "d", PID: 1 << 30, PIDStart: "x"}
	if a.Send(odd, "x") == nil || a.Exit(odd, 30*time.Millisecond) != nil || len(calls) != 0 {
		t.Fatalf("unknown backend: calls %v", calls)
	}
	if l, _ := a.Sessions(); strings.Join(l, ",") != "hc-s" {
		t.Fatalf("sessions come from the current backend only: %v", l)
	}
}

func TestParseVersion(t *testing.T) {
	for in, want := range map[string]string{
		"2.1.332 (Claude Code)\n": "2.1.332",
		"✓ Claude Code v2.1.332 is at or above the floor v2.1.281; leaving as-is.\nCopilot token ready.\n2.1.332 (Claude Code)\n": "2.1.332",
		"note\n2.1.400\n":                         "2.1.400",
		"2.1.332 (Claude Code)\nlauncher: done\n": "2.1.332",
		"": "",
	} {
		if got := ParseVersion([]byte(in)); got != want {
			t.Errorf("%q: got %q", in, got)
		}
	}
}

func TestResolveBin(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "my-claude")
	os.WriteFile(bin, []byte(fakeClaude), 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, name := range []string{"my-claude", bin} {
		if got, err := ResolveBin(name); err != nil || got != bin {
			t.Fatalf("ResolveBin(%q) = %q, %v", name, got, err)
		}
	}
	t.Chdir(dir)
	if got, err := ResolveBin("./my-claude"); err != nil || got != bin {
		t.Fatalf("relative: %q, %v", got, err)
	}
	if _, err := ResolveBin("no-such-claude"); err == nil {
		t.Fatal("found a missing binary")
	}
	// The launch script runs the resolved file, not a name looked up on the
	// session's PATH, and the version check reads the same file.
	a := &Adapter{Bin: bin}
	if v, err := a.Version(); err != nil || v != "2.1.332" {
		t.Fatalf("version %q %v", v, err)
	}
	script := a.launchScript(adapter.LaunchSpec{LaneID: "l1", RunDir: "/r", Worktree: "/w"})
	if !strings.Contains(script, "\nexec '"+bin+"' --mcp-config ") || !strings.Contains(script, " DISABLE_AUTOUPDATER=1\n") {
		t.Fatalf("launch script:\n%s", script)
	}
}

// A brief longer than one argv string may be is handed over in a file.
func TestPrepareLongBrief(t *testing.T) {
	_, wt := scratch(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	a := &Adapter{Bin: "/bin/true"}
	runDir := filepath.Join(t.TempDir(), "run")
	long := strings.Repeat("a line of a pasted log\n", 5700) // just over MAX_ARG_STRLEN
	for _, prompt := range []string{"Do it.", long} {
		if err := a.Prepare(adapter.LaunchSpec{LaneID: "l1", Incarnation: 1, Worktree: wt, RunDir: runDir,
			Prompt: prompt, HarnessSessionID: "s"}); err != nil {
			t.Fatal(err)
		}
		// What launch.sh hands claude must survive an exec.
		out, err := exec.Command("bash", "-c", `/bin/echo "$(cat "$1")" | head -c 300`, "x",
			filepath.Join(runDir, "prompt.md")).CombinedOutput()
		if err != nil {
			t.Fatalf("exec with the prompt: %v %s", err, out)
		}
		brief, _ := os.ReadFile(filepath.Join(runDir, "brief.md"))
		switch {
		case prompt == long && (string(brief) != long || !strings.Contains(string(out), filepath.Join(runDir, "brief.md")) ||
			!strings.Contains(string(out), "in parts")):
			t.Fatalf("long brief: prompt %q, brief.md %d bytes", out, len(brief))
		case prompt != long && string(out) != prompt+"\n":
			t.Fatalf("short brief: prompt %q", out)
		}
		os.RemoveAll(runDir)
	}
}

// killBackend's Kill returns killErr and leaves the session if stuck.
type killBackend struct {
	recBackend
	killErr error
	stuck   bool
}

func (b killBackend) Has(string) bool     { return b.stuck }
func (b killBackend) Kill(n string) error { b.rec("kill", n); return b.killErr }

// With no pid to watch, Exit succeeds only once the session is gone,
// whatever Kill returned.
func TestExitNoPIDChecksSession(t *testing.T) {
	killErr := errors.New("kill-session failed")
	for _, c := range []struct {
		killErr error
		stuck   bool
	}{{killErr, true}, {nil, true}, {killErr, false}, {nil, false}} {
		var calls []string
		a := &Adapter{Backend: killBackend{recBackend{"tmux", &calls}, c.killErr, c.stuck}}
		err := a.Exit(adapter.Handle{SessionName: "ak-l1-1"}, 30*time.Millisecond)
		if (err != nil) != c.stuck {
			t.Fatalf("kill error %v, session stuck %v: Exit returned %v", c.killErr, c.stuck, err)
		}
		if len(calls) != 1 || calls[0] != "tmux:kill:ak-l1-1" {
			t.Fatalf("calls %q", calls)
		}
	}
}

// A handle with no pid, from a launch that never started or a supervisor that
// died first, still gets the token sweep, whether or not its session ends.
func TestExitNoPIDSweepsToken(t *testing.T) {
	if _, err := os.Stat("/proc/self/environ"); err != nil {
		t.Skip("needs procfs")
	}
	for _, stuck := range []bool{false, true} {
		tok := fmt.Sprintf("tok-%d-nopid-%v", os.Getpid(), stuck)
		cmd := exec.Command("sleep", "600")
		cmd.Env = append(os.Environ(), adapter.TokenEnv+"="+tok)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go cmd.Wait()
		t.Cleanup(func() { cmd.Process.Kill() })
		pid := cmd.Process.Pid
		start := proc.StartTime(pid)
		var calls []string
		a := &Adapter{Backend: killBackend{recBackend{"tmux", &calls}, nil, stuck}}
		err := a.Exit(adapter.Handle{Backend: "tmux", SessionName: "gone", Token: tok}, 600*time.Millisecond)
		if (err != nil) != stuck {
			t.Fatalf("session stuck %v: Exit returned %v", stuck, err)
		}
		if proc.Alive(pid, start) {
			t.Fatalf("session stuck %v: the run's process survived", stuck)
		}
	}
}

// A judge's launch names its model and drops every built-in tool. --tools
// takes several values, so its empty one must reach claude as its own
// argument and the prompt must not be taken for a tool.
func TestLaunchModelNoTools(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "claude")
	os.WriteFile(bin, []byte("#!/bin/sh\nprintf '[%s]\\n' \"$@\"\n"), 0o755)
	os.WriteFile(filepath.Join(dir, "prompt.md"), []byte("Judge it."), 0o600)
	a := &Adapter{Bin: bin}
	if c := a.Caps(); !c.PickModel || !c.NoBuiltinTools {
		t.Fatalf("caps %+v", c)
	}
	script := a.launchScript(adapter.LaunchSpec{LaneID: "l1-j1", RunDir: dir, Worktree: dir, HarnessSessionID: "s",
		Model: "claude-haiku-5-5", NoTools: true})
	i := strings.Index(script, "\nexec ")
	if i < 0 {
		t.Fatalf("no exec line:\n%s", script)
	}
	line := strings.SplitN(script[i+1:], "\n", 2)[0]
	out, err := exec.Command("bash", "-c", line).CombinedOutput()
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	want := strings.Join([]string{"--mcp-config", filepath.Join(dir, "mcp.json"), "--strict-mcp-config", "--session-id",
		"s", "--model", "claude-haiku-5-5", "--tools", "", "--dangerously-skip-permissions", "--settings",
		filepath.Join(dir, "settings.json"), "Judge it."}, "]\n[")
	if string(out) != "["+want+"]\n" {
		t.Fatalf("args:\n%s\nwant:\n[%s]", out, want)
	}
	if plain := a.launchScript(adapter.LaunchSpec{RunDir: dir, Worktree: dir}); strings.Contains(plain, "--model") ||
		strings.Contains(plain, "--tools") {
		t.Fatalf("a worker's launch changed:\n%s", plain)
	}
}

// judgeSpec is a judge's launch as the supervisor builds it: no worktree, an
// empty work dir in its run dir under AK_HOME/runs, a model and no tools.
func judgeSpec(t *testing.T) adapter.LaunchSpec {
	home, _ := filepath.EvalSymlinks(t.TempDir())
	runDir := filepath.Join(home, "runs", "l1-j1", "1")
	work := filepath.Join(runDir, "work")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	return adapter.LaunchSpec{LaneID: "l1-j1", Incarnation: 1, Token: fmt.Sprintf("tok-%d-%s", os.Getpid(), t.Name()),
		Worktree: work, RunDir: runDir, SessionName: "ak-l1-j1-1", Prompt: "Judge it.", HarnessSessionID: "sid-j",
		AKBin: "/x/ak", AKHome: home, Model: "claude-haiku-5-5", NoTools: true}
}

// A judge holds no git worktree: Prepare trusts its work dir, and only that.
func TestPrepareJudge(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	store := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), ".claude.json")
	a := &Adapter{Bin: "/bin/true"}
	spec := judgeSpec(t)
	if err := a.Prepare(spec); err != nil {
		t.Fatal(err)
	}
	if !trusted(store, spec.Worktree) {
		t.Fatal("work dir not trusted")
	}

	_, wt := scratch(t)
	other := filepath.Join(t.TempDir(), "work")
	os.MkdirAll(other, 0o700)
	link := filepath.Join(spec.RunDir, "link")
	os.Symlink(other, link)
	for name, tweak := range map[string]func(*adapter.LaunchSpec){
		"a worktree":           func(s *adapter.LaunchSpec) { s.Worktree = wt },
		"the run dir":          func(s *adapter.LaunchSpec) { s.Worktree = s.RunDir },
		"another run's dir":    func(s *adapter.LaunchSpec) { s.Worktree = other },
		"a link out":           func(s *adapter.LaunchSpec) { s.Worktree = link },
		"a run outside runs":   func(s *adapter.LaunchSpec) { s.RunDir = filepath.Dir(other); s.Worktree = other },
		"the runs dir":         func(s *adapter.LaunchSpec) { s.RunDir = filepath.Join(s.AKHome, "runs") },
		"no AK_HOME":           func(s *adapter.LaunchSpec) { s.AKHome = "" },
		"no work dir":          func(s *adapter.LaunchSpec) { s.Worktree = filepath.Join(s.RunDir, "gone") },
		"a prompt over 100KiB": func(s *adapter.LaunchSpec) { s.Prompt = strings.Repeat("x", term.MaxArgPrompt+1) },
	} {
		s := spec
		tweak(&s)
		os.WriteFile(store, []byte("{}"), 0o600)
		if err := a.Prepare(s); err == nil || trusted(store, s.Worktree) {
			t.Errorf("%s: prepared, %v", name, err)
		}
	}
	// A worker with tools never gets the plain-dir path.
	s := spec
	s.NoTools = false
	if err := a.Prepare(s); err == nil || !strings.Contains(err.Error(), "not a git worktree") {
		t.Errorf("worker in a plain dir: %v", err)
	}
}

// A judge launches from its work dir, and claude gets its model and an empty
// --tools as their own arguments, with the prompt after them.
func TestJudgeLaunchWithTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	bin := filepath.Join(t.TempDir(), "claude")
	os.WriteFile(bin, []byte(fakeClaude), 0o755)
	tm := session.Tmux{Socket: fmt.Sprintf("ak-claude-judge-%d", os.Getpid())}
	t.Cleanup(func() { exec.Command("tmux", "-L", tm.Socket, "kill-server").Run() })
	a := &Adapter{Backend: tm, Bin: bin}
	spec := judgeSpec(t)
	if why := a.Caps().Refuses(spec); why != "" {
		t.Fatal(why)
	}
	if err := a.Prepare(spec); err != nil {
		t.Fatal(err)
	}
	h, err := a.Launch(spec)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		if b, _ := os.ReadFile(filepath.Join(spec.RunDir, "login")); len(b) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	args, _ := os.ReadFile(filepath.Join(spec.RunDir, "args"))
	want := strings.Join([]string{"--mcp-config", filepath.Join(spec.RunDir, "mcp.json"), "--strict-mcp-config",
		"--session-id", "sid-j", "--model", "claude-haiku-5-5", "--tools", "", "--dangerously-skip-permissions",
		"--settings", filepath.Join(spec.RunDir, "settings.json"), "Judge it."}, "\n") + "\n"
	if string(args) != want {
		t.Fatalf("args:\n%q\nwant:\n%q", args, want)
	}
	if cwd, _ := os.ReadFile(filepath.Join(spec.RunDir, "cwd")); strings.TrimSpace(string(cwd)) != spec.Worktree {
		t.Fatalf("cwd %q", cwd)
	}
	if err := a.Exit(h, 3*time.Second); err != nil {
		t.Fatal(err)
	}
}
