package copilot

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/adapter/term"
	"github.com/venkata91/agent-kernel/internal/proc"
	"github.com/venkata91/agent-kernel/internal/session"
	"github.com/venkata91/agent-kernel/internal/testenv"
)

func TestMain(m *testing.M) {
	testenv.ScrubGit()
	os.Exit(testenv.WithTmux(m))
}

func TestParseVersion(t *testing.T) {
	for out, want := range map[string]string{
		"GitHub Copilot CLI 1.0.123-2.\nRun 'copilot update' to check for updates.\n": "1.0.123-2",
		"GitHub Copilot CLI 1.1.0\n": "1.1.0",
		"1.0.123-2\n":                "",
		"":                           "",
	} {
		if got := ParseVersion([]byte(out)); got != want {
			t.Errorf("ParseVersion(%q) = %q, want %q", out, got, want)
		}
	}
}

func TestHooksJSON(t *testing.T) {
	b, err := hooksJSON("/x/a'k")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Version int
		Hooks   map[string][]struct {
			Type, Bash string
			TimeoutSec int
		}
	}
	if err := json.Unmarshal(b, &f); err != nil || f.Version != 1 || len(f.Hooks) != len(hookEvents) {
		t.Fatalf("%s %v", b, err)
	}
	for _, ev := range hookEvents {
		if _, ok := HookKind(ev); !ok {
			t.Errorf("%s has no kind", ev)
		}
		h := f.Hooks[ev]
		if len(h) != 1 || h[0].Type != "command" || h[0].Bash != `'/x/a'\''k' hook copilot `+ev {
			t.Errorf("%s: %+v", ev, h)
		}
		min := 1
		if ev == "agentStop" {
			min = int(adapter.HookWait/time.Second) + 1
		}
		if h[0].TimeoutSec < min {
			t.Errorf("%s timeout %d, want at least %d", ev, h[0].TimeoutSec, min)
		}
	}
	// Copilot fires Claude Code's names too, so none may be mapped.
	for _, ev := range []string{"Stop", "PostToolUse", "UserPromptSubmit", "SessionEnd", "sessionStart"} {
		if _, ok := HookKind(ev); ok {
			t.Errorf("%s is mapped", ev)
		}
	}
}

func TestProfile(t *testing.T) {
	a := &Adapter{}
	p, err := a.Profile([]string{"HOME=/h"})
	if err != nil || !slices.Equal(p.ConfigPaths, []string{"/h/.copilot", "/h/.cache/copilot"}) || p.TrustStore != "" ||
		p.ConfigEnv != "COPILOT_HOME" || !slices.Equal(p.LoginVars, DefaultPassEnv) {
		t.Fatalf("%+v %v", p, err)
	}
	p, err = a.Profile([]string{"HOME=/h", "COPILOT_HOME=/c", "XDG_CACHE_HOME=/x"})
	if err != nil || !slices.Equal(p.ConfigPaths, []string{"/c", "/x/copilot"}) {
		t.Fatalf("%+v %v", p, err)
	}
	p, err = a.Profile([]string{"COPILOT_HOME=/c", "COPILOT_CACHE_HOME=/k"})
	if err != nil || !slices.Equal(p.ConfigPaths, []string{"/c", "/k"}) {
		t.Fatalf("%+v %v", p, err)
	}
	for _, env := range [][]string{nil, {"COPILOT_HOME=rel", "HOME=/h"}, {"HOME=/h", "COPILOT_CACHE_HOME=rel"}} {
		if _, err := a.Profile(env); err == nil {
			t.Errorf("Profile(%v) accepted", env)
		}
	}
	pass, _ := PassPatterns("MY_VAR")
	if p, _ := (&Adapter{Pass: pass}).Profile([]string{"HOME=/h"}); !slices.Equal(p.LoginVars, pass) {
		t.Fatalf("login vars %v, want %v", p.LoginVars, pass)
	}
	// A gh login can usually push, so it is never in the default set.
	for _, v := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
		if term.Matches(v, DefaultPassEnv) {
			t.Errorf("%s passes by default", v)
		}
	}
}

// The two login screens are Copilot 1.0.123-2's. A worker that quotes those
// lines, as one working on this adapter would, is still logged in.
func TestLoginScreen(t *testing.T) {
	a := &Adapter{}
	for screen, want := range map[string]string{
		" ● No Copilot instructions found.\nPlease use /login to sign in to use Copilot\n ❯\n": `worker not logged in: the screen says "Please use /login to sign in to use Copilot"`,
		" ✗ You must be logged in to send messages. Please run /login  \n":                     `worker not logged in: the screen says "You must be logged in to send messages. Please run /login"`,
		" ❯ Reply OK\n OK\n": "",
		" ● The startup line is:\n   Please use /login to sign in to use Copilot\n":                        "",
		" ● Copilot says Please use /login to sign in to use Copilot when it has no login.\n":              "",
		"   │ copilot.go:251: \"You must be logged in to send messages. Please run /login\"}\n":            "",
		" ✗ You must be logged in to send messages. Please run /login, it said, so I fixed the matcher.\n": "",
		// Copilot 1.0.128-2 with a token GitHub rejects, which leaves -i's
		// prompt unsent and sends no hook.
		"╰──╯\nAuthentication token found but could not be validated.\nGitHub returned: Bad credentials\nCheck your network connection and credentials, then restart Copilot. Use /login to re-authenticate.\n ❯\n": `worker not logged in: the screen says "Authentication token found but could not be validated" and "Bad credentials"; ` + tokenFix,
		// The same header for a network error isn't a login failure.
		"Authentication token found but could not be validated.\nerror sending request for url\n ❯\n":               "",
		" ● It printed Authentication token found but could not be validated.\n GitHub returned: Bad credentials\n": "",
		"Your GitHub token may be invalid, expired, or lacking the required permissions.\n":                         `worker not logged in: the screen says "Your GitHub token may be invalid, expired, or lacking the required permissions."; ` + loginFix,
		// Copilot 1.0.123-2 refusing --model, with no hook; the footer
		// names the model.
		" ❯ Judge it.\n\n ✗ Execution failed: Model \"claude-haiku-5-5\" is not available.\n\n\n ← open sidebar · Interactive   claude-haiku-5-5\n": `worker's model isn't available: the screen says "Execution failed: Model \"claude-haiku-5-5\" is not available."`,
		" ✗ Execution failed: Model \"reasoning-effort-model\" is not available.\n":                                                                 `worker's model isn't available: the screen says "Execution failed: Model \"reasoning-effort-model\" is not available."`,
		" ● It printed ✗ Execution failed: Model \"m\" is not available.\n":                                                                         "",
		"   ✗ Execution failed: Model \"m\" is not available.\n":                                                                                    "",
		" ✗ Execution failed: Model \"m\" is not available. Try another.\n":                                                                         "",
		" ✗ Execution failed: Model \"\" is not available.\n":                                                                                       "",
		" ✗ Execution failed: Model \"a\" or \"b\" is not available.\n":                                                                             "",
		" ✗ Execution failed: Model \"" + strings.Repeat("m", 101) + "\" is not available.\n":                                                       "",
	} {
		got, ok := a.LoginScreen(screen)
		if got != want || ok != (want != "") {
			t.Errorf("LoginScreen(%q) = %q %v, want %q", screen, got, ok, want)
		}
	}
}

// A judge's launch names its model and keeps only its verdict tools, which
// Copilot names <server>-<tool>. --available-tools takes several values, so
// each must reach copilot as its own argument and -i must end the list.
func TestLaunchModelNoTools(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "copilot")
	os.WriteFile(bin, []byte("#!/bin/sh\nprintf '[%s]\\n' \"$@\"\n"), 0o755)
	os.WriteFile(filepath.Join(dir, "prompt.md"), []byte("Judge it."), 0o600)
	a := &Adapter{Bin: bin}
	if c := a.Caps(); !c.PickModel || !c.NoBuiltinTools {
		t.Fatalf("caps %+v", c)
	}
	script := a.launchScript(adapter.LaunchSpec{LaneID: "l1-j1", RunDir: dir, Worktree: dir, HarnessSessionID: "s",
		Model: "claude-haiku-5.5", ReasoningEffort: "high", NoTools: true, Tools: []string{"undecided", "fix", "it's"}})
	i := strings.Index(script, "\nexec ")
	if i < 0 {
		t.Fatalf("no exec line:\n%s", script)
	}
	out, err := exec.Command("bash", "-c", strings.SplitN(script[i+1:], "\n", 2)[0]).CombinedOutput()
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	want := strings.Join([]string{"--no-auto-update", "--yolo", "--no-ask-user", "--disable-mcp-server", "agent-kernel", "--plugin-dir", filepath.Join(dir, "plugin"),
		"--additional-mcp-config", "@" + filepath.Join(dir, "mcp.json"), "--session-id", "s", "--model", "claude-haiku-5.5", "--reasoning-effort", "high",
		"--available-tools", "ak-undecided", "ak-fix", "ak-it's", "-i", "Judge it."}, "]\n[")
	if string(out) != "["+want+"]\n" {
		t.Fatalf("args:\n%s\nwant:\n[%s]", out, want)
	}
	if plain := a.launchScript(adapter.LaunchSpec{RunDir: dir, Worktree: dir}); strings.Contains(plain, "--model") ||
		strings.Contains(plain, "--available-tools") {
		t.Fatalf("a worker's launch changed:\n%s", plain)
	}
}

func TestWorkerModelArgument(t *testing.T) {
	for _, model := range []string{"mai-experimental-internal", "model with spaces and 'quotes'; $(exit 91)"} {
		t.Run(model, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "copilot")
			os.WriteFile(bin, []byte("#!/bin/sh\nprintf '[%s]\\n' \"$@\"\n"), 0o755)
			os.WriteFile(filepath.Join(dir, "prompt.md"), []byte("task"), 0o600)
			a := &Adapter{Bin: bin}
			script := a.launchScript(adapter.LaunchSpec{RunDir: dir, Worktree: dir, Model: model})
			i := strings.Index(script, "\nexec ")
			if i < 0 {
				t.Fatal("no launch command")
			}
			out, err := exec.Command("bash", "-c", strings.SplitN(script[i+1:], "\n", 2)[0]).CombinedOutput()
			if err != nil || !strings.Contains(string(out), "[--model]\n["+model+"]\n") {
				t.Fatalf("model argument changed: %v\n%s", err, out)
			}
		})
	}
}

func TestWorkerReasoningEffortArgument(t *testing.T) {
	for _, effort := range []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "future 'level'; $(exit 91)"} {
		t.Run(effort, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "copilot")
			os.WriteFile(bin, []byte("#!/bin/sh\nprintf '[%s]\\n' \"$@\"\n"), 0o755)
			os.WriteFile(filepath.Join(dir, "prompt.md"), []byte("task"), 0o600)
			a := &Adapter{Bin: bin}
			script := a.launchScript(adapter.LaunchSpec{RunDir: dir, Worktree: dir, ReasoningEffort: effort})
			i := strings.Index(script, "\nexec ")
			if i < 0 {
				t.Fatal("no launch command")
			}
			out, err := exec.Command("bash", "-c", strings.SplitN(script[i+1:], "\n", 2)[0]).CombinedOutput()
			if err != nil || !strings.Contains(string(out), "[--reasoning-effort]\n["+effort+"]\n") {
				t.Fatalf("effort argument changed: %v\n%s", err, out)
			}
		})
	}
}

func TestReasoningEffortFailure(t *testing.T) {
	a := &Adapter{}
	for _, line := range []string{
		"error: invalid value 'invalid' for '--reasoning-effort <level>'",
		` ✗ Execution failed: Reasoning effort "max" is not supported for this model.`,
	} {
		reason, ok := a.LoginScreen(line + "\n")
		if !ok || reason != adapter.EffortUnavailable+": the screen says "+strconv.Quote(strings.TrimPrefix(line, " ✗ ")) {
			t.Fatalf("lost effort diagnostic: %q, %v", reason, ok)
		}
		if reason, ok := a.LoginScreen(" ● It printed " + line + "\n"); ok {
			t.Fatalf("matched quoted output: %q", reason)
		}
	}
}

// judgeSpec is a judge's launch as the supervisor builds it: an empty work
// dir in its run dir under AK_HOME/runs, a model, and only its verdict tools.
func TestReasoningEffortLaunchFailure(t *testing.T) {
	f := newFake(t)
	const diagnostic = "error: invalid value 'invalid' for '--reasoning-effort <level>'"
	if err := os.WriteFile(f.a.Bin, []byte("#!/bin/sh\nprintf '%s\\n' \""+diagnostic+"\" >&2\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	spec := f.spec(t, 1)
	spec.ReasoningEffort = "invalid"
	if err := f.a.Prepare(spec); err != nil {
		t.Fatal(err)
	}
	h, err := f.a.Launch(spec)
	if err == nil {
		defer f.a.Exit(h, 3*time.Second)
		if !proc.WaitGone(h.PID, h.PIDStart, 3*time.Second) {
			t.Fatal("invalid effort did not exit")
		}
		reason, ok := f.a.LoginScreen(f.a.Capture(h))
		if !ok || !strings.Contains(reason, diagnostic) {
			t.Fatalf("lost effort error after exit: %q, %v", reason, ok)
		}
	} else if !strings.Contains(err.Error(), diagnostic) {
		t.Fatalf("lost immediate effort error: %v", err)
	}
}

func judgeSpec(t *testing.T, akBin string) adapter.LaunchSpec {
	home, _ := filepath.EvalSymlinks(t.TempDir())
	runDir := filepath.Join(home, "runs", "l1-j1", "1")
	work := filepath.Join(runDir, "work")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	return adapter.LaunchSpec{LaneID: "l1-j1", Incarnation: 1, Token: fmt.Sprintf("tok-%d-%s", os.Getpid(), t.Name()),
		Worktree: work, RunDir: runDir, SessionName: "ak-l1-j1-1", Prompt: "Judge it.", HarnessSessionID: "sid-j",
		AKBin: akBin, AKHome: home, Model: "claude-haiku-5.5", NoTools: true, Tools: []string{"undecided", "wait"}}
}

// A judge runs only in its own run's work dir, on a prompt it can read
// without tools, and keeps at least one kernel tool.
func TestPrepareJudge(t *testing.T) {
	a := &Adapter{Bin: "/bin/true"}
	spec := judgeSpec(t, "/x/ak")
	if err := a.Prepare(spec); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "work")
	os.MkdirAll(other, 0o700)
	for name, tweak := range map[string]func(*adapter.LaunchSpec){
		"the run dir":          func(s *adapter.LaunchSpec) { s.Worktree = s.RunDir },
		"another run's dir":    func(s *adapter.LaunchSpec) { s.Worktree = other },
		"no AK_HOME":           func(s *adapter.LaunchSpec) { s.AKHome = "" },
		"no tools to keep":     func(s *adapter.LaunchSpec) { s.Tools = nil },
		"a prompt over 100KiB": func(s *adapter.LaunchSpec) { s.Prompt = strings.Repeat("x", term.MaxArgPrompt+1) },
	} {
		s := spec
		s.RunDir = filepath.Join(filepath.Dir(spec.RunDir), name)
		if name != "the run dir" && name != "another run's dir" {
			s.Worktree = filepath.Join(s.RunDir, "work")
			os.MkdirAll(s.Worktree, 0o700)
		}
		tweak(&s)
		if err := a.Prepare(s); err == nil {
			t.Errorf("%s: prepared", name)
		} else if _, err := os.Stat(filepath.Join(s.RunDir, "launch.sh")); err == nil {
			t.Errorf("%s: wrote a launch script", name)
		}
	}
}

// A judge launches from its work dir with its model and verdict tools, and
// its plugin hooks run as a worker's do.
func TestJudgeLaunchWithTmux(t *testing.T) {
	f := newFake(t)
	spec := judgeSpec(t, f.akBin)
	if why := f.a.Caps().Refuses(spec); why != "" {
		t.Fatal(why)
	}
	if err := f.a.Prepare(spec); err != nil {
		t.Fatal(err)
	}
	h, err := f.a.Launch(spec)
	if err != nil {
		t.Fatal(err)
	}
	run := spec.RunDir
	waitFile(t, run, "hooks", "hook copilot userPromptSubmitted "+spec.Token+"\nhook copilot agentStop "+spec.Token+"\n")
	want := strings.Join([]string{"--no-auto-update", "--yolo", "--no-ask-user", "--disable-mcp-server", "agent-kernel", "--plugin-dir", filepath.Join(run, "plugin"),
		"--additional-mcp-config", "@" + filepath.Join(run, "mcp.json"), "--session-id", "sid-j", "--model", "claude-haiku-5.5",
		"--available-tools", "ak-undecided", "ak-wait", "-i", "Judge it."}, "\n") + "\n"
	if got := read(t, run, "args"); got != want {
		t.Fatalf("args:\n%s\nwant:\n%s", got, want)
	}
	if got := strings.TrimSpace(read(t, run, "cwd")); got != spec.Worktree {
		t.Fatalf("cwd %q", got)
	}
	if err := f.a.Exit(h, 3*time.Second); err != nil {
		t.Fatal(err)
	}
}

// fakeCopilot records how it was started, then plays turns: it runs the
// plugin's userPromptSubmitted and agentStop hooks around each, the brief
// first and then each line typed.
const fakeCopilot = `#!/bin/bash
if [ "$*" = "--no-auto-update --version" ]; then
  [ "$COPILOT_AUTO_UPDATE" = false ] || exit 1
  printf 'GitHub Copilot CLI 1.0.123-2.\nRun '"'"'copilot update'"'"' to check for updates.\n'; exit 0
fi
for a in "$@"; do printf '%s\n' "$a"; done > "$AK_RUN_DIR/args"
pwd > "$AK_RUN_DIR/cwd"
echo "${COPILOT_HOME-unset}" > "$AK_RUN_DIR/home"
echo "token=$AK_TOKEN lane=$AK_LANE bin=$AK_BIN allow=${COPILOT_ALLOW_ALL-unset} update=${COPILOT_AUTO_UPDATE-unset} claudecode=${CLAUDECODE-unset} parent=${COPILOT_AGENT_SESSION_ID-unset} git=${GIT_DIR-unset} pane=${TMUX_PANE-unset}" > "$AK_RUN_DIR/env"
printf 'token=%s proxy=%s extra=%s stale=%s gh=%s\n' "${COPILOT_GITHUB_TOKEN-unset}" "${HTTPS_PROXY-unset}" "${MY_EXTRA-unset}" "${STALE-unset}" "${GH_TOKEN-unset}" > "$AK_RUN_DIR/login"
while [ $# -gt 0 ]; do [ "$1" = --plugin-dir ] && plugin=$2; shift; done
hook() {
  cmd=$(sed -n "s/^ *\"bash\": \"\(.*hook copilot $1\)\",\{0,1\}$/\1/p" "$plugin/hooks/hooks.json")
  [ -n "$cmd" ] && echo '{}' | eval "$cmd"
}
draw() { printf '\033[2J\033[H'; printf '%s\n' "$@"; }
turn() {
  hook userPromptSubmitted
  draw "❯ $1" "◎ Working"
  hook agentStop
  draw "done: $1" "❯" "← open sidebar · Interactive"
}
turn brief
while read -r line; do
  printf '%s\n' "$line" >> "$AK_RUN_DIR/sent"
  turn "$line"
done
`

// fakeAK records each hook with the token it ran under.
const fakeAK = `#!/bin/bash
cat >/dev/null
echo "$* $AK_TOKEN" >> "$AK_RUN_DIR/hooks"
`

type fakeEnv struct {
	a     *Adapter
	tm    session.Tmux
	akBin string
	wt    string
}

func newFake(t *testing.T) *fakeEnv {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	dir := t.TempDir()
	bin, akBin := filepath.Join(dir, "copilot"), filepath.Join(dir, "ak")
	os.WriteFile(bin, []byte(fakeCopilot), 0o755)
	os.WriteFile(akBin, []byte(fakeAK), 0o755)
	wt, _ := filepath.EvalSymlinks(t.TempDir())
	tm := session.Tmux{Socket: fmt.Sprintf("ak-copilot-test-%d-%s", os.Getpid(), t.Name())}
	testenv.CleanupTmux(t, tm.Socket)
	return &fakeEnv{a: &Adapter{Backend: tm, Bin: bin}, tm: tm, akBin: akBin, wt: wt}
}

func (f *fakeEnv) spec(t *testing.T, inc int) adapter.LaunchSpec {
	return adapter.LaunchSpec{LaneID: "l1", Incarnation: inc, Token: fmt.Sprintf("tok'%d-%s", os.Getpid(), t.Name()), Worktree: f.wt,
		RunDir: filepath.Join(t.TempDir(), "run"), SessionName: fmt.Sprintf("ak-l1-%d", inc),
		Prompt: "Do it.\nIt's \"quoted\" $(not run)", HarnessSessionID: "sid-1", AKBin: f.akBin, AKHome: "/x/home"}
}

func read(t *testing.T, dir, name string) string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(dir, name))
	return string(b)
}

// waitFile polls until the named run-dir file reads want.
func waitFile(t *testing.T, dir, name, want string) {
	t.Helper()
	var got string
	for i := 0; i < 100; i++ {
		if got = read(t, dir, name); got == want {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s:\n%s\nwant:\n%s", name, got, want)
}

func TestLaunchWithTmux(t *testing.T) {
	f := newFake(t)
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("COPILOT_AGENT_SESSION_ID", "captain")
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), ".git"))
	t.Setenv("COPILOT_GITHUB_TOKEN", "github_pat_'q'")
	t.Setenv("HTTPS_PROXY", "http://proxy")
	t.Setenv("MY_EXTRA", "x")
	t.Setenv("GH_TOKEN", "")
	os.Unsetenv("GH_TOKEN")
	t.Setenv("STALE", "") // registers the restore
	os.Unsetenv("STALE")
	// A tmux server started from another environment must not hand it on.
	keep := exec.Command("tmux", "-L", f.tm.Socket, "new-session", "-d", "-s", "keep", "sleep 600")
	keep.Env = append(os.Environ(), "STALE=1")
	if out, err := keep.CombinedOutput(); err != nil {
		t.Fatalf("tmux: %v %s", err, out)
	}
	pass, _ := PassPatterns("MY_EXTRA,STALE,CLAUDE*,GIT_*")
	f.a.Pass = pass

	if v, err := f.a.Version(); err != nil || v != "1.0.123-2" || !f.a.Verified(v) || f.a.Verified("1.0.124-0") {
		t.Fatalf("version %q %v", v, err)
	}
	spec := f.spec(t, 1)
	if err := f.a.Prepare(spec); err != nil {
		t.Fatal(err)
	}
	run := spec.RunDir
	var mcp struct {
		MCPServers map[string]struct {
			Type, Command string
			Args, Tools   []string
			Env           map[string]string
		}
	}
	if err := json.Unmarshal([]byte(read(t, run, "mcp.json")), &mcp); err != nil {
		t.Fatal(err)
	}
	if s := mcp.MCPServers["ak"]; len(mcp.MCPServers) != 1 || s.Type != "local" || s.Command != f.akBin ||
		!slices.Equal(s.Args, []string{"mcp"}) || !slices.Equal(s.Tools, []string{"*"}) ||
		s.Env["AK_TOKEN"] != spec.Token || s.Env["AK_LANE"] != "l1" || s.Env["AK_RUN_DIR"] != run {
		t.Fatalf("mcp.json %+v", mcp)
	}
	if !json.Valid([]byte(read(t, run, "plugin/.claude-plugin/plugin.json"))) {
		t.Fatal("no plugin manifest")
	}

	h, err := f.a.Launch(spec)
	if err != nil {
		t.Fatal(err)
	}
	// The plugin's hooks ran, under the run's token.
	tok := spec.Token
	waitFile(t, run, "hooks", "hook copilot userPromptSubmitted "+tok+"\nhook copilot agentStop "+tok+"\n")
	want := strings.Join([]string{"--no-auto-update", "--yolo", "--no-ask-user", "--disable-mcp-server", "agent-kernel", "--plugin-dir", filepath.Join(run, "plugin"),
		"--additional-mcp-config", "@" + filepath.Join(run, "mcp.json"), "--session-id", "sid-1", "-i", spec.Prompt}, "\n") + "\n"
	if got := read(t, run, "args"); got != want {
		t.Fatalf("args:\n%s\nwant:\n%s", got, want)
	}
	if got := read(t, run, "login"); got != "token=github_pat_'q' proxy=http://proxy extra=x stale=unset gh=unset\n" {
		t.Fatalf("login env %q", got)
	}
	if got := read(t, run, "env"); got != "token="+tok+" lane=l1 bin="+f.akBin+" allow=true update=false claudecode=unset parent=unset git=unset pane=unset\n" {
		t.Fatalf("env %q", got)
	}
	if got := strings.TrimSpace(read(t, run, "cwd")); got != f.wt {
		t.Fatalf("cwd %q", got)
	}
	for _, name := range []string{"launch.sh", "prompt.md", "mcp.json", "plugin/hooks/hooks.json"} {
		if strings.Contains(read(t, run, name), "github_pat_") {
			t.Errorf("%s holds a login value", name)
		}
	}
	if _, err := os.Lstat(filepath.Join(run, term.EnvPipe)); !os.IsNotExist(err) {
		t.Errorf("env pipe left behind: %v", err)
	}

	if err := f.a.Send(h, "a nudge"); err != nil {
		t.Fatal(err)
	}
	waitFile(t, run, "sent", "a nudge\n")
	if l, _ := f.a.Sessions(); strings.Join(l, ",") != "ak-l1-1,keep" {
		t.Fatalf("sessions %v", l)
	}
	if err := f.a.Exit(h, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	if proc.Alive(h.PID, h.PIDStart) {
		t.Fatal("still alive after Exit")
	}

	// A resumed relaunch names the earlier session.
	spec2 := f.spec(t, 2)
	spec2.Resume = true
	if err := f.a.Prepare(spec2); err != nil {
		t.Fatal(err)
	}
	h2, err := f.a.Launch(spec2)
	if err != nil {
		t.Fatal(err)
	}
	waitFile(t, spec2.RunDir, "hooks", "hook copilot userPromptSubmitted "+tok+"\nhook copilot agentStop "+tok+"\n")
	if got := read(t, spec2.RunDir, "args"); !strings.Contains(got, "\n--resume\nsid-1\n-i\n") || strings.Contains(got, "--session-id") {
		t.Fatalf("relaunch args %q", got)
	}
	if err := f.a.Exit(h2, 3*time.Second); err != nil {
		t.Fatal(err)
	}
}

// Escape doesn't stop a Copilot turn; Ctrl-C does.
func TestInterrupt(t *testing.T) {
	var calls []string
	a := &Adapter{Backend: recBackend{&calls}}
	if err := a.Interrupt(adapter.Handle{SessionName: "s"}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(calls, ",") != "keys:s:C-c" {
		t.Fatalf("calls %q", calls)
	}
}

type recBackend struct{ calls *[]string }

func (b recBackend) Name() string                    { return "tmux" }
func (b recBackend) Start(session.Spec) (int, error) { return 0, nil }
func (b recBackend) Has(string) bool                 { return false }
func (b recBackend) List() ([]string, error)         { return nil, nil }
func (b recBackend) Send(string, string) error       { return nil }
func (b recBackend) Keys(n string, k ...string) error {
	*b.calls = append(*b.calls, "keys:"+n+":"+strings.Join(k, "+"))
	return nil
}
func (b recBackend) Capture(string, int) (string, error) { return "", nil }
func (b recBackend) Kill(string) error                   { return nil }
func (b recBackend) Attach(string) string                { return "" }
