package devlane

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/venkata91/agent-kernel/internal/proc"
	"github.com/venkata91/agent-kernel/internal/store"
)

// DefaultCheckTimeout bounds one verification's checks, all commands together.
const DefaultCheckTimeout = 15 * time.Minute

// MaxTimeoutMinutes is the longest time limit a repo can set: a day.
const MaxTimeoutMinutes = 24 * 60

// RepoConfig is a repo's verification settings. They live in the kernel's
// repo registry, not in the repo, so a worker's commits never carry or change
// them.
type RepoConfig struct {
	Harness               string              `json:"harness,omitempty"`
	Model                 string              `json:"model,omitempty"`
	ReviewHarness         string              `json:"review_harness,omitempty"`
	ReviewModel           string              `json:"review_model,omitempty"`
	ReasoningEffort       string              `json:"reasoning_effort,omitempty"`
	ReviewReasoningEffort string              `json:"review_reasoning_effort,omitempty"`
	ReviewModels          []store.ReviewModel `json:"review_models,omitempty"`
	ReviewRounds          int                 `json:"review_rounds,omitempty"`
	Checks                []string            `json:"checks,omitempty"`    // nil: detect them
	NoChecks              bool                `json:"no_checks,omitempty"` // run none
	Review                bool                `json:"review,omitempty"`    // review every lane by default
	TimeoutMinutes        int                 `json:"timeout_minutes,omitempty"`
	Judge                 *JudgeConfig        `json:"judge,omitempty"`
	// NoFollow stops the kernel following PR lanes' PRs by default (see
	// Following); FollowRounds caps a PR's automatic fix rounds, 0 meaning
	// DefaultFollowRounds.
	NoFollow     bool `json:"no_follow,omitempty"`
	FollowRounds int  `json:"follow_rounds,omitempty"`
	// Account is the gh login the kernel's GitHub calls and git pushes and
	// fetches for this repo run as; "" for gh's active account. See
	// UseAccounts. It is the registry's account column, not in the JSON.
	Account string `json:"-"`
}

func (c RepoConfig) IsZero() bool {
	return c.Checks == nil && !c.NoChecks && !c.Review && c.TimeoutMinutes == 0 && c.Judge == nil && !c.NoFollow &&
		c.FollowRounds == 0 && c.Account == "" && c.Harness == "" && c.Model == "" &&
		c.ReviewHarness == "" && c.ReviewModel == "" && c.ReasoningEffort == "" && c.ReviewReasoningEffort == "" &&
		len(c.ReviewModels) == 0 && c.ReviewRounds == 0
}

// MaxFollowRounds is the fix rounds the kernel starts on one PR before it
// stops for the captain.
func (c RepoConfig) MaxFollowRounds() int {
	if c.FollowRounds > 0 {
		return c.FollowRounds
	}
	return DefaultFollowRounds
}

// LoadRepoConfig returns the settings of the repo whose checkout is at repo,
// zero if it isn't registered.
func LoadRepoConfig(q store.Q, repo string) (RepoConfig, error) {
	r, err := store.RepoAt(q, repo)
	if errors.Is(err, store.ErrNotFound) {
		return RepoConfig{}, nil
	}
	if err != nil {
		return RepoConfig{}, err
	}
	return ParseRepoConfig(r)
}

// ParseRepoConfig reads r's settings.
func ParseRepoConfig(r *store.Repo) (RepoConfig, error) {
	var c RepoConfig
	if err := json.Unmarshal([]byte(r.Config), &c); err != nil {
		return RepoConfig{}, fmt.Errorf("repo %s: bad settings in the registry: %w", r.Name, err)
	}
	c.Account = r.Account
	return c, nil
}

// SaveRepoConfig sets the settings of the repo at repo.
func SaveRepoConfig(s *store.Store, now int64, repo string, c RepoConfig) error {
	_, err := UpdateRepoConfig(s, now, repo, func(rc *RepoConfig) { *rc = c })
	return err
}

// SetRepoAccount sets the account of the registered repo at path, in q,
// which may be the registering transaction.
func SetRepoAccount(q store.Q, path, account string) error {
	if _, err := store.RepoAt(q, path); err != nil {
		return err
	}
	return store.SetRepoAccount(q, path, account)
}

// NotLaneWorktree refuses to register dir, a lane's worktree, as a repo:
// its settings are its lane's repo's, account included.
func NotLaneWorktree(q store.Q, dir string) error {
	of, err := store.ResolveRepo(q, dir)
	if err != nil || of.LaneRepo == "" {
		return err
	}
	return fmt.Errorf("%s is a lane's worktree of %s: change the settings of %s instead", dir, of.LaneRepo, of.LaneRepo)
}

// UpdateRepoConfig applies change to the settings of the repo at repo and
// saves them in one transaction, so two updates at once both land. A repo
// not yet registered is, under a name made from its directory.
func UpdateRepoConfig(s *store.Store, now int64, repo string, change func(*RepoConfig)) (RepoConfig, error) {
	return UpdateRepoConfigChecked(s, now, repo, func(c *RepoConfig) error {
		change(c)
		return nil
	})
}

// UpdateRepoConfigChecked validates and changes settings in the same transaction.
// A callback error rolls back both the settings and any implicit registration.
func UpdateRepoConfigChecked(s *store.Store, now int64, repo string, change func(*RepoConfig) error) (RepoConfig, error) {
	var c RepoConfig
	err := s.Tx(func(tx *sql.Tx) error {
		r, err := store.RepoAt(tx, repo)
		if errors.Is(err, store.ErrNotFound) {
			if err := NotLaneWorktree(tx, repo); err != nil {
				return err
			}
			name, err := store.FreeRepoName(tx, filepath.Base(repo))
			if err != nil {
				return err
			}
			origin, _, _ := Remotes(repo)
			r = &store.Repo{Name: name, Path: repo, Origin: origin, CreatedAt: now}
			if err := store.InsertRepo(tx, r); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		if c, err = ParseRepoConfig(r); err != nil {
			return err
		}
		if err := change(&c); err != nil {
			return err
		}
		if c.Account != r.Account {
			if err := store.SetRepoAccount(tx, repo, c.Account); err != nil {
				return err
			}
		}
		b, err := json.Marshal(c)
		if err != nil {
			return err
		}
		return store.SetRepoConfig(tx, repo, string(b))
	})
	return c, err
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
		p.Timeout = time.Duration(min(rc.TimeoutMinutes, MaxTimeoutMinutes)) * time.Minute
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

// makeRule matches a rule's targets: one or two colons, not an assignment
// (:=, ::=).
var makeRule = regexp.MustCompile(`(?m)^([A-Za-z0-9_.-]+(?:[ \t]+[A-Za-z0-9_.-]+)*)[ \t]*::?(?:[^=:]|$)`)

// readSmall returns up to max bytes of the regular file at path, or "". A
// worker can leave a FIFO where a file is expected, and a plain open of one
// blocks until something writes to it.
func readSmall(path string, limit int64) string {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ""
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	b, _ := io.ReadAll(io.LimitReader(f, limit))
	return string(b)
}

// Detect finds test and lint commands for common stacks at the top of dir. A
// Makefile with a test or lint target wins, since it is how the repo says to
// run them; otherwise Go, Node and Python are each checked. It returns the
// commands, the files they came from, and notes on stacks skipped because
// their tool is not on PATH.
func Detect(dir string) (cmds, found, notes []string) {
	// A FIFO under a marker's name would hang the command it picks.
	has := func(name string) bool {
		fi, err := os.Stat(filepath.Join(dir, name))
		return err == nil && fi.Mode().IsRegular()
	}
	read := func(name string) string { return readSmall(filepath.Join(dir, name), 1<<20) }
	use := func(file, tool string, c ...string) {
		if _, err := lookPath(tool); err != nil {
			notes = append(notes, fmt.Sprintf("%s found but %s is not on PATH, so it is not checked", file, tool))
			return
		}
		cmds, found = append(cmds, c...), append(found, file)
	}

	for _, mk := range []string{"GNUmakefile", "makefile", "Makefile"} {
		if _, err := os.Stat(filepath.Join(dir, mk)); err != nil {
			continue
		}
		// make reads the first of these that exists, whatever it is.
		if !has(mk) {
			break
		}
		var c []string
		for _, m := range makeRule.FindAllStringSubmatch(read(mk), -1) {
			for _, name := range strings.Fields(m[1]) {
				if t := "make " + name; (name == "test" || name == "lint") && !slices.Contains(c, t) {
					c = append(c, t)
				}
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
			test := pm + " test"
			if pm == "bun" {
				test = "bun run test" // bun test is bun's own runner, not the script
			}
			c = append(c, test)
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
		// The project's own environment when it has a runner for one, since a
		// bare pytest sees only what is installed for the supervisor.
		switch {
		case has("uv.lock"):
			use("pytest config and uv.lock", "uv", "uv run pytest -q")
		case has("poetry.lock"):
			use("pytest config and poetry.lock", "poetry", "poetry run pytest -q")
		default:
			use("pytest config", "pytest", "pytest -q")
		}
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
	// Missing is the program the command starts with when it exited 127 and
	// that program is not on PATH: not the worker's to fix.
	Missing string `json:"missing,omitempty"`
	Tail    string `json:"tail,omitempty"` // the end of the failed command's output
	Log     string `json:"log,omitempty"`
	Seconds int    `json:"seconds,omitempty"`
}

// Summary says in one line how the checks went and where the log is.
func (r CheckResult) Summary() string {
	switch {
	case r.Passed:
		return fmt.Sprintf("checks passed in %ds; log %s", r.Seconds, r.Log)
	case r.TimedOut:
		return fmt.Sprintf("checks timed out after %ds in `%s`; log %s", r.Seconds, r.Command, r.Log)
	case r.Missing != "":
		return fmt.Sprintf("check `%s` could not run: %s is not on the supervisor's PATH; log %s", r.Command, r.Missing, r.Log)
	}
	return fmt.Sprintf("check `%s` failed with exit %d; log %s", r.Command, r.Exit, r.Log)
}

// Feedback is what the worker is told when its checks fail.
func (r CheckResult) Feedback() string {
	what := fmt.Sprintf("`%s` failed with exit %d", r.Command, r.Exit)
	switch {
	case r.TimedOut:
		what = fmt.Sprintf("`%s` was still running when the checks' time limit ran out", r.Command)
	case r.Missing != "":
		what = fmt.Sprintf("`%s` could not run, since %s is not on the supervisor's PATH", r.Command, r.Missing)
	}
	return fmt.Sprintf("The kernel ran the repo's checks on your commits, and %s. The end of its output:\n\n%s\n\n"+
		"The full log is %s. Fix the cause, commit, and make sure the check passes before you report complete.",
		what, r.Tail, r.Log)
}

const (
	tailLines = 60
	tailBytes = 6 << 10
)

// CheckPID is the file in a run dir that names the process group of the
// check running there, so a supervisor that starts after a crash can stop it.
const CheckPID = "checks.pid"

// KillLeftoverChecks stops the process group recorded in pidPath, if it is
// still there, and removes the file.
func KillLeftoverChecks(pidPath string) {
	b, err := os.ReadFile(pidPath)
	if err != nil {
		return
	}
	f := strings.SplitN(strings.TrimSpace(string(b)), " ", 2)
	if pg, err := strconv.Atoi(f[0]); err == nil && pg > 1 && len(f) == 2 {
		// A live leader with another start time means the pid was reused. A
		// dead leader's id stays reserved while its group has members.
		if st := proc.StartTime(pg); st == "" || st == f[1] {
			syscall.Kill(-pg, syscall.SIGKILL)
		}
	}
	os.Remove(pidPath)
}

// RunChecks runs cmds one by one with /bin/sh in dir, stopping at the first
// failure, with all their output in logPath. Each command runs in a process
// group of its own, killed when the command ends, so nothing it started in
// the background outlives it, and killed with the command when it outlives
// timeout or ctx. It returns an error only when the checks could not be run
// at all, or ctx ended them.
func RunChecks(ctx context.Context, dir string, cmds []string, logPath string, timeout time.Duration) (res CheckResult, err error) {
	res.Log = logPath
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return res, err
	}
	pidPath := filepath.Join(filepath.Dir(logPath), CheckPID)
	KillLeftoverChecks(pidPath)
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
		off, err := f.Seek(0, io.SeekCurrent)
		if err != nil {
			return res, err
		}
		cmd := exec.CommandContext(tctx, "/bin/sh", "-c", c)
		cmd.Dir = dir
		// CI makes test runners exit instead of watching, and keeps colour
		// codes out of the output the worker reads.
		cmd.Env = env("CI=true", "NO_COLOR=1", "GIT_TERMINAL_PROMPT=0")
		// The file, not a pipe: Wait would otherwise wait on anything the
		// command left running that holds its output.
		cmd.Stdout, cmd.Stderr = f, f
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		if err := cmd.Start(); err != nil {
			return res, err
		}
		pg := cmd.Process.Pid
		os.WriteFile(pidPath, []byte(fmt.Sprintf("%d %s\n", pg, proc.StartTime(pg))), 0o600)
		err = cmd.Wait()
		syscall.Kill(-pg, syscall.SIGKILL)
		os.Remove(pidPath)
		if ctx.Err() != nil {
			fmt.Fprintf(f, "\n[stopped: the lane stopped verifying]\n")
			return res, ctx.Err()
		}
		if err == nil {
			fmt.Fprintf(f, "\n[exit 0]\n\n")
			continue
		}
		res.Command, res.Tail = c, fileTail(f, off)
		var ee *exec.ExitError
		switch {
		case tctx.Err() != nil:
			res.TimedOut, res.Exit = true, -1
			fmt.Fprintf(f, "\n[killed: the checks' time limit of %s ran out]\n", timeout)
		case errors.As(err, &ee):
			res.Exit = ee.ExitCode()
			if res.Exit == 127 {
				res.Missing = missingProgram(c)
			}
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

// missingProgram is the program c starts with if it is a bare name the shell
// cannot find, else "". A path is the repo's, so a missing one may be the worker's
// doing, and anything the shell must expand first is left alone.
func missingProgram(c string) string {
	for _, w := range strings.Fields(c) {
		if strings.ContainsAny(w, "$`'\"\\(){};|&<>*?[]~") {
			return ""
		}
		if strings.Contains(w, "=") { // FOO=1 before the program
			continue
		}
		if strings.Contains(w, "/") {
			return ""
		}
		// command -v knows the shell's builtins as well as PATH.
		probe := exec.Command("/bin/sh", "-c", `command -v "$1"`, "sh", w)
		probe.Env = env()
		if probe.Run() != nil {
			return w
		}
		return ""
	}
	return ""
}

// fileTail is the end of what f holds past off, as tailBuffer.lines gives it.
func fileTail(f *os.File, off int64) string {
	end, err := f.Seek(0, io.SeekCurrent)
	if err != nil || end <= off {
		return ""
	}
	from := max(off, end-2*tailBytes)
	b := make([]byte, end-from)
	n, _ := f.ReadAt(b, from)
	t := &tailBuffer{max: tailBytes}
	t.Write(b[:n])
	return t.lines(tailLines)
}

// RunLaneChecks runs cmds as RunChecks does in worktree w at commit head,
// then puts w back at head with nothing uncommitted: what the checks wrote
// (build output, caches the repo does not ignore) must not block or reach the
// delivery. The worker has exited, so nothing else writes there.
func RunLaneChecks(ctx context.Context, w Worktree, head string, cmds []string, logPath string, timeout time.Duration) (CheckResult, error) {
	// Checks cut off by a supervisor that died may have left w off head.
	if _, err := ResetTo(w, head); err != nil {
		return CheckResult{Log: logPath}, err
	}
	res, err := RunChecks(ctx, w.Dir, cmds, logPath, timeout)
	left, rerr := ResetTo(w, head)
	if left != "" {
		if f, ferr := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0); ferr == nil {
			fmt.Fprintf(f, "\n[the checks left %s; the kernel reset the worktree to %s]\n", left, head)
			f.Close()
		}
	}
	return res, errors.Join(err, rerr)
}

// ResetTo puts w at head with nothing uncommitted, and says what it undid.
func ResetTo(w Worktree, head string) (string, error) {
	left, derr := Dirty(w)
	cur, herr := Head(w)
	if derr != nil || herr != nil || (left == "" && cur == head) {
		return "", errors.Join(derr, herr)
	}
	if err := fetchLFS(context.Background(), w.Repo, head); err != nil {
		return "", err
	}
	if _, err := w.git("reset", "--hard", head); err != nil {
		return "", err
	}
	if _, err := w.git("clean", "-ffd"); err != nil {
		return "", err
	}
	what := "these changes:\n" + left
	if cur != head {
		what = "HEAD at " + cur
		if left != "" {
			what += " and these changes:\n" + left
		}
	}
	return what, nil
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
