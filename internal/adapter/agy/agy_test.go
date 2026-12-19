package agy

import (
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

func TestMain(m *testing.M) {
	testenv.ScrubGit()
	os.Exit(testenv.WithTmux(m))
}

func TestScreenState(t *testing.T) {
	a := &Adapter{}
	for _, c := range []struct{ screen, want string }{
		{"⣯  Generating...\n└ Tip: press f\n\nesc to cancel                    Gemini 3.8 Flash · low\n\n\n", adapter.HookBusy},
		{">\n────────\n? for shortcuts                  Gemini 3.8 Flash · low\n", adapter.HookIdle},
		// Worker output above the row does not count, nor does the spinner word.
		{"I printed esc to cancel\n>\n? for shortcuts\n", adapter.HookIdle},
		{"⣯  Generating report...\n", ""},
		{"Do you trust the contents of this project?\n\n> Yes, I trust this folder\n  No, exit\n", ""},
		{"", ""},
	} {
		if got := a.ScreenState(c.screen); got != c.want {
			t.Errorf("ScreenState(%q) = %q, want %q", c.screen, got, c.want)
		}
	}
}

// The spinner and the status row animate during a hung turn, so neither
// counts as a change.
func TestScreenContent(t *testing.T) {
	a := &Adapter{}
	frame := func(spin, row string) string {
		return "> brief\nwrote a.go\n" + spin + "  Generating...\n└ Tip: press f\n\n" + row + "\n\n"
	}
	one := a.ScreenContent(frame("⣯", "esc to cancel   3s"))
	if two := a.ScreenContent(frame("⣷", "esc to cancel   8s")); one != two {
		t.Fatalf("spinner frames differ:\n%q\n%q", one, two)
	}
	if one != "> brief\nwrote a.go\n└ Tip: press f\n" {
		t.Fatalf("content %q", one)
	}
	if more := a.ScreenContent(strings.Replace(frame("⣯", "esc to cancel"), "a.go", "b.go", 1)); more == one {
		t.Fatal("new output did not change the content")
	}
}

func TestParseVersion(t *testing.T) {
	for out, want := range map[string]string{"1.2.0\n": "1.2.0", "notice\n1.2.1 (agy)\n\n": "1.2.1", "": ""} {
		if got := ParseVersion([]byte(out)); got != want {
			t.Errorf("ParseVersion(%q) = %q, want %q", out, got, want)
		}
	}
}

func TestProfile(t *testing.T) {
	a := &Adapter{}
	p, err := a.Profile([]string{"HOME=/h"})
	if err != nil || !slices.Equal(p.ConfigPaths, []string{"/h/.gemini/antigravity-cli"}) ||
		p.TrustStore != "/h/.gemini/antigravity-cli/settings.json" || p.ConfigEnv != "" || !slices.Equal(p.LoginVars, DefaultPassEnv) {
		t.Fatalf("%+v %v", p, err)
	}
	if _, err := a.Profile(nil); err == nil {
		t.Fatal("no HOME")
	}
	pass, _ := PassPatterns("MY_VAR")
	if p, _ := (&Adapter{Pass: pass}).Profile([]string{"HOME=/h"}); !slices.Equal(p.LoginVars, pass) {
		t.Fatalf("login vars %v, want %v", p.LoginVars, pass)
	}
}

func TestTrust(t *testing.T) {
	repo, wt := scratch(t)
	store := filepath.Join(t.TempDir(), ".gemini", "antigravity-cli", "settings.json")

	// No store yet: Trust creates it.
	if err := Trust(store, wt); err != nil {
		t.Fatal(err)
	}
	if !trusted(store, wt) {
		t.Fatal("new store lacks the worktree")
	}

	os.WriteFile(store, []byte("{\n  \"theme\": \"dark\",\n  \"trustedWorkspaces\": [\n    \"/elsewhere\",\n    7\n  ],\n  \"z\": {\"a\": 1}\n}\n"), 0o600)
	// A symlinked path: agy compares the logical cwd, so both forms are listed.
	link := filepath.Join(t.TempDir(), "link")
	os.Symlink(wt, link)
	if err := Trust(store, link); err != nil {
		t.Fatal(err)
	}
	if err := Trust(store, link); err != nil { // a second launch adds nothing
		t.Fatal(err)
	}
	got, _ := os.ReadFile(store)
	want := fmt.Sprintf("{\n  \"theme\": \"dark\",\n  \"trustedWorkspaces\": [\n    \"/elsewhere\",\n    7,\n    %q,\n    %q\n  ],\n  \"z\": {\n    \"a\": 1\n  }\n}\n", wt, link)
	if string(got) != want {
		t.Fatalf("store:\n%s\nwant:\n%s", got, want)
	}

	for name, dir := range map[string]string{"primary checkout": repo, "plain directory": t.TempDir(),
		"subdirectory": filepath.Join(wt, ".git")} {
		if err := Trust(store, dir); err == nil {
			t.Errorf("trusted a %s", name)
		}
	}

	for _, bad := range []string{`[1,2]`, `{"trustedWorkspaces": {"a": 1}}`, `{"trustedWorkspaces": null}`} {
		os.WriteFile(store, []byte(bad), 0o600)
		if err := Trust(store, wt); err == nil {
			t.Errorf("accepted store %s", bad)
		}
		if b, _ := os.ReadFile(store); string(b) != bad {
			t.Errorf("a refused store was rewritten: %s", b)
		}
	}
}

// fakeAgy records how it was started, shows the trust dialog in a folder its
// store does not list (or always, given a .dialog file beside it), then runs
// turns: busy until the test creates idle in the run dir, then idle, and busy
// again for each line typed. /quit exits.
const fakeAgy = `#!/bin/bash
if [ "$1" = --version ]; then echo "1.2.1"; exit 0; fi
for a in "$@"; do printf '%s\n' "$a"; done > "$AK_RUN_DIR/args"
pwd > "$AK_RUN_DIR/cwd"
echo "token=$AK_TOKEN lane=$AK_LANE bin=$AK_BIN claudecode=${CLAUDECODE-unset} git=${GIT_DIR-unset} pane=${TMUX_PANE-unset}" > "$AK_RUN_DIR/env"
printf '%s' "${WRITE_LIKE_ME_RULES-unset}" > "$AK_RUN_DIR/writing-rules"
printf 'proxy=%s extra=%s stale=%s\n' "${HTTPS_PROXY-unset}" "${MY_EXTRA-unset}" "${STALE-unset}" > "$AK_RUN_DIR/login"
draw() { printf '\033[2J\033[H'; printf '%s\n' "$@"; }
if [ -e "$0.dialog" ] || ! grep -qF "\"$PWD\"" "$HOME/.gemini/antigravity-cli/settings.json" 2>/dev/null; then
  draw "Accessing workspace:" "" "$PWD" "" "Do you trust the contents of this project?" "" "> Yes, I trust this folder" "  No, exit"
  read -r _
  echo x >> "$AK_RUN_DIR/answered"
  sleep 0.6 # a slow agy leaves the dialog up after the answer
fi
turn() {
  rm -f "$AK_RUN_DIR/idle"
  draw "> $1" "⣯  Generating..." "" "esc to cancel                    Fake · low"
  until [ -e "$AK_RUN_DIR/idle" ]; do sleep 0.05; done
  draw "done: $1" ">" "────────" "? for shortcuts                  Fake · low"
}
turn "brief"
while read -r line; do
  [ "$line" = /quit ] && exit 0
  printf '%s\n' "$line" >> "$AK_RUN_DIR/sent"
  turn "$line"
done
`

type fakeEnv struct {
	a     *Adapter
	tm    session.Tmux
	bin   string
	home  string
	wt    string
	store string
}

func newFake(t *testing.T) *fakeEnv {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	_, wt := scratch(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin := filepath.Join(t.TempDir(), "agy")
	os.WriteFile(bin, []byte(fakeAgy), 0o755)
	tm := session.Tmux{Socket: fmt.Sprintf("ak-agy-test-%d-%s", os.Getpid(), t.Name())}
	testenv.CleanupTmux(t, tm.Socket)
	return &fakeEnv{a: &Adapter{Backend: tm, Bin: bin, TrustWait: 10 * time.Second}, tm: tm, bin: bin, home: home,
		wt: wt, store: filepath.Join(home, ".gemini", "antigravity-cli", "settings.json")}
}

func (f *fakeEnv) spec(t *testing.T, inc int) adapter.LaunchSpec {
	return adapter.LaunchSpec{LaneID: "l1", Incarnation: inc, Token: fmt.Sprintf("tok'%d-%s", os.Getpid(), t.Name()), Worktree: f.wt,
		RunDir: filepath.Join(t.TempDir(), "run"), SessionName: fmt.Sprintf("ak-l1-%d", inc),
		Prompt: "Do it.\nIt's \"quoted\" $(not run)", HarnessSessionID: "sid-1", AKBin: "/x/ak", AKHome: "/x/home"}
}

// waitState polls the screen until ScreenState reports want.
func (f *fakeEnv) waitState(t *testing.T, h adapter.Handle, want string) {
	t.Helper()
	var screen string
	for i := 0; i < 100; i++ {
		screen = f.a.Capture(h)
		if f.a.ScreenState(screen) == want {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("screen never showed %q:\n%s", want, screen)
}

func read(t *testing.T, dir, name string) string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(dir, name))
	return string(b)
}

func TestLaunchWithTmux(t *testing.T) {
	f := newFake(t)
	os.MkdirAll(filepath.Dir(f.store), 0o700)
	os.WriteFile(f.store, []byte(`{"theme": "dark"}`), 0o600)
	t.Setenv("CLAUDECODE", "1") // agy does not clear it, so the launch must
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), ".git"))
	t.Setenv("HTTPS_PROXY", "http://proxy 'q'")
	t.Setenv("MY_EXTRA", "x")
	t.Setenv("STALE", "") // registers the restore
	os.Unsetenv("STALE")
	// A tmux server started from another environment must not hand it on.
	keep := exec.Command("tmux", "-L", f.tm.Socket, "new-session", "-d", "-s", "keep", "sleep 600")
	keep.Env = append(os.Environ(), "STALE=1", "WRITE_LIKE_ME_RULES=/stale/rules.md")
	if out, err := keep.CombinedOutput(); err != nil {
		t.Fatalf("tmux: %v %s", err, out)
	}
	rules := filepath.Join(t.TempDir(), "chosen 'rules.md")
	t.Setenv("WRITE_LIKE_ME_RULES", rules)
	pass, _ := PassPatterns("MY_EXTRA,STALE,CLAUDE*,GIT_*")
	f.a.Pass = pass

	if v, err := f.a.Version(); err != nil || v != "1.2.1" || !f.a.Verified(v) || f.a.Verified("1.4.9") {
		t.Fatalf("version %q %v", v, err)
	}
	spec := f.spec(t, 1)
	if err := f.a.Prepare(spec); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(f.store); !strings.Contains(string(b), `"theme": "dark"`) || !trusted(f.store, f.wt) {
		t.Fatalf("store %s", b)
	}
	start := time.Now()
	h, err := f.a.Launch(spec)
	if err != nil {
		t.Fatal(err)
	}
	// Launch returns once the status row shows, well inside TrustWait.
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("launch took %s", d)
	}
	if got := f.a.ScreenState(f.a.Capture(h)); got != adapter.HookBusy {
		t.Fatalf("after launch: %q\n%s", got, f.a.Capture(h))
	}
	run := spec.RunDir
	if got, want := read(t, run, "args"), "--prompt-interactive\n"+spec.Prompt+"\n--dangerously-skip-permissions\n"; got != want {
		t.Fatalf("args:\n%s\nwant:\n%s", got, want)
	}
	if got := read(t, run, "login"); got != "proxy=http://proxy 'q' extra=x stale=unset\n" {
		t.Fatalf("login env %q", got)
	}
	if got := read(t, run, "writing-rules"); got != rules {
		t.Fatalf("writing rules %q, want %q", got, rules)
	}
	if got := read(t, run, "env"); got != "token="+spec.Token+" lane=l1 bin=/x/ak claudecode=unset git=unset pane=unset\n" {
		t.Fatalf("env %q", got)
	}
	if got := strings.TrimSpace(read(t, run, "cwd")); got != f.wt {
		t.Fatalf("cwd %q", got)
	}
	if read(t, run, "answered") != "" {
		t.Fatal("a pre-trusted worktree showed the dialog")
	}
	for _, name := range []string{"launch.sh", "prompt.md"} {
		if strings.Contains(read(t, run, name), "proxy 'q'") {
			t.Errorf("%s holds a login value", name)
		}
	}
	if _, err := os.Lstat(filepath.Join(run, term.EnvPipe)); !os.IsNotExist(err) {
		t.Errorf("env pipe left behind: %v", err)
	}

	os.WriteFile(filepath.Join(run, "idle"), nil, 0o600)
	f.waitState(t, h, adapter.HookIdle)
	if err := f.a.Send(h, "a nudge"); err != nil {
		t.Fatal(err)
	}
	f.waitState(t, h, adapter.HookBusy)
	if got := read(t, run, "sent"); got != "a nudge\n" {
		t.Fatalf("sent %q", got)
	}
	if l, _ := f.a.Sessions(); strings.Join(l, ",") != "ak-l1-1,keep" {
		t.Fatalf("sessions %v", l)
	}
	if err := f.a.Exit(h, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	if proc.Alive(h.PID, h.PIDStart) {
		t.Fatal("still alive after Exit")
	}
	if _, err := os.Stat(f.wt); err != nil {
		t.Fatal("Exit touched the worktree")
	}

	// A relaunch starts fresh from the brief in the same worktree: no resume
	// flag, and trust is already on record.
	spec2 := f.spec(t, 2)
	if err := f.a.Prepare(spec2); err != nil {
		t.Fatal(err)
	}
	if strings.Count(read(t, filepath.Dir(f.store), "settings.json"), f.wt) != 1 {
		t.Fatal("relaunch listed the worktree twice")
	}
	h2, err := f.a.Launch(spec2)
	if err != nil {
		t.Fatal(err)
	}
	f.waitState(t, h2, adapter.HookBusy)
	if got := read(t, spec2.RunDir, "args"); strings.Contains(got, "--continue") || strings.Contains(got, "--conversation") {
		t.Fatalf("relaunch args %q", got)
	}
	if err := f.a.Exit(h2, 3*time.Second); err != nil {
		t.Fatal(err)
	}
}

// The dialog can render even for a listed folder; Launch answers it once and
// returns when the turn starts.
func TestLaunchAnswersTrustDialog(t *testing.T) {
	f := newFake(t)
	os.WriteFile(f.bin+".dialog", nil, 0o600)
	spec := f.spec(t, 1)
	if err := f.a.Prepare(spec); err != nil {
		t.Fatal(err)
	}
	h, err := f.a.Launch(spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.a.Exit(h, 3*time.Second) })
	if got := f.a.ScreenState(f.a.Capture(h)); got != adapter.HookBusy {
		t.Fatalf("after launch: %q\n%s", got, f.a.Capture(h))
	}
	if got := read(t, spec.RunDir, "answered"); got != "x\n" {
		t.Fatalf("dialog answered %q", got)
	}
	// The dialog stayed up for a few polls after the answer. Any further
	// Enter waits in the input and starts a turn once this one ends.
	os.WriteFile(filepath.Join(spec.RunDir, "idle"), nil, 0o600)
	f.waitState(t, h, adapter.HookIdle)
	time.Sleep(500 * time.Millisecond)
	if got := read(t, spec.RunDir, "sent"); got != "" {
		t.Fatalf("Enter pressed more than once: sent %q", got)
	}
}

// A screen that shows neither the dialog nor a status row does not hold up
// the supervisor past TrustWait; launch grace deals with the run.
func TestLaunchSilentScreen(t *testing.T) {
	f := newFake(t)
	os.WriteFile(f.bin, []byte("#!/bin/sh\n[ \"$1\" = --version ] && echo 1.2.1 && exit 0\nexec sleep 600\n"), 0o755)
	f.a.TrustWait = time.Second
	spec := f.spec(t, 1)
	if err := f.a.Prepare(spec); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	h, err := f.a.Launch(spec)
	if err != nil {
		t.Fatal(err)
	}
	defer f.a.Exit(h, 3*time.Second)
	if d := time.Since(start); d < time.Second || d > 4*time.Second {
		t.Fatalf("launch took %s", d)
	}
	if got := f.a.ScreenState(f.a.Capture(h)); got != "" {
		t.Fatalf("state %q", got)
	}
}

// Exit ends what a worker detached from the session, not only agy's process
// group.
func TestExitEndsDetachedProcesses(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid not installed")
	}
	if _, err := os.Stat("/proc/self/environ"); err != nil {
		t.Skip("needs procfs")
	}
	f := newFake(t)
	os.WriteFile(f.bin, []byte(`#!/bin/bash
setsid sleep 600 & a=$!
nohup sleep 600 >/dev/null 2>&1 & b=$!
# Leaves the worktree and ignores SIGTERM, so only SIGKILL ends it.
(cd / && exec setsid sh -c 'trap "" TERM HUP; exec sleep 600') & c=$!
sleep 0.3
echo "$a $b $c" > "$AK_RUN_DIR/kids.tmp" && mv "$AK_RUN_DIR/kids.tmp" "$AK_RUN_DIR/kids"
printf 'esc to cancel\n'
exec sleep 600
`), 0o755)
	spec := f.spec(t, 1)
	if err := f.a.Prepare(spec); err != nil {
		t.Fatal(err)
	}
	h, err := f.a.Launch(spec)
	if err != nil {
		t.Fatal(err)
	}
	var kids []string
	for i := 0; i < 100 && len(kids) == 0; i++ {
		b, _ := os.ReadFile(filepath.Join(spec.RunDir, "kids"))
		kids = strings.Fields(string(b))
		time.Sleep(50 * time.Millisecond)
	}
	if len(kids) != 3 {
		t.Fatalf("kids %q", kids)
	}
	starts := map[int]string{}
	for _, k := range kids {
		var pid int
		fmt.Sscan(k, &pid)
		starts[pid] = proc.StartTime(pid)
		t.Cleanup(func() { proc.Signal(pid, starts[pid], syscall.SIGKILL) })
	}
	if err := f.a.Exit(h, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	for pid, st := range starts {
		if proc.Alive(pid, st) {
			t.Errorf("pid %d survived Exit", pid)
		}
	}
}

func TestInterrupt(t *testing.T) {
	var calls []string
	b := recBackend{&calls}
	a := &Adapter{Backend: b}
	if err := a.Interrupt(adapter.Handle{SessionName: "s"}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(calls, ",") != "keys:s:Escape" {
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
