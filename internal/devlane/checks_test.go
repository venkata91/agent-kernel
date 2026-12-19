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
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/proc"
	"github.com/venkata91/agent-kernel/internal/store"
)

// Only a regular file marks a stack. A FIFO or a directory under a marker's
// name picks nothing.
func TestDetectMarkerNotAFile(t *testing.T) {
	t.Cleanup(func() { lookPath = exec.LookPath })
	lookPath = func(f string) (string, error) { return f, nil }
	write := func(p, s string) {
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"go.mod", "pytest.ini", "conftest.py", "ruff.toml", ".ruff.toml", "pnpm-lock.yaml",
		"GNUmakefile", "makefile"} {
		for _, kind := range []string{"fifo", "dir"} {
			dir := t.TempDir()
			p := filepath.Join(dir, name)
			var err error
			if kind == "fifo" {
				err = syscall.Mkfifo(p, 0o644)
			} else {
				err = os.Mkdir(p, 0o755)
			}
			if err != nil {
				t.Fatal(err)
			}
			var want []string
			switch name {
			case "pnpm-lock.yaml":
				write(filepath.Join(dir, "package.json"), `{"scripts":{"test":"jest"}}`)
				want = []string{"npm test"}
			case "GNUmakefile", "makefile":
				// make would read this one, not Makefile.
				write(filepath.Join(dir, "Makefile"), "test:\n\ttrue\n")
			}
			if cmds, _, _ := Detect(dir); !slices.Equal(cmds, want) {
				t.Errorf("%s as a %s: %q, want %q", name, kind, cmds, want)
			}
		}
	}
	// A symlink to a regular file still counts.
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "go.mod")
	write(target, "module x\n")
	if err := os.Symlink(target, filepath.Join(dir, "go.mod")); err != nil {
		t.Fatal(err)
	}
	if cmds, _, _ := Detect(dir); len(cmds) != 2 {
		t.Errorf("symlinked go.mod: %q", cmds)
	}
}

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
		{name: "make multi-target", files: map[string]string{"Makefile": "test lint: build\n\tgo test ./...\n"},
			cmds: "make test|make lint", found: "Makefile"},
		{name: "make double colon", files: map[string]string{"Makefile": "lint::\n\ttrue\n"}, cmds: "make lint", found: "Makefile"},
		{name: "make without targets", files: map[string]string{"go.mod": "module x",
			"Makefile": "test := 1\nlint ::= 2\ntest::=3\nbuild:\n"},
			cmds: "go vet ./...|go test ./...", found: "go.mod"},
		{name: "npm", files: map[string]string{"package.json": `{"scripts":{"test":"jest","lint":"eslint ."}}`},
			cmds: "npm test|npm run lint", found: "package.json"},
		{name: "npm default test", files: map[string]string{"package.json": `{"scripts":{"test":"echo \"Error: no test specified\" && exit 1"}}`}},
		{name: "pnpm", files: map[string]string{"package.json": `{"scripts":{"test":"vitest"}}`, "pnpm-lock.yaml": ""},
			cmds: "pnpm test", found: "package.json"},
		{name: "yarn", files: map[string]string{"package.json": `{"scripts":{"test":"jest","lint":"eslint ."}}`, "yarn.lock": ""},
			cmds: "yarn test|yarn run lint", found: "package.json"},
		{name: "bun", files: map[string]string{"package.json": `{"scripts":{"test":"vitest"}}`, "bun.lock": ""},
			cmds: "bun run test", found: "package.json"},
		{name: "pytest", files: map[string]string{"pyproject.toml": "[tool.pytest.ini_options]\n[tool.ruff]\n"},
			cmds: "pytest -q|ruff check .", found: "pytest config|ruff config"},
		{name: "pytest missing", files: map[string]string{"pytest.ini": ""}, missing: []string{"pytest"},
			notes: "pytest config found but pytest is not on PATH, so it is not checked"},
		{name: "uv", files: map[string]string{"pyproject.toml": "[tool.pytest.ini_options]\n", "uv.lock": ""},
			cmds: "uv run pytest -q", found: "pytest config and uv.lock"},
		{name: "poetry", files: map[string]string{"conftest.py": "", "poetry.lock": ""},
			cmds: "poetry run pytest -q", found: "pytest config and poetry.lock"},
		{name: "ruff missing", files: map[string]string{"conftest.py": "", "ruff.toml": ""}, missing: []string{"ruff"},
			cmds: "pytest -q", found: "pytest config", notes: "ruff config found but ruff is not on PATH, so it is not checked"},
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

func regStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "ak.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// Changing checks keeps a repo's judge block.
func TestRepoConfigJudge(t *testing.T) {
	s := regStore(t)
	store.InsertRepo(s.DB, &store.Repo{Name: "r", Path: "/r", Config: `{"judge": {}}`})
	if c, err := LoadRepoConfig(s.DB, "/r"); err != nil || c.Judge == nil || c.IsZero() {
		t.Fatalf("%+v %v", c, err)
	}
	if _, err := UpdateRepoConfig(s, 1, "/r", func(rc *RepoConfig) { rc.NoChecks = true }); err != nil {
		t.Fatal(err)
	}
	if c, _ := LoadRepoConfig(s.DB, "/r"); c.Judge == nil || !c.NoChecks {
		t.Fatalf("judge block lost: %+v", c)
	}
}

func TestUpdateRepoConfigCheckedRollsBack(t *testing.T) {
	for _, registered := range []bool{false, true} {
		t.Run(fmt.Sprint(registered), func(t *testing.T) {
			s := regStore(t)
			repo := "/src/repo"
			if registered {
				if err := SaveRepoConfig(s, 1, repo, RepoConfig{ReviewHarness: "copilot", ReviewModel: "before", Account: "owner"}); err != nil {
					t.Fatal(err)
				}
			}
			refused := errors.New("review settings refused")
			if _, err := UpdateRepoConfigChecked(s, 2, repo, func(rc *RepoConfig) error {
				rc.ReviewHarness, rc.ReviewModel, rc.Account = "agy", "after", "other"
				return refused
			}); !errors.Is(err, refused) {
				t.Fatalf("callback error lost: %v", err)
			}
			if !registered {
				if _, err := store.RepoAt(s.DB, repo); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("refusal registered a repo: %v", err)
				}
				return
			}
			rc, err := LoadRepoConfig(s.DB, repo)
			if err != nil || rc.ReviewHarness != "copilot" || rc.ReviewModel != "before" || rc.Account != "owner" {
				t.Fatalf("refusal changed settings: %+v %v", rc, err)
			}
		})
	}
}

func TestRepoConfigRoundTrip(t *testing.T) {
	s := regStore(t)
	if c, err := LoadRepoConfig(s.DB, "/src/r"); err != nil || !c.IsZero() {
		t.Fatalf("%+v %v", c, err)
	}
	want := RepoConfig{Checks: []string{"make test"}, Review: true, TimeoutMinutes: 5}
	if err := SaveRepoConfig(s, 7, "/src/r", want); err != nil {
		t.Fatal(err)
	}
	if err := SaveRepoConfig(s, 7, "/other/r", RepoConfig{NoChecks: true}); err != nil {
		t.Fatal(err)
	}
	got, err := LoadRepoConfig(s.DB, "/src/r")
	if err != nil || !slices.Equal(got.Checks, want.Checks) || !got.Review || got.TimeoutMinutes != 5 {
		t.Fatalf("%+v %v", got, err)
	}
	// Saving settings registers the repo under its directory's name.
	if r, err := store.RepoAt(s.DB, "/other/r"); err != nil || r.Name != "r-2" || r.CreatedAt != 7 {
		t.Fatalf("%+v %v", r, err)
	}
	if err := SaveRepoConfig(s, 7, "/src/r", RepoConfig{}); err != nil {
		t.Fatal(err)
	}
	if c, err := LoadRepoConfig(s.DB, "/src/r"); err != nil || !c.IsZero() {
		t.Fatalf("%+v %v", c, err)
	}
	store.SetRepoConfig(s.DB, "/src/r", "{")
	if _, err := LoadRepoConfig(s.DB, "/src/r"); err == nil || !strings.Contains(err.Error(), "repo r: bad settings") {
		t.Fatalf("bad settings: %v", err)
	}
}

// The account lives in its own column: an ak from before accounts that
// rewrites the settings JSON keeps it, and settings it can't parse don't
// hide it.
func TestRepoAccountColumn(t *testing.T) {
	s := regStore(t)
	if _, err := UpdateRepoConfig(s, 7, "/src/r", func(rc *RepoConfig) { rc.Review, rc.Account = true, "bob" }); err != nil {
		t.Fatal(err)
	}
	r, err := store.RepoAt(s.DB, "/src/r")
	if err != nil || r.Account != "bob" || strings.Contains(r.Config, "account") {
		t.Fatalf("%+v %v", r, err)
	}
	// What an older ak's UpdateRepoConfig writes back.
	store.SetRepoConfig(s.DB, "/src/r", `{"review":true,"no_checks":true}`)
	if c, err := LoadRepoConfig(s.DB, "/src/r"); err != nil || c.Account != "bob" || !c.NoChecks {
		t.Fatalf("%+v %v", c, err)
	}
	if c, err := UpdateRepoConfig(s, 7, "/src/r", func(rc *RepoConfig) { rc.NoChecks = false }); err != nil || c.Account != "bob" {
		t.Fatalf("%+v %v", c, err)
	}
	store.SetRepoConfig(s.DB, "/src/r", "{")
	if r, err := store.RepoAt(s.DB, "/src/r"); err != nil || r.Account != "bob" {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := UpdateRepoConfig(s, 7, "/src/r", func(rc *RepoConfig) { rc.Account = "" }); err == nil {
		t.Fatal("cleared through settings it can't parse")
	}
	if err := SetRepoAccount(s.DB, "/src/r", ""); err != nil {
		t.Fatal(err)
	}
	if r, err := store.RepoAt(s.DB, "/src/r"); err != nil || r.Account != "" {
		t.Fatalf("%+v %v", r, err)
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
// child is killed. A program missing from PATH is marked so, and a script in
// the repo that cannot run is the worker's.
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

	for _, c := range []string{"no-such-command-ak test", "CI=1 no-such-command-ak"} {
		res, err = RunChecks(context.Background(), dir, []string{c}, log, time.Minute)
		if err != nil || res.Passed || res.Missing != "no-such-command-ak" ||
			!strings.Contains(res.Summary(), "no-such-command-ak is not on the supervisor's PATH") ||
			!strings.Contains(res.Feedback(), "could not run") {
			t.Fatalf("%s: %+v %v", c, res, err)
		}
	}
	os.WriteFile(filepath.Join(dir, "not-executable"), []byte("echo hi"), 0o600)
	os.WriteFile(filepath.Join(dir, "calls-missing"), []byte("#!/bin/sh\nno-such-command-ak\n"), 0o700)
	for _, c := range []string{"exit 2", "exit 127", "./not-executable", "./calls-missing", "sh -c no-such-command-ak", "./gone"} {
		res, _ = RunChecks(context.Background(), dir, []string{c}, log, time.Minute)
		if res.Passed || res.Missing != "" {
			t.Fatalf("%s: %+v", c, res)
		}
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
	// A killed member lingers until its new parent reaps it.
	for i := 0; syscall.Kill(-pg, 0) == nil; i++ {
		if i == 50 {
			t.Fatal("a process of the group is still there")
		}
		time.Sleep(100 * time.Millisecond)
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
	res, err := RunLaneChecks(context.Background(), f.wt(wt), head, []string{
		"mkdir -p cache && touch cache/x out.txt && echo changed > a.txt",
		"git -c user.name=x -c user.email=x@x add -A && git -c user.name=x -c user.email=x@x commit -qm sneaky",
		"git init -q nested",
	}, log, time.Minute)
	if err != nil || !res.Passed {
		t.Fatalf("%+v %v", res, err)
	}
	if got, _ := Head(f.wt(wt)); got != head {
		t.Fatalf("HEAD %s, want %s", got, head)
	}
	if d, _ := Dirty(f.wt(wt)); d != "" {
		t.Fatalf("dirty: %s", d)
	}
	if exists(filepath.Join(wt, "nested")) {
		t.Fatal("kept a repo the checks made")
	}
	if !exists(filepath.Join(wt, "cache", "x")) {
		t.Fatal("removed an ignored file")
	}
	if b, _ := os.ReadFile(log); !strings.Contains(string(b), "the kernel reset the worktree to "+head) {
		t.Fatalf("log:\n%s", b)
	}
}

// Updates at once all land.
func TestUpdateRepoConfigConcurrent(t *testing.T) {
	s := regStore(t)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := UpdateRepoConfig(s, 1, fmt.Sprintf("/r%d", i), func(c *RepoConfig) { c.TimeoutMinutes = i + 1 }); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	list, err := store.ListRepos(s.DB)
	if c, _ := LoadRepoConfig(s.DB, "/r7"); err != nil || len(list) != 20 || c.TimeoutMinutes != 8 {
		t.Fatalf("%d repos: %v", len(list), err)
	}
}

// A FIFO a worker leaves where a check file goes must not block Detect,
// which runs in the supervisor's tick.
func TestDetectFIFO(t *testing.T) {
	t.Cleanup(func() { lookPath = exec.LookPath })
	lookPath = func(f string) (string, error) { return f, nil }
	detect := func(name, dir string) {
		t.Helper()
		done := make(chan []string, 1)
		go func() { cmds, _, _ := Detect(dir); done <- cmds }()
		select {
		case cmds := <-done:
			if len(cmds) != 0 {
				t.Errorf("%s: %q", name, cmds)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: Detect blocked", name)
		}
	}
	for _, name := range []string{"Makefile", "package.json", "pyproject.toml"} {
		for _, writer := range []bool{false, true} {
			dir := t.TempDir()
			p := filepath.Join(dir, name)
			if err := syscall.Mkfifo(p, 0o644); err != nil {
				t.Fatal(err)
			}
			// With a writer, a read gets EAGAIN instead of EOF and waits.
			if writer {
				w, err := os.OpenFile(p, os.O_RDWR, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer w.Close()
			}
			detect(fmt.Sprintf("%s (writer %v)", name, writer), dir)
		}
	}
	// A sparse 1 TiB file must not be read whole.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Makefile"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(filepath.Join(dir, "Makefile"), 1<<40); err != nil {
		t.Fatal(err)
	}
	detect("sparse Makefile", dir)
}
