package devlane

import (
	"context"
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

	"github.com/venkata91/agent-kernel/internal/proc"
)

func TestDetect(t *testing.T) {
	onPath := func(missing ...string) {
		t.Cleanup(func() { lookPath = exec.LookPath })
		lookPath = func(f string) (string, error) {
			if slices.Contains(missing, f) {
				return "", errors.New("not found")
			}
			return "/bin/" + f, nil
		}
	}
	cases := []struct {
		name    string
		files   map[string]string
		missing []string
		cmds    string
		found   string
		notes   string
	}{
		{name: "nothing", files: map[string]string{"README": "hi"}},
		{name: "go", files: map[string]string{"go.mod": "module x"}, cmds: "go vet ./...|go test ./...", found: "go.mod"},
		{name: "go missing", files: map[string]string{"go.mod": "module x"}, missing: []string{"go"},
			notes: "go.mod found but go is not on PATH, so it is not checked"},
		{name: "make wins", files: map[string]string{"go.mod": "module x",
			"Makefile": "X := 1\ntest: build\n\tgo test ./...\nlint:\n\tgolangci-lint run\ntest-int:\n"},
			cmds: "make test|make lint", found: "Makefile"},
		{name: "make without targets", files: map[string]string{"go.mod": "module x", "Makefile": "test := 1\nbuild:\n"},
			cmds: "go vet ./...|go test ./...", found: "go.mod"},
		{name: "npm", files: map[string]string{"package.json": `{"scripts":{"test":"jest","lint":"eslint ."}}`},
			cmds: "npm test|npm run lint", found: "package.json"},
		{name: "npm default test", files: map[string]string{"package.json": `{"scripts":{"test":"echo \"Error: no test specified\" && exit 1"}}`}},
		{name: "pnpm", files: map[string]string{"package.json": `{"scripts":{"test":"vitest"}}`, "pnpm-lock.yaml": ""},
			cmds: "pnpm test", found: "package.json"},
		{name: "pytest", files: map[string]string{"pyproject.toml": "[tool.pytest.ini_options]\n[tool.ruff]\n"},
			cmds: "python3 -m pytest -q|ruff check .", found: "pytest config|ruff config"},
		{name: "ruff missing", files: map[string]string{"conftest.py": "", "ruff.toml": ""}, missing: []string{"ruff"},
			cmds: "python3 -m pytest -q", found: "pytest config", notes: "ruff config found but ruff is not on PATH, so it is not checked"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			onPath(c.missing...)
			dir := t.TempDir()
			for name, body := range c.files {
				write(t, filepath.Join(dir, name), body)
			}
			cmds, found, notes := Detect(dir)
			if got := strings.Join(cmds, "|"); got != c.cmds {
				t.Errorf("cmds %q, want %q", got, c.cmds)
			}
			if got := strings.Join(found, "|"); got != c.found {
				t.Errorf("found %q, want %q", got, c.found)
			}
			if got := strings.Join(notes, "|"); got != c.notes {
				t.Errorf("notes %q, want %q", got, c.notes)
			}
		})
	}
}

func TestResolve(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "Makefile"), "test:\n")
	cases := []struct {
		name   string
		rc     RepoConfig
		lc     LaneChecks
		checks string
		source string
		review bool
	}{
		{name: "detected", checks: "make test", source: "detected from Makefile"},
		{name: "repo", rc: RepoConfig{Checks: []string{"./ci.sh"}, Review: true}, checks: "./ci.sh", source: "set for this repo", review: true},
		{name: "repo off", rc: RepoConfig{NoChecks: true}, source: "turned off for this repo"},
		{name: "lane wins", rc: RepoConfig{NoChecks: true, Review: true}, lc: LaneChecks{Checks: []string{"x"}, Review: "off"},
			checks: "x", source: "set for this lane"},
		{name: "lane off", rc: RepoConfig{Checks: []string{"y"}}, lc: LaneChecks{NoChecks: true, Review: "on"},
			source: "turned off for this lane", review: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := Resolve(c.rc, c.lc, dir)
			if got := strings.Join(p.Checks, "|"); got != c.checks || p.Source != c.source || p.Review != c.review {
				t.Fatalf("plan %+v", p)
			}
			if p.Timeout != DefaultCheckTimeout {
				t.Fatalf("timeout %v", p.Timeout)
			}
		})
	}
	if p := Resolve(RepoConfig{TimeoutMinutes: 3}, LaneChecks{}, dir); p.Timeout != 3*time.Minute {
		t.Fatalf("timeout %v", p.Timeout)
	}
}

func TestRepoConfigRoundTrip(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if c, err := LoadRepoConfig(home, "/r"); err != nil || !c.IsZero() {
		t.Fatalf("%+v %v", c, err)
	}
	want := RepoConfig{Checks: []string{"make test"}, Review: true, TimeoutMinutes: 5}
	if err := SaveRepoConfig(home, "/r", want); err != nil {
		t.Fatal(err)
	}
	if err := SaveRepoConfig(home, "/other", RepoConfig{NoChecks: true}); err != nil {
		t.Fatal(err)
	}
	got, err := LoadRepoConfig(home, "/r")
	if err != nil || !slices.Equal(got.Checks, want.Checks) || !got.Review || got.TimeoutMinutes != 5 {
		t.Fatalf("%+v %v", got, err)
	}
	if err := SaveRepoConfig(home, "/r", RepoConfig{}); err != nil {
		t.Fatal(err)
	}
	m, err := RepoConfigs(home)
	if err != nil || len(m) != 1 || !m["/other"].NoChecks {
		t.Fatalf("%+v %v", m, err)
	}
	os.WriteFile(RepoConfigPath(home), []byte("{"), 0o600)
	if _, err := RepoConfigs(home); err == nil || !strings.Contains(err.Error(), "repos.json") {
		t.Fatalf("bad file: %v", err)
	}
}

func TestRunChecks(t *testing.T) {
	isolateGit(t)
	dir := t.TempDir()
	log := filepath.Join(t.TempDir(), "run", CheckLog)
	t.Setenv("GIT_DIR", "/nonexistent") // must not reach the checks

	res, err := RunChecks(context.Background(), dir, []string{"echo one", `test -z "$GIT_DIR" && test "$CI" = true && pwd`},
		log, time.Minute)
	if err != nil || !res.Passed || res.Log != log {
		t.Fatalf("%+v %v", res, err)
	}
	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), "$ echo one\none\n") || !strings.Contains(string(b), dir) {
		t.Fatalf("log:\n%s", b)
	}

	res, err = RunChecks(context.Background(), dir, []string{"true", "seq 1 200; echo boom >&2; exit 3", "touch never"},
		log, time.Minute)
	if err != nil || res.Passed || res.Command != "seq 1 200; echo boom >&2; exit 3" || res.Exit != 3 {
		t.Fatalf("%+v %v", res, err)
	}
	if lines := strings.Split(res.Tail, "\n"); len(lines) != tailLines || lines[len(lines)-1] != "boom" || lines[0] != "142" {
		t.Fatalf("tail %q", res.Tail)
	}
	if exists(filepath.Join(dir, "never")) {
		t.Fatal("ran past the failure")
	}
	if !strings.Contains(res.Summary(), "failed with exit 3") || !strings.Contains(res.Feedback(), "boom") {
		t.Fatalf("%s\n%s", res.Summary(), res.Feedback())
	}

	// The timeout kills the whole group, including a child holding the output open.
	start := time.Now()
	res, err = RunChecks(context.Background(), dir, []string{"echo started; (sleep 30; touch late) & sleep 30"}, log, time.Second)
	if err != nil || res.Passed || !res.TimedOut || time.Since(start) > 15*time.Second {
		t.Fatalf("%+v %v after %v", res, err, time.Since(start))
	}
	if !strings.Contains(res.Summary(), "timed out") || !strings.Contains(res.Feedback(), "time limit") {
		t.Fatalf("%s\n%s", res.Summary(), res.Feedback())
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	if _, err := RunChecks(ctx, dir, []string{"sleep 30"}, log, time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
}

// A command that passes but leaves a child running passes at once, and the
// child is killed. A command the shell cannot run is marked so.
func TestRunChecksLeftovers(t *testing.T) {
	isolateGit(t)
	dir := t.TempDir()
	log := filepath.Join(t.TempDir(), "run", CheckLog)
	start := time.Now()
	res, err := RunChecks(context.Background(), dir, []string{"(sleep 2; touch late) & echo started"}, log, time.Minute)
	if err != nil || !res.Passed || time.Since(start) > 2*time.Second {
		t.Fatalf("%+v %v after %v", res, err, time.Since(start))
	}
	time.Sleep(3 * time.Second)
	if exists(filepath.Join(dir, "late")) {
		t.Fatal("background child outlived its check")
	}
	if exists(filepath.Join(filepath.Dir(log), CheckPID)) {
		t.Fatal("pid file left")
	}

	for _, c := range []string{"no-such-command-ak test", "./not-executable"} {
		os.WriteFile(filepath.Join(dir, "not-executable"), []byte("echo hi"), 0o600)
		res, err = RunChecks(context.Background(), dir, []string{c}, log, time.Minute)
		if err != nil || res.Passed || !res.NotRun || !strings.Contains(res.Summary(), "could not run") ||
			!strings.Contains(res.Feedback(), "could not run") {
			t.Fatalf("%s: %+v %v", c, res, err)
		}
	}
	res, _ = RunChecks(context.Background(), dir, []string{"exit 2"}, log, time.Minute)
	if res.NotRun {
		t.Fatalf("%+v", res)
	}
}

// A check group recorded by a supervisor that died is killed, and a pid
// reused by another process is left alone.
func TestKillLeftoverChecks(t *testing.T) {
	pidPath := filepath.Join(t.TempDir(), CheckPID)
	cmd := exec.Command("/bin/sh", "-c", "sleep 60 & sleep 60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pg := cmd.Process.Pid
	defer syscall.Kill(-pg, syscall.SIGKILL)
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }()

	os.WriteFile(pidPath, []byte(fmt.Sprintf("%d %s\n", pg, "another-start")), 0o600)
	KillLeftoverChecks(pidPath)
	if !proc.Alive(pg, proc.StartTime(pg)) || exists(pidPath) {
		t.Fatal("killed a group whose leader has another start time, or kept the file")
	}
	os.WriteFile(pidPath, []byte(fmt.Sprintf("%d %s\n", pg, proc.StartTime(pg))), 0o600)
	KillLeftoverChecks(pidPath)
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("leftover check still running")
	}
	if err := syscall.Kill(-pg, 0); err == nil {
		t.Fatal("a process of the group is still there")
	}
}

func TestTailBuffer(t *testing.T) {
	tb := &tailBuffer{max: 10}
	tb.Write([]byte("aaaa\nbbbb\ncccc\ndddd\n"))
	if got := tb.lines(5); got != "cccc\ndddd" {
		t.Fatalf("%q", got)
	}
	if got := tb.lines(1); got != "dddd" {
		t.Fatalf("%q", got)
	}
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// What the checks change, even a commit, is undone; ignored files stay.
func TestRunLaneChecksRestores(t *testing.T) {
	f := newFixture(t)
	wt := f.worktree(t, "c")
	commit(t, wt, ".gitignore", "cache/\n")
	head := commit(t, wt, "a.txt", "a\n")
	log := filepath.Join(t.TempDir(), CheckLog)
	res, err := RunLaneChecks(context.Background(), wt, head, []string{
		"mkdir -p cache && touch cache/x out.txt && echo changed > a.txt",
		"git -c user.name=x -c user.email=x@x add -A && git -c user.name=x -c user.email=x@x commit -qm sneaky",
	}, log, time.Minute)
	if err != nil || !res.Passed {
		t.Fatalf("%+v %v", res, err)
	}
	if got, _ := Head(wt); got != head {
		t.Fatalf("HEAD %s, want %s", got, head)
	}
	if d, _ := Dirty(wt); d != "" {
		t.Fatalf("dirty: %s", d)
	}
	if !exists(filepath.Join(wt, "cache", "x")) {
		t.Fatal("removed an ignored file")
	}
	if b, _ := os.ReadFile(log); !strings.Contains(string(b), "the kernel reset the worktree to "+head) {
		t.Fatalf("log:\n%s", b)
	}
}
