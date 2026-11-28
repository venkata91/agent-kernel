package devlane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// DefaultCheckTimeout bounds one verification's checks, all commands together.
const DefaultCheckTimeout = 15 * time.Minute

// RepoConfig is a repo's verification settings. They live in AK_HOME, not in
// the repo, so they are the user's and no worker can change them.
type RepoConfig struct {
	Checks         []string `json:"checks,omitempty"`    // nil: detect them
	NoChecks       bool     `json:"no_checks,omitempty"` // run none
	Review         bool     `json:"review,omitempty"`    // review every lane by default
	TimeoutMinutes int      `json:"timeout_minutes,omitempty"`
}

func (c RepoConfig) IsZero() bool {
	return c.Checks == nil && !c.NoChecks && !c.Review && c.TimeoutMinutes == 0
}

// RepoConfigPath is the file holding every repo's RepoConfig, keyed by the
// repo's top-level path.
func RepoConfigPath(home string) string { return filepath.Join(home, "repos.json") }

// RepoConfigs reads every repo's settings. A missing file is no settings.
func RepoConfigs(home string) (map[string]RepoConfig, error) {
	b, err := os.ReadFile(RepoConfigPath(home))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]RepoConfig{}, nil
	}
	if err != nil {
		return nil, err
	}
	m := map[string]RepoConfig{}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", RepoConfigPath(home), err)
	}
	return m, nil
}

// LoadRepoConfig returns repo's settings, zero if it has none.
func LoadRepoConfig(home, repo string) (RepoConfig, error) {
	m, err := RepoConfigs(home)
	return m[repo], err
}

// SaveRepoConfig sets repo's settings; zero settings remove its entry. The
// file is replaced whole, so a reader never sees half of it.
func SaveRepoConfig(home, repo string, c RepoConfig) error {
	m, err := RepoConfigs(home)
	if err != nil {
		return err
	}
	if c.IsZero() {
		delete(m, repo)
	} else {
		m[repo] = c
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(home, "repos.json.*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), RepoConfigPath(home))
}

// LaneChecks are a lane's own check settings, which win over the repo's.
type LaneChecks struct {
	Checks   []string
	NoChecks bool
	Review   string // "on", "off", or "" for the repo's setting
}

// Plan is what verification runs for a lane, and why.
type Plan struct {
	Checks  []string
	Source  string   // where Checks came from
	Notes   []string // detected stacks skipped because their tool is missing
	Review  bool
	Timeout time.Duration
}

// Describe says in one line which checks run and why.
func (p Plan) Describe() string {
	s := "no checks (" + p.Source + ")"
	if len(p.Checks) > 0 {
		s = strings.Join(p.Checks, "; ") + " (" + p.Source + ")"
	}
	for _, n := range p.Notes {
		s += "; " + n
	}
	return s
}

// Resolve picks a lane's checks: the lane's own, else the repo's settings,
// else what Detect finds in dir. Review is on only when the lane or the repo
// asks for it.
func Resolve(rc RepoConfig, lc LaneChecks, dir string) Plan {
	p := Plan{Timeout: DefaultCheckTimeout, Review: rc.Review}
	if rc.TimeoutMinutes > 0 {
		p.Timeout = time.Duration(rc.TimeoutMinutes) * time.Minute
	}
	switch lc.Review {
	case "on":
		p.Review = true
	case "off":
		p.Review = false
	}
	switch {
	case lc.NoChecks:
		p.Source = "turned off for this lane"
	case len(lc.Checks) > 0:
		p.Checks, p.Source = lc.Checks, "set for this lane"
	case rc.NoChecks:
		p.Source = "turned off for this repo"
	case len(rc.Checks) > 0:
		p.Checks, p.Source = rc.Checks, "set for this repo"
	default:
		var found []string
		p.Checks, found, p.Notes = Detect(dir)
		p.Source = "none detected"
		if len(found) > 0 {
			p.Source = "detected from " + strings.Join(found, ", ")
		}
	}
	return p
}

var lookPath = exec.LookPath

var makeTarget = regexp.MustCompile(`(?m)^(test|lint)\s*:([^=]|$)`)

// Detect finds test and lint commands for common stacks at the top of dir. A
// Makefile with a test or lint target wins, since it is how the repo says to
// run them; otherwise Go, Node and Python are each checked. It returns the
// commands, the files they came from, and notes on stacks skipped because
// their tool is not on PATH.
func Detect(dir string) (cmds, found, notes []string) {
	has := func(name string) bool { _, err := os.Stat(filepath.Join(dir, name)); return err == nil }
	read := func(name string) string { b, _ := os.ReadFile(filepath.Join(dir, name)); return string(b) }
	use := func(file, tool string, c ...string) {
		if _, err := lookPath(tool); err != nil {
			notes = append(notes, fmt.Sprintf("%s found but %s is not on PATH, so it is not checked", file, tool))
			return
		}
		cmds, found = append(cmds, c...), append(found, file)
	}

	for _, mk := range []string{"GNUmakefile", "makefile", "Makefile"} {
		if !has(mk) {
			continue
		}
		var c []string
		for _, m := range makeTarget.FindAllStringSubmatch(read(mk), -1) {
			if t := "make " + m[1]; !slices.Contains(c, t) {
				c = append(c, t)
			}
		}
		if len(c) > 0 {
			use(mk, "make", c...)
			return cmds, found, notes
		}
		break
	}
	if has("go.mod") {
		use("go.mod", "go", "go vet ./...", "go test ./...")
	}
	if has("package.json") {
		var pkg struct {
			Scripts map[string]string `json:"scripts"`
		}
		json.Unmarshal([]byte(read("package.json")), &pkg)
		pm := "npm"
		switch {
		case has("pnpm-lock.yaml"):
			pm = "pnpm"
		case has("yarn.lock"):
			pm = "yarn"
		case has("bun.lock"), has("bun.lockb"):
			pm = "bun"
		}
		var c []string
		// npm init writes a test script that only fails.
		if t := pkg.Scripts["test"]; t != "" && !strings.Contains(t, "no test specified") {
			c = append(c, pm+" test")
		}
		if pkg.Scripts["lint"] != "" {
			c = append(c, pm+" run lint")
		}
		if len(c) > 0 {
			use("package.json", pm, c...)
		}
	}
	pyproject := read("pyproject.toml")
	switch {
	case has("pytest.ini"), has("conftest.py"), strings.Contains(pyproject, "[tool.pytest"),
		strings.Contains(read("setup.cfg"), "[tool:pytest]"), strings.Contains(read("tox.ini"), "[pytest]"):
		use("pytest config", "python3", "python3 -m pytest -q")
	}
	if has("ruff.toml") || has(".ruff.toml") || strings.Contains(pyproject, "[tool.ruff") {
		use("ruff config", "ruff", "ruff check .")
	}
	return cmds, found, notes
}

// CheckLog is the file in a run dir that holds the output of the checks run
// on that run's work.
const CheckLog = "checks.log"

// CheckResult is how one verification's checks went.
type CheckResult struct {
	Passed   bool   `json:"passed"`
	Command  string `json:"command,omitempty"` // the command that failed
	Exit     int    `json:"exit,omitempty"`
	TimedOut bool   `json:"timed_out,omitempty"`
	Tail     string `json:"tail,omitempty"` // the end of the failed command's output
	Log      string `json:"log,omitempty"`
	Seconds  int    `json:"seconds,omitempty"`
}

// Summary says in one line how the checks went and where the log is.
func (r CheckResult) Summary() string {
	switch {
	case r.Passed:
		return fmt.Sprintf("checks passed in %ds; log %s", r.Seconds, r.Log)
	case r.TimedOut:
		return fmt.Sprintf("checks timed out after %ds in `%s`; log %s", r.Seconds, r.Command, r.Log)
	}
	return fmt.Sprintf("check `%s` failed with exit %d; log %s", r.Command, r.Exit, r.Log)
}

// Feedback is what the worker is told when its checks fail.
func (r CheckResult) Feedback() string {
	what := fmt.Sprintf("`%s` failed with exit %d", r.Command, r.Exit)
	if r.TimedOut {
		what = fmt.Sprintf("`%s` was still running when the checks' time limit ran out", r.Command)
	}
	return fmt.Sprintf("The kernel ran the repo's checks on your commits, and %s. The end of its output:\n\n%s\n\n"+
		"The full log is %s. Fix the cause, commit, and make sure the check passes before you report complete.",
		what, r.Tail, r.Log)
}

const (
	tailLines = 60
	tailBytes = 6 << 10
)

// RunChecks runs cmds one by one with /bin/sh in dir, stopping at the first
// failure, with all their output in logPath. A command that outlives timeout,
// or ctx, is killed with its whole process group. It returns an error only
// when the checks could not be run at all, or ctx ended them.
func RunChecks(ctx context.Context, dir string, cmds []string, logPath string, timeout time.Duration) (res CheckResult, err error) {
	res.Log = logPath
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return res, err
	}
	f, err := os.Create(logPath)
	if err != nil {
		return res, err
	}
	defer f.Close()
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	defer func() { res.Seconds = int(time.Since(start).Seconds()) }()
	for _, c := range cmds {
		fmt.Fprintf(f, "$ %s\n", c)
		tail := &tailBuffer{max: tailBytes}
		w := io.MultiWriter(f, tail)
		cmd := exec.CommandContext(tctx, "/bin/sh", "-c", c)
		cmd.Dir = dir
		// CI makes test runners exit instead of watching, and keeps colour
		// codes out of the output the worker reads.
		cmd.Env = env("CI=true", "NO_COLOR=1", "GIT_TERMINAL_PROMPT=0")
		cmd.Stdout, cmd.Stderr = w, w
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		cmd.WaitDelay = 5 * time.Second
		err := cmd.Run()
		if ctx.Err() != nil {
			fmt.Fprintf(f, "\n[stopped: the lane stopped verifying]\n")
			return res, ctx.Err()
		}
		if err == nil {
			fmt.Fprintf(f, "\n[exit 0]\n\n")
			continue
		}
		res.Command, res.Tail = c, tail.lines(tailLines)
		var ee *exec.ExitError
		switch {
		case tctx.Err() != nil:
			res.TimedOut, res.Exit = true, -1
			fmt.Fprintf(f, "\n[killed: the checks' time limit of %s ran out]\n", timeout)
		case errors.As(err, &ee):
			res.Exit = ee.ExitCode()
			fmt.Fprintf(f, "\n[exit %d]\n", res.Exit)
		default:
			res.Exit = -1
			res.Tail = strings.TrimSpace(res.Tail + "\n" + err.Error())
			fmt.Fprintf(f, "\n[%v]\n", err)
		}
		return res, nil
	}
	res.Passed = true
	return res, nil
}

// RunLaneChecks runs cmds as RunChecks does in worktree wt, clean at commit
// head, then puts wt back at head with nothing uncommitted: what the checks
// wrote (build output, caches the repo does not ignore) must not block or
// reach the delivery. The worker has exited, so nothing else writes there.
func RunLaneChecks(ctx context.Context, wt, head string, cmds []string, logPath string, timeout time.Duration) (CheckResult, error) {
	res, err := RunChecks(ctx, wt, cmds, logPath, timeout)
	left, derr := Dirty(wt)
	cur, herr := Head(wt)
	if derr != nil || herr != nil || (left == "" && cur == head) {
		return res, errors.Join(err, derr, herr)
	}
	if _, rerr := git(wt, "reset", "--hard", head); rerr != nil {
		return res, errors.Join(err, rerr)
	}
	if _, rerr := git(wt, "clean", "-fd"); rerr != nil {
		return res, errors.Join(err, rerr)
	}
	if f, ferr := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0); ferr == nil {
		what := "these changes"
		if cur != head {
			what = "HEAD at " + cur + " and these changes"
		}
		fmt.Fprintf(f, "\n[the checks left %s; the kernel reset the worktree to %s:\n%s]\n", what, head, left)
		f.Close()
	}
	return res, err
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	max int
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > 2*t.max {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-t.max:]...)
	}
	return len(p), nil
}

// lines returns at most n trailing lines of at most max bytes in all.
func (t *tailBuffer) lines(n int) string {
	b := t.buf
	if cut := len(b) - t.max; cut > 0 {
		partial := b[cut-1] != '\n'
		b = b[cut:]
		if i := bytes.IndexByte(b, '\n'); partial && i >= 0 {
			b = b[i+1:]
		}
	}
	ls := strings.Split(strings.TrimRight(strings.ToValidUTF8(string(b), ""), " \t\r\n"), "\n")
	return strings.Join(ls[max(0, len(ls)-n):], "\n")
}
