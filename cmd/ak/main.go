// Command ak is the agent-kernel CLI: the supervisor, captain commands, and
// the worker-side entry points (worker, mcp, hook) that run inside sessions.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/adapter/agy"
	"github.com/venkata91/agent-kernel/internal/adapter/claude"
	"github.com/venkata91/agent-kernel/internal/adapter/copilot"
	"github.com/venkata91/agent-kernel/internal/adapter/term"
	"github.com/venkata91/agent-kernel/internal/captain"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/lock"
	"github.com/venkata91/agent-kernel/internal/session"
	"github.com/venkata91/agent-kernel/internal/skills"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/supervisor"
	"github.com/venkata91/agent-kernel/internal/worker"
)

const version = "0.1.0-dev"

const usage = `usage: ak <command> [flags] [args]

Captain:
  supervise [-harness H]    run the supervisor (holds the leader lock)
  submit -repo DIR [-base B] [-deliver pr|push|local|no-mistakes] [-check CMD]...
         [-harness H] [-model ID] [-effort LEVEL]
         [-review-harness H] [-review-model ID] [-review-effort LEVEL]
         [-no-checks] [-review|-no-review] [-follow on|off] TASK...
                            queue a coding task (TASK "-" reads stdin); -check
                            sets the commands that must pass before delivery,
                            -review adds a review by a fresh worker, -follow
                            on|off overrides the repo's setting for following
                            the PR until it merges
  submit -repo DIR -kind report TASK...
                            queue a question; the worker reports findings
                            and commits nothing
  status [-json]            list lanes
  show LANE                 lane detail: runs, questions, audit trail
  attention [-json]         what needs you now, and a cursor for -wait
  attention -wait [-since CURSOR] [-timeout D] [-json]
                            block until something new needs you
  catchup [-since T] [-keep-mark] [-json]
                            what landed, stopped and runs since your last
                            catch-up, and every open question; moves your mark
                            to now (-since: 3h, 2d, 09:00, 2026-11-28 09:00)
  mode [present|away|quiet] [-note TEXT]
                            show or set your presence: away keeps questions
                            parked for you; away and quiet both keep silent
                            workers out of the notify command and attention
                            -wait; leaving away prints the catch-up
  board [on|off]            show or set the board: a tmux session named ak on
                            your own tmux server with a read-only window per
                            live worker (tmux backend; off by default)
  skills pin [-repo URL] TAG
                            pin a tag of the skills pack workers load (default
                            repo: github.com/venkata91/software-factory-skills);
                            off until pinned, and a lane keeps the version it
                            first launched with
  skills show               the pinned skills version, or none
  skills unpin              clear the pin: lanes that launch from now on load
                            no skills pack, and launched lanes keep theirs
  scorecard [-since T] [-failures] [-json]
                            score the dev lanes by the skills version they
                            loaded: first passes, blocking findings, follow
                            rounds and questions per PR (lanes that reached
                            a PR only), rulings and undos. -failures lists
                            the lanes that went wrong, with a PR or not
  ruling undo ID            mark a worker's ruling (ak show lists them) undone;
                            the lane's change still holds it until you steer
                            or retry the lane
  answer LANE TEXT...       answer the lane's open question
  steer LANE TEXT...        send the lane's worker new instructions (TEXT "-"
                            reads stdin); a running worker is told at once
  pause|resume|cancel|retry LANE
  follow LANE [-off]        follow a done lane's PR until it merges: the worker
                            fixes review comments, failing checks and conflicts,
                            and the kernel cleans up after the merge; also
                            picks up a closed PR that was reopened; -off stops
  cleanup LANE              remove a finished lane's worktree and branch; refused
                            unless the work is safe: pushed to origin or in the
                            base branch (pr, push), merged into the base branch
                            (local); a followed PR is cleaned up once it merges
  discard LANE              delete the worktree and branch even if unlanded
                            (queued, parked or finished lanes; cancel a running one)
  redrive EVENT             requeue a dead event
  checks [-repo DIR] [-set CMD]... [-auto] [-off] [-timeout MIN] [-review on|off]
         [-review-harness H] [-review-model ID] [-review-effort LEVEL] [-follow on|off] [-follow-rounds N]
                            show or change the checks a repo's lanes run before
                            delivery, whether a fresh worker reviews them, and
                            whether the kernel follows their PRs (saved in
                            AK_HOME; default: detected checks, no review,
                            follow on with 5 fix rounds)
  lane-checks LANE [-set CMD]... [-auto] [-off] [-review on|off|repo]
         [-review-harness H] [-review-model ID] [-review-effort LEVEL]
                            change one lane's checks or review
  repo list|add|remove [flags] [NAME]
                            the repos submit -repo can name; ak repo -h says more
  memory list|add|confirm|forget|revise [flags] [args]
                            notes kept between tasks, which every worker's
                            brief carries; ak memory -h says more
  events [-status S] [-lane L] [-n N]
  mcp-captain [-no-autostart] [-session-backend B]
                            captain MCP server on stdio, for Claude Code or
                            Copilot CLI; starts a supervisor if none is running
  doctor [-live] [-json]    check this machine can run lanes, including whether
                            a worker would be logged in (-live sends a test prompt)
  version

Worker side (run by the kernel inside a session):
  worker progress|needs_decision|blocked|complete|fail|remember|ruling [flags]
  worker read               print and acknowledge the captain's messages
  mcp                       worker MCP server on stdio
  hook claude|copilot EVENT Claude Code or Copilot CLI hook entry point
  session-context           the plugin's SessionStart hook: prints the routing
                            rule and the user's notes as hook output

Environment: AK_HOME (default ~/.agent-kernel),
AK_CLAUDE (claude, or a launcher that execs it, such as maigent-claude; a launcher
picks and may update the claude it runs), AK_AGY (agy, for lanes submitted with
-harness agy; with the default, a supervisor that finds no agy on PATH runs
without it), AK_COPILOT (copilot, for -harness copilot, skipped the same way),
AK_GH, AK_ALLOW_UNVERIFIED=1,
AK_HARNESS (default harness, else claude-code), AK_MODEL (default model),
AK_COPILOT_MODEL, AK_CLAUDE_MODEL (per-harness model defaults),
AK_REASONING_EFFORT, AK_COPILOT_REASONING_EFFORT, AK_CLAUDE_REASONING_EFFORT,
AK_REVIEW_REASONING_EFFORT (review effort override),
AK_REVIEW_HARNESS, AK_REVIEW_MODEL (review defaults),
AK_MAX_LIVE (-max-live's default, else 20, also for a supervisor the MCP
server starts),
AK_SESSION_BACKEND (tmux or hc), AK_BOARD_SOCKET (the tmux -L socket the board
uses; default: your tmux server), AK_HC, AK_HC_SESSION, AK_HC_SOCKET,
AK_HC_ENV (NAME=VALUE,... added to hc calls only, e.g. a lab core's XDG dirs),
AK_PASS_ENV (extra variables workers get from the supervisor, e.g. "MAIGENT_*"),
AK_NOTIFY_CMD (a shell command the supervisor runs at most once per new attention
item, with the item as JSON on stdin; an item not yet sent when the supervisor
dies is not sent, but ak attention still lists it).
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	flush := func() {}
	switch cmd {
	case "status", "show", "attention", "events", "catchup", "mode", "board", "memory", "repo", "skills", "ruling", "scorecard":
		flush = cleanStdout()
	}
	var err error
	switch cmd {
	case "supervise":
		err = supervise(args)
	case "submit":
		err = submit(args)
	case "status":
		err = status(args)
	case "show":
		err = show(args)
	case "attention":
		err = attention(args)
	case "catchup":
		err = catchup(args)
	case "mode":
		err = mode(args)
	case "board":
		err = board(args)
	case "skills":
		err = skillsCmd(args)
	case "ruling":
		err = rulingCmd(args)
	case "scorecard":
		err = scorecard(args)
	case supervisor.CmdFollow:
		err = follow(args)
	case supervisor.CmdAnswer, supervisor.CmdPause, supervisor.CmdResume, supervisor.CmdCancel, supervisor.CmdRetry,
		supervisor.CmdCleanup, supervisor.CmdDiscard, supervisor.CmdRedrive, supervisor.CmdSteer:
		err = command(cmd, args)
	case "events":
		err = events(args)
	case "checks":
		err = repoChecks(args)
	case "lane-checks":
		err = laneChecks(args)
	case "memory":
		err = memoryCmd(args)
	case "repo":
		err = repoCmd(args)
	case "worker":
		err = workerCmd(args)
	case "mcp":
		err = mcpCmd()
	case "mcp-captain":
		err = mcpCaptain(args)
	case "hook":
		hook(args) // never fails the harness
	case "session-context":
		sessionContext(os.Stdin, os.Stdout) // never fails the session
	case "doctor":
		err = doctor(args)
	case "version":
		err = versionCmd()
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "ak: unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	flush()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ak:", clean(err.Error()))
		if errors.Is(err, worker.ErrStale) {
			os.Exit(3)
		}
		os.Exit(1)
	}
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// envMaxLive is -max-live's default. The supervisor the captain's MCP server
// starts inherits its environment, so this is how chat sets the cap.
func envMaxLive() (int, error) {
	v := os.Getenv("AK_MAX_LIVE")
	if v == "" {
		return supervisor.DefaultMaxLive, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return supervisor.DefaultMaxLive, fmt.Errorf("AK_MAX_LIVE: want a positive whole number, got %q", v)
	}
	return n, nil
}

func home() string {
	h := os.Getenv("AK_HOME")
	if h == "" {
		u, _ := os.UserHomeDir()
		h = filepath.Join(u, ".agent-kernel")
	}
	abs, err := filepath.Abs(h)
	if err != nil {
		return h
	}
	return abs
}

func openStore() (*store.Store, error) {
	h := home()
	if err := os.MkdirAll(h, 0o700); err != nil {
		return nil, err
	}
	return store.Open(supervisor.DBPath(h))
}

func now() int64 { return time.Now().Unix() }

// homeTag names the tmux socket and hc session private to one kernel home,
// since reconcile kills sessions on it that no run owns.
func homeTag(h string) string {
	sum := sha256.Sum256([]byte(h))
	return "ak-" + hex.EncodeToString(sum[:4])
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// hcEnv parses AK_HC_ENV, NAME=VALUE entries separated by commas or newlines,
// into the environment added to hc calls only. HC_* names are refused: the
// kernel pins hc's routing itself.
func hcEnv() (env, bad []string) {
	for _, kv := range strings.FieldsFunc(os.Getenv("AK_HC_ENV"), func(r rune) bool { return r == ',' || r == '\n' }) {
		kv = strings.TrimSpace(kv)
		if kv == "" {
			continue
		}
		if k, _, ok := strings.Cut(kv, "="); !ok || !envName.MatchString(k) || strings.HasPrefix(k, "HC_") {
			bad = append(bad, kv)
			continue
		}
		env = append(env, kv)
	}
	return env, bad
}

// backends are the session backends of a kernel home, by name. AK_HC_SESSION
// and AK_HC_SOCKET move hc terminals onto another core session; ownership
// stays with the home. AK_HC_ENV reaches hc and so a core it starts, such as
// a lab core's XDG dirs, without being in the supervisor's own environment.
func backends(h string) map[string]session.Backend {
	tag := homeTag(h)
	env, _ := hcEnv()
	return map[string]session.Backend{
		"tmux": session.Tmux{Socket: tag},
		"hc": session.Hc{Bin: envOr("AK_HC", "hc"), Session: envOr("AK_HC_SESSION", tag),
			Socket: os.Getenv("AK_HC_SOCKET"), Owner: tag, Env: env},
	}
}

// attach returns the command that attaches to r's session on the backend r
// was started on, and the keys that detach from it.
func attach(h string, r *store.Run) (cmd, detach string) {
	b := backends(h)[r.Backend]
	if b == nil {
		return "", ""
	}
	if r.Backend == "hc" {
		return b.Attach(r.SessionName), `Ctrl-\`
	}
	return b.Attach(r.SessionName), "Ctrl-b d"
}

func supervise(args []string) error {
	fs := flag.NewFlagSet("supervise", flag.ExitOnError)
	interval := fs.Duration("interval", 2*time.Second, "tick interval")
	defLive, envErr := envMaxLive()
	maxLive := fs.Int("max-live", defLive, fmt.Sprintf("lanes running at once (default $AK_MAX_LIVE, else %d)", supervisor.DefaultMaxLive))
	allow := fs.Bool("allow-unverified", os.Getenv("AK_ALLOW_UNVERIFIED") == "1", "launch harness versions outside the verified range")
	claudeBin := fs.String("claude", envOr("AK_CLAUDE", "claude"), "claude binary")
	harness := fs.String("harness", supervisor.DefaultHarness(), "default worker harness: claude-code, copilot or agy")
	agyBin := fs.String("agy", envOr("AK_AGY", "agy"), "agy binary, for lanes submitted with -harness agy; the default is skipped if not on PATH")
	copilotBin := fs.String("copilot", envOr("AK_COPILOT", "copilot"),
		"copilot binary, for lanes submitted with -harness copilot; the default is skipped if not on PATH")
	gh := fs.String("gh", envOr("AK_GH", "gh"), "gh binary")
	backend := fs.String("session-backend", envOr("AK_SESSION_BACKEND", "tmux"), "where new runs start: tmux or hc")
	passEnv := fs.String("pass-env", os.Getenv("AK_PASS_ENV"),
		"more variables (NAME or PREFIX*, comma separated) to pass to workers besides the Claude login set")
	notifyCmd := fs.String("notify-cmd", os.Getenv("AK_NOTIFY_CMD"),
		"shell command run at most once per new attention item, with the item as JSON on stdin")
	notifyTimeout := fs.Duration("notify-timeout", 10*time.Second, "how long -notify-cmd may run")
	deliverTimeout := fs.Duration("deliver-timeout", 5*time.Minute, "how long one delivery's git and gh calls may take, under the 10m event claim")
	prepTimeout := fs.Duration("prep-timeout", supervisor.DefaultPrepTimeout, "how long making one lane's worktree (fetches and checkout) may take")
	followEvery := fs.Duration("follow-every", 3*time.Minute, "how often the kernel reads each PR it follows")
	fs.Parse(args)
	explicit := false
	fs.Visit(func(f *flag.Flag) { explicit = explicit || f.Name == "max-live" })
	switch {
	case explicit && *maxLive < 1:
		return fmt.Errorf("-max-live: want a positive whole number, got %d", *maxLive)
	case !explicit && envErr != nil:
		return envErr
	}
	pass, bad := claude.PassPatterns(*passEnv)
	if len(bad) > 0 {
		return fmt.Errorf("-pass-env: not a variable name or PREFIX*: %s", strings.Join(bad, ", "))
	}
	agyPass, _ := agy.PassPatterns(*passEnv)
	copilotPass, _ := copilot.PassPatterns(*passEnv)

	if _, bad := hcEnv(); len(bad) > 0 {
		return fmt.Errorf("AK_HC_ENV: not NAME=VALUE, or an HC_* name: %s", strings.Join(bad, ", "))
	}

	h := home()
	bs := backends(h)
	if bs[*backend] == nil {
		return fmt.Errorf("unknown session backend %q (want tmux or hc)", *backend)
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if self, err = filepath.EvalSymlinks(self); err != nil {
		return err
	}
	bin, err := claude.ResolveBin(*claudeBin)
	if err != nil && (*harness == "claude-code" || *claudeBin != "claude") {
		return fmt.Errorf("claude binary: %w", err)
	}
	claudeFound := err == nil
	ad := &claude.Adapter{Backend: bs[*backend], Bin: bin, Pass: pass}
	for name, b := range bs {
		if name != *backend {
			ad.Others = append(ad.Others, b)
		}
	}
	var harnesses []adapter.Adapter
	agyPath, err := term.ResolveBin(*agyBin)
	switch {
	case err == nil:
		harnesses = append(harnesses, &agy.Adapter{Backend: ad.Backend, Others: ad.Others, Bin: agyPath, Pass: agyPass})
	case *agyBin != "agy" || *harness == "agy":
		return fmt.Errorf("agy binary: %w", err)
	}
	copilotPath, err := term.ResolveBin(*copilotBin)
	switch {
	case err == nil:
		harnesses = append(harnesses, &copilot.Adapter{Backend: ad.Backend, Others: ad.Others, Bin: copilotPath,
			Pass: copilotPass, Home: h})
	case *copilotBin != "copilot" || *harness == "copilot":
		return fmt.Errorf("copilot binary: %w", err)
	}
	var primary adapter.Adapter
	if claudeFound {
		harnesses = append(harnesses, ad)
	}
	var others []adapter.Adapter
	for _, a := range harnesses {
		if a.Name() == *harness {
			primary = a
		} else {
			others = append(others, a)
		}
	}
	if primary == nil {
		return fmt.Errorf("default harness %q is not available, choose claude-code, copilot or agy and install its binary", *harness)
	}
	harnesses = others
	sv, err := supervisor.Open(supervisor.Config{Home: h, AKBin: self, Backend: *backend, Adapter: primary,
		Harnesses: harnesses, Forge: devlane.GH{Bin: *gh}, MaxLive: *maxLive, AllowUnverified: *allow,
		NotifyCmd: *notifyCmd, NotifyTimeout: *notifyTimeout, DeliverTimeout: *deliverTimeout,
		PrepTimeout: *prepTimeout, Board: &session.Board{Socket: os.Getenv("AK_BOARD_SOCKET"), Private: homeTag(h)},
		FollowEvery: max(int64(followEvery.Seconds()), 1)})
	var held *lock.HeldError
	if errors.As(err, &held) && held.Owner != nil {
		return fmt.Errorf("another supervisor holds %s (pid %d on %s)", supervisor.LockPath(h), held.Owner.PID,
			held.Owner.Host)
	}
	if err != nil {
		return err
	}
	defer sv.Close()
	devlane.UseAccounts(sv.S.DB, *gh)
	where := "tmux -L " + homeTag(h)
	if hc, ok := ad.Backend.(session.Hc); ok {
		where = "hc session " + hc.Session
	}
	lanes := "lanes"
	if *maxLive == 1 {
		lanes = "lane"
	}
	fmt.Fprintf(os.Stderr, "ak: supervising %s (%s), up to %d live %s\n", h, where, *maxLive, lanes)
	fmt.Fprintf(os.Stderr, "ak: default harness: %s\n", primary.Name())
	if primary.Name() == "claude-code" && *claudeBin != "claude" {
		fmt.Fprintf(os.Stderr, "ak: workers start through %s\n", bin)
	}
	if primary.Name() == "claude-code" {
		switch names := ad.LoginEnvNames(); {
		case len(names) > 0:
			fmt.Fprintf(os.Stderr, "ak: workers get %s from this environment\n", strings.Join(names, " "))
		case *claudeBin == "claude":
			fmt.Fprintln(os.Stderr, "ak: no login variables in this environment; workers rely on a stored claude login")
		default:
			fmt.Fprintln(os.Stderr, "ak: no login variables in this environment; workers rely on the launcher or a stored claude login")
		}
	}
	for _, a := range harnesses {
		switch a := a.(type) {
		case *agy.Adapter:
			fmt.Fprintf(os.Stderr, "ak: lanes submitted with -harness agy start through %s\n", a.Bin)
		case *copilot.Adapter:
			fmt.Fprintf(os.Stderr, "ak: lanes submitted with -harness copilot start through %s\n", a.Bin)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return sv.Run(ctx, *interval)
}

func submit(args []string) error {
	fs := flag.NewFlagSet("submit", flag.ExitOnError)
	repo := fs.String("repo", ".", "a registered repo's name (ak repo list), or a checkout's path")
	base := fs.String("base", "", "base branch (default: origin's default)")
	title := fs.String("title", "", "PR title (default: first line of the task)")
	kind := fs.String("kind", "dev", "dev: change the code and deliver it; report: investigate or answer, ending with findings and no commit")
	deliver := fs.String("deliver", "", "dev lanes: pr (default): push and open a PR; push: push, no PR; local: push nothing, leave the branch to merge; no-mistakes: push to the repo's no-mistakes gate, whose pipeline reviews, tests, pushes and opens the PR")
	file := fs.String("f", "", "read the task from a file")
	var checks multi
	fs.Var(&checks, "check", "dev lanes: a command that must pass in the worktree before delivery (repeatable); default: the repo's saved checks, else detected ones")
	noChecks := fs.Bool("no-checks", false, "dev lanes: run no checks before delivery")
	review := fs.Bool("review", false, "dev lanes: a fresh worker reviews the change after its checks pass (default: the repo's setting)")
	noReview := fs.Bool("no-review", false, "dev lanes: no review, whatever the repo's setting")
	harness := fs.String("harness", "", "worker harness (default: repo, then AK_HARNESS, then claude-code)")
	model := fs.String("model", "", "worker model ID, passed unchanged (default: repo, then harness model environment)")
	effort := fs.String("effort", "", "worker reasoning effort, passed unchanged (default: repo, then harness effort environment)")
	reviewHarness := fs.String("review-harness", "", "reviewer harness (default: repo, then AK_REVIEW_HARNESS, then worker harness)")
	reviewModel := fs.String("review-model", "", "reviewer model ID (default: repo, then AK_REVIEW_MODEL, then harness model environment)")
	reviewEffort := fs.String("review-effort", "", "reviewer reasoning effort (default: repo, then AK_REVIEW_REASONING_EFFORT, then harness effort environment)")
	pr := fs.String("pr", "", "report lanes: a PR on the repo's origin to review, by number or URL; the kernel fetches its head and context for the worker")
	follow := fs.String("follow", "", "pr delivery: on or off, whether the kernel follows the PR until it merges (default: the repo's setting, else on)")
	wait := fs.Duration("wait", 30*time.Second, "how long to wait for the supervisor to accept it")
	fs.Parse(args)
	task := strings.Join(fs.Args(), " ")
	if *file != "" || task == "-" {
		src := os.Stdin
		if *file != "" {
			f, err := os.Open(*file)
			if err != nil {
				return err
			}
			defer f.Close()
			src = f
		}
		b, err := io.ReadAll(src)
		if err != nil {
			return err
		}
		task = string(b)
	}
	if _, _, err := supervisor.KindDelivery(*kind, *deliver); err != nil {
		return err
	}
	var rv string
	switch {
	case *review && *noReview:
		return errors.New("give -review or -no-review, not both")
	case *review:
		rv = supervisor.ReviewOn
	case *noReview:
		rv = supervisor.ReviewOff
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	n, err := supervisor.ParsePR(*pr, supervisor.RepoDir(s.DB, *repo))
	if err != nil {
		return err
	}
	cmd := supervisor.Command{Title: *title, Task: task, Repo: *repo, Base: *base, Kind: *kind, Delivery: *deliver,
		Checks: checks, NoChecks: *noChecks, Review: rv, Harness: *harness, PR: n, Follow: *follow,
		Model: *model, ReviewHarness: *reviewHarness, ReviewModel: *reviewModel,
		ReasoningEffort: *effort, ReviewReasoningEffort: *reviewEffort}
	gh := envOr("AK_GH", "gh")
	if err := supervisor.CheckAccount(s.DB, gh, cmd); err != nil {
		return err
	}
	id, ev, err := supervisor.Submit(s, now(), gh, cmd)
	if err != nil {
		return err
	}
	fmt.Println(id)
	return waitEvent(s, ev, *wait)
}

// command sends a captain command and waits for the supervisor's verdict.
func command(kind string, args []string) error {
	fs := flag.NewFlagSet(kind, flag.ExitOnError)
	wait := fs.Duration("wait", 60*time.Second, "how long to wait for the result")
	fs.Parse(args)
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: ak %s %s", kind, map[bool]string{true: "EVENT", false: "LANE"}[kind == supervisor.CmdRedrive])
	}
	var c supervisor.Command
	laneID := fs.Arg(0)
	switch kind {
	case supervisor.CmdAnswer:
		c.Answer = strings.Join(fs.Args()[1:], " ")
	case supervisor.CmdSteer:
		c.Text = strings.Join(fs.Args()[1:], " ")
		if c.Text == "-" {
			b, err := io.ReadAll(os.Stdin)
			if err != nil {
				return err
			}
			c.Text = string(b)
		}
		if strings.TrimSpace(c.Text) == "" {
			return errors.New("usage: ak steer LANE TEXT... (TEXT \"-\" reads stdin)")
		}
	case supervisor.CmdRedrive:
		id, err := strconv.ParseInt(fs.Arg(0), 10, 64)
		if err != nil {
			return fmt.Errorf("bad event id %q", fs.Arg(0))
		}
		c.Event, laneID = id, ""
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	ev, err := supervisor.Send(s, now(), kind, laneID, c)
	if err != nil {
		return err
	}
	return waitEvent(s, ev, *wait)
}

// follow starts or stops following a lane's PR.
func follow(args []string) error {
	fs := flag.NewFlagSet("follow", flag.ExitOnError)
	off := fs.Bool("off", false, "stop following the lane's PR")
	wait := fs.Duration("wait", 60*time.Second, "how long to wait for the result")
	var laneID string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		laneID, args = args[0], args[1:]
	}
	fs.Parse(args)
	if laneID == "" && fs.NArg() == 1 {
		laneID = fs.Arg(0)
	} else if fs.NArg() > 0 || laneID == "" {
		return errors.New("usage: ak follow LANE [-off]")
	}
	c := supervisor.Command{Follow: devlane.FollowOn}
	if *off {
		c.Follow = devlane.FollowOff
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	ev, err := supervisor.Send(s, now(), supervisor.CmdFollow, laneID, c)
	if err != nil {
		return err
	}
	return waitEvent(s, ev, *wait)
}

func repoChecks(args []string) error {
	fs := flag.NewFlagSet("checks", flag.ExitOnError)
	repo := fs.String("repo", ".", "repository checkout")
	var set multi
	fs.Var(&set, "set", "a command every lane must pass before delivery (repeatable); replaces detection")
	auto := fs.Bool("auto", false, "drop the saved commands and the off switch: detect checks again")
	off := fs.Bool("off", false, "run no checks for this repo's lanes")
	timeout := fs.Int("timeout", 0, "time limit in minutes for all the checks of one verification (default 15)")
	review := fs.String("review", "", "on: a fresh worker reviews each lane's change after its checks pass; off: no review unless a lane asks")
	reviewHarness := fs.String("review-harness", "", "default reviewer harness (empty clears the default)")
	reviewModel := fs.String("review-model", "", "default reviewer model ID (empty clears the default)")
	reviewEffort := fs.String("review-effort", "", "default reviewer reasoning effort (empty clears the default)")
	follow := fs.String("follow", "", "on: follow each PR the kernel opens until it merges or closes; off: stop at the open PR unless a lane asks")
	rounds := fs.Int("follow-rounds", 0, "how many fix rounds the kernel sends the worker on for one followed PR (default 5)")
	fs.Parse(args)
	if fs.NArg() > 0 {
		return errors.New("usage: ak checks [-repo DIR] [-set CMD]... [-auto] [-off] [-timeout MIN] [-review on|off] " +
			"[-follow on|off] [-follow-rounds N]")
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	ch := captain.RepoChange{Checks: set, Auto: *auto, Off: *off, TimeoutMinutes: *timeout,
		Review: *review, Follow: *follow, FollowRounds: *rounds}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "review-harness":
			ch.ReviewHarness = reviewHarness
		case "review-model":
			ch.ReviewModel = reviewModel
		case "review-effort":
			ch.ReviewReasoningEffort = reviewEffort
		}
	})
	out, err := captain.RepoChecks(s, home(), now(), *repo, ch)
	if err != nil {
		return err
	}
	fmt.Print(captain.ForCLI(out))
	return nil
}

func laneChecks(args []string) error {
	fs := flag.NewFlagSet("lane-checks", flag.ExitOnError)
	var set multi
	fs.Var(&set, "set", "a command the lane must pass before delivery (repeatable)")
	auto := fs.Bool("auto", false, "drop the lane's own setting: the repo's saved checks, else detected ones")
	off := fs.Bool("off", false, "run no checks for this lane")
	review := fs.String("review", "", "on or off: review this lane's change by a fresh worker, or not; repo: the repo's setting")
	reviewHarness := fs.String("review-harness", "", "reviewer harness (empty clears the override)")
	reviewModel := fs.String("review-model", "", "reviewer model ID (empty clears the override)")
	reviewEffort := fs.String("review-effort", "", "reviewer reasoning effort (empty clears the override)")
	wait := fs.Duration("wait", 60*time.Second, "how long to wait for the result")
	// The lane may come before or after the flags.
	var laneID string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		laneID, args = args[0], args[1:]
	}
	fs.Parse(args)
	if laneID == "" && fs.NArg() == 1 {
		laneID = fs.Arg(0)
	} else if fs.NArg() > 0 || laneID == "" {
		return errors.New("usage: ak lane-checks LANE [-set CMD]... [-auto] [-off] [-review on|off|repo]")
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	if _, err := store.GetLane(s.DB, laneID); err != nil {
		return fmt.Errorf("lane %s: %w", laneID, err)
	}
	c := supervisor.Command{Checks: set, NoChecks: *off, Auto: *auto, Review: *review,
		ReviewHarness: *reviewHarness, ReviewModel: *reviewModel, ReviewReasoningEffort: *reviewEffort}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "review-harness":
			c.ReviewHarnessSet = true
		case "review-model":
			c.ReviewModelSet = true
		case "review-effort":
			c.ReviewReasoningEffortSet = true
		}
	})
	ev, err := supervisor.Send(s, now(), supervisor.CmdSetChecks, laneID, c)
	if err != nil {
		return err
	}
	return waitEvent(s, ev, *wait)
}

func waitEvent(s *store.Store, id int64, timeout time.Duration) error {
	if captain.Leader(home()) == nil {
		fmt.Fprintf(os.Stderr, "ak: no supervisor is running; event %d waits for `ak supervise`\n", id)
		return nil
	}
	v, err := captain.Await(s, id, timeout)
	if err != nil {
		return err
	}
	switch v.Status {
	case "done":
		fmt.Println(clean(v.Result))
		return nil
	case "rejected":
		return errors.New("rejected: " + v.Result)
	case "dead":
		return fmt.Errorf("event %d is dead: %s", id, v.LastError)
	}
	fmt.Fprintf(os.Stderr, "ak: event %d still %s (last error: %s)\n", id, v.Status, clean(v.LastError))
	return nil
}

func status(args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "print JSON")
	fs.Parse(args)
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	views, err := supervisor.Status(s, now(), supervisor.DefaultBusyStale)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(views)
	}
	fmt.Println(captain.SupervisorLine(home()))
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "LANE\tSTATE\tDELIVERY\tACTIVITY\tTITLE\tNOTE")
	for _, v := range views {
		st := v.State
		if v.ParkedReason != "" {
			st += "/" + v.ParkedReason
		}
		note, delivery := v.PRURL, v.Delivery
		if v.Pack == lane.KindReport {
			delivery = "report"
		}
		if v.Report != "" {
			note = supervisor.ReportHeading(&v.Lane) + ": " + v.Report
		} else if note == "" && v.State == string(lane.Done) && v.WorktreeState == "present" {
			note = "ready: " + devlane.Ready(&v.Lane)
		}
		if len(v.Questions) > 0 {
			note = "question: " + v.Questions[0].Question
		} else if len(v.Unread) > 0 && v.State != string(lane.Done) { // a done lane's deliverable wins; attention lists the message
			note = "unread message: " + v.Unread[0].Text
		} else if len(v.Dead) > 0 {
			e := v.Dead[0]
			note = fmt.Sprintf("event %d dead, ak redrive %d: %s", e.ID, e.ID, e.LastError)
		} else if note == "" {
			note = v.OutcomeReason
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", v.ID, st, delivery, v.Activity, clip(v.Title, 40), clip(note, 60))
	}
	return w.Flush()
}

func clip(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > n {
		return strings.ToValidUTF8(s[:n-3], "") + "..."
	}
	return s
}

func show(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: ak show LANE")
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	l, err := store.GetLane(s.DB, args[0])
	if err != nil {
		return fmt.Errorf("lane %s: %w", args[0], err)
	}
	st := l.State
	if l.ParkedReason != "" {
		st += "/" + l.ParkedReason
	}
	delivery := l.Delivery
	if l.Pack == lane.KindReport {
		delivery = "none (a report lane)"
	}
	fmt.Printf("lane      %s (%s)\ntitle     %s\nrepo      %s onto %s\nbranch    %s\nworktree  %s (%s)\ndelivery  %s\n",
		l.ID, st, l.Title, l.Repo, l.BaseBranch, l.Branch, l.Worktree, l.WorktreeState, delivery)
	if rc, err := devlane.LoadRepoConfig(s.DB, l.Repo); err == nil && rc.Account != "" {
		fmt.Printf("account   %s (github)\n", rc.Account)
	}
	fmt.Printf("skills    %s\n", skills.Short(l.Skills))
	if l.State == string(lane.Done) && l.WorktreeState == "present" && l.Report == "" && l.Delivery != devlane.DeliverPR {
		fmt.Printf("ready     %s\n", devlane.Ready(l))
		if l.Delivery == devlane.DeliverLocal {
			fmt.Printf("land      %s; then ak cleanup %s (the kernel never merges)\n", devlane.LandLocal(l), l.ID)
		}
	}
	if l.Pack == lane.KindDev {
		fmt.Printf("checks    %s\n", supervisor.ChecksText(s.DB, l))
	}
	for _, kv := range [][2]string{{"pr", l.PRURL}, {"following", supervisor.FollowText(s.DB, l)},
		{"reason", l.OutcomeReason}, {"feedback", l.Feedback}} {
		if kv[1] != "" {
			fmt.Printf("%-9s %s\n", kv[0], kv[1])
		}
	}
	dead, err := store.ListEvents(s.DB, "dead", l.ID, 5)
	if err != nil {
		return err
	}
	for _, e := range dead {
		fmt.Printf("dead      %s; fix the cause, then ak redrive %d\n", supervisor.DeadText(&e), e.ID)
	}
	if l.Report != "" {
		fmt.Printf("\n%s:\n%s\n", supervisor.ReportHeading(l), l.Report)
	}
	runs, err := store.LaneRuns(s.DB, l.ID)
	if err != nil {
		return err
	}
	if p := supervisor.LastCheckLog(home(), runs); p != "" {
		fmt.Printf("checks log %s\n", p)
	}
	if len(runs) > 0 {
		fmt.Println("\nruns:")
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		for _, r := range runs {
			act := supervisor.Activity(&r, now(), supervisor.DefaultBusyStale)
			fmt.Fprintf(w, "  #%d\t%s\tpid %d\t%s\t%s %s\t%s\n", r.Incarnation, r.Phase, r.PID, r.SessionName, r.Adapter,
				r.AdapterVersion, firstOf(r.EndCause, act))
		}
		w.Flush()
		if last := runs[len(runs)-1]; last.Phase != store.PhaseExited {
			if cmd, _ := attach(home(), &last); cmd != "" {
				fmt.Printf("  attach: %s\n", cmd)
			}
		}
		if r, path, screen := supervisor.LastScreen(home(), runs); r != nil {
			fmt.Printf("\nscreen when the kernel stopped run #%d (%s):\n", r.Incarnation, path)
			for _, line := range strings.Split(supervisor.ScreenTail(screen, 15), "\n") {
				fmt.Printf("  | %s\n", line)
			}
		}
	}
	qs, err := store.Decisions(s.DB, l.ID, false)
	if err != nil {
		return err
	}
	for _, d := range qs {
		fmt.Printf("\nquestion %d (%s): %s\n", d.ID, d.Status, d.Question)
		for _, o := range d.Options {
			fmt.Printf("  - %s\n", o)
		}
		if d.Recommendation != "" {
			fmt.Printf("  recommended: %s\n", d.Recommendation)
		}
		if d.Answer != "" {
			fmt.Printf("  answer: %s\n", d.Answer)
		}
	}
	ms, err := store.Messages(s.DB, l.ID, false)
	if err != nil {
		return err
	}
	for _, m := range ms {
		fmt.Printf("\nmessage %d (%s", m.Seq, m.State())
		if m.Via != "" {
			fmt.Printf(" via %s, run %d, %d doorbell(s)", m.Via, m.RunID, m.Rings)
		}
		fmt.Printf("):\n  %s\n", strings.ReplaceAll(m.Text, "\n", "\n  "))
	}
	cs := &captain.Service{S: s, Home: home(), CLI: true}
	notes, err := cs.LaneNotes(l.ID)
	if err != nil {
		return err
	}
	fmt.Print(notes)
	rulings, err := cs.LaneRulings(l.ID)
	if err != nil {
		return err
	}
	fmt.Print(rulings)
	audit, err := store.AuditLog(s.DB, l.ID, 30)
	if err != nil {
		return err
	}
	fmt.Println("\naudit:")
	for i := len(audit) - 1; i >= 0; i-- {
		a := audit[i]
		move := a.After
		if a.Before != a.After {
			move = a.Before + " -> " + a.After
		}
		fmt.Printf("  %s  %-8s %-20s %-22s %s\n", time.Unix(a.At, 0).Format("15:04:05"), a.Actor, a.Action, move,
			clip(a.Detail, 80))
	}
	return nil
}

// attention lists what needs the captain, or with -wait blocks until an item
// newer than -since appears. Each answer ends with the cursor for the next
// -wait.
func attention(args []string) error {
	fs := flag.NewFlagSet("attention", flag.ExitOnError)
	wait := fs.Bool("wait", false, "block until something new needs you")
	since := fs.Int64("since", 0, "with -wait: only items after this cursor (0: every open item the supervisor recorded; a paused lane is never one)")
	timeout := fs.Duration("timeout", 10*time.Minute, "with -wait: give up after this long")
	asJSON := fs.Bool("json", false, "print JSON")
	fs.Parse(args)
	var err error
	fs.Visit(func(f *flag.Flag) {
		if !*wait && (f.Name == "since" || f.Name == "timeout") {
			err = fmt.Errorf("-%s needs -wait", f.Name)
		}
	})
	if err != nil {
		return err
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	svc := &captain.Service{S: s, Home: home()}
	var items []supervisor.AttentionItem
	var cursor int64
	if *wait {
		if captain.Leader(home()) == nil {
			return errors.New("no supervisor is running, so nothing new will be recorded; start one with `ak supervise`")
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		if items, cursor, err = svc.WaitNew(ctx, *since, *timeout); err != nil {
			return err
		}
	} else {
		if cursor, err = store.MaxAttention(s.DB); err != nil {
			return err
		}
		if items, _, err = supervisor.Attention(s, now(), supervisor.DefaultBusyStale); err != nil {
			return err
		}
	}
	if *asJSON {
		out := struct {
			Cursor int64             `json:"cursor"`
			Items  []supervisor.Note `json:"items"`
		}{cursor, []supervisor.Note{}}
		for _, it := range items {
			n := svc.Note(it)
			n.Next = captain.ForCLI(n.Next)
			out.Items = append(out.Items, n)
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	var text string
	if *wait {
		text, err = svc.FormatNew(items, *timeout)
	} else {
		text, err = svc.Attention()
	}
	if err != nil {
		return err
	}
	fmt.Print(captain.ForCLI(text))
	if !*wait && captain.Leader(home()) == nil {
		fmt.Println("\nno supervisor is running, so nothing new will be recorded; `ak supervise` starts one.")
		return nil
	}
	fmt.Printf("\ncursor %d: `ak attention -wait -since %d` waits for anything newer.\n", cursor, cursor)
	return nil
}

func catchup(args []string) error {
	fs := flag.NewFlagSet("catchup", flag.ExitOnError)
	since := fs.String("since", "", "start here instead of your last catch-up: 3h, 2d, 09:00, 2026-11-28, 2026-11-28 09:00 or RFC 3339")
	keep := fs.Bool("keep-mark", false, "don't move your last-seen mark to now")
	asJSON := fs.Bool("json", false, "print JSON")
	fs.Parse(args)
	if fs.NArg() > 0 {
		return errors.New("usage: ak catchup [-since T] [-keep-mark] [-json]")
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	svc := &captain.Service{S: s, Home: home()}
	if !*asJSON {
		text, err := svc.CatchUpText(*since, *keep)
		if err != nil {
			return err
		}
		fmt.Print(captain.ForCLI(text))
		return nil
	}
	b, err := svc.CatchUp(*since, *keep)
	if err != nil {
		return err
	}
	b.ForJSON()
	for _, items := range [][]captain.BriefItem{b.Landed, b.Stopped, b.Questions, b.Open, b.Running, b.Answered} {
		for i := range items {
			items[i].Next = captain.ForCLI(items[i].Next)
		}
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(b)
}

func mode(args []string) error {
	fs := flag.NewFlagSet("mode", flag.ExitOnError)
	note := fs.String("note", "", "with away: your own words on how to answer specific questions while away")
	// The mode may come before or after -note.
	var m string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		m, args = args[0], args[1:]
	}
	fs.Parse(args)
	if m == "" && fs.NArg() > 0 {
		m = fs.Arg(0)
		args = fs.Args()[1:]
	} else {
		args = fs.Args()
	}
	if len(args) > 0 || (m == "" && *note != "") {
		return errors.New("usage: ak mode [present|away|quiet] [-note TEXT]")
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	text, err := (&captain.Service{S: s, Home: home()}).SetMode(m, *note)
	if err != nil {
		return err
	}
	fmt.Print(captain.ForCLI(text))
	return nil
}

func board(args []string) error {
	if len(args) > 1 || (len(args) == 1 && strings.HasPrefix(args[0], "-")) {
		return errors.New("usage: ak board [on|off]")
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	text, err := (&captain.Service{S: s, Home: home()}).SetBoard(strings.Join(args, ""))
	if err != nil {
		return err
	}
	fmt.Print(captain.ForCLI(text))
	return nil
}

const skillsUsage = "usage: ak skills pin [-repo URL] TAG | ak skills show | ak skills unpin"

func skillsCmd(args []string) error {
	if len(args) == 0 {
		return errors.New(skillsUsage)
	}
	fs := flag.NewFlagSet("skills "+args[0], flag.ExitOnError)
	repo := fs.String("repo", "", "the skills repo's git URL (default "+skills.DefaultRepo+")")
	sub, rest := args[0], args[1:]
	// The tag may come before or after -repo.
	var tag string
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		tag, rest = rest[0], rest[1:]
	}
	fs.Parse(rest)
	if tag == "" && fs.NArg() > 0 {
		tag, rest = fs.Arg(0), fs.Args()[1:]
	} else {
		rest = fs.Args()
	}
	switch {
	case sub == "show" && tag == "" && *repo == "":
	case (sub == "pin" && tag != "" || sub == "unpin" && tag == "" && *repo == "") && len(rest) == 0:
		if os.Getenv("AK_TOKEN") != "" {
			return errors.New("ak skills " + sub + " changes the skills every new worker loads, at the user's word, " +
				"and this is a worker run (AK_TOKEN is set)")
		}
	default:
		return errors.New(skillsUsage)
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	c := &captain.Service{S: s, Home: home()}
	var text string
	if sub == "unpin" {
		text, err = c.UnpinSkills()
	} else {
		text, err = c.PinSkills(tag, *repo)
	}
	if err != nil {
		return err
	}
	fmt.Print(captain.ForCLI(text))
	return nil
}

func scorecard(args []string) error {
	fs := flag.NewFlagSet("scorecard", flag.ExitOnError)
	since := fs.String("since", "", "score only lanes created since: 3h, 2d, 09:00, 2026-11-28, 2026-11-28 09:00 or RFC 3339 (default: all time)")
	failures := fs.Bool("failures", false, "also list the lanes that went wrong, with their findings, questions and undone rulings")
	asJSON := fs.Bool("json", false, "print JSON")
	fs.Parse(args)
	if fs.NArg() > 0 {
		return errors.New("usage: ak scorecard [-since T] [-failures] [-json]")
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	svc := &captain.Service{S: s, Home: home(), CLI: true}
	if !*asJSON {
		text, err := svc.ScorecardText(*since, *failures)
		if err != nil {
			return err
		}
		fmt.Print(text)
		return nil
	}
	sc, err := svc.Scorecard(*since, *failures)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(sc)
}

const rulingUsage = "usage: ak ruling undo ID"

func rulingCmd(args []string) error {
	if len(args) != 2 || args[0] != "undo" {
		return errors.New(rulingUsage)
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(args[1], "#"), 10, 64)
	if err != nil {
		return errors.New(rulingUsage)
	}
	if os.Getenv("AK_TOKEN") != "" {
		return errors.New("ak ruling undo records the user's word that a worker's call was wrong, " +
			"and this is a worker run (AK_TOKEN is set)")
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	text, err := (&captain.Service{S: s, Home: home(), CLI: true}).UndoRuling(id)
	if err != nil {
		return errors.New(captain.ForCLI(err.Error()))
	}
	fmt.Print(text)
	return nil
}

func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func events(args []string) error {
	fs := flag.NewFlagSet("events", flag.ExitOnError)
	st := fs.String("status", "", "pending, claimed, done or dead")
	laneID := fs.String("lane", "", "only this lane")
	n := fs.Int("n", 30, "how many, newest first")
	fs.Parse(args)
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	evs, err := store.ListEvents(s.DB, *st, *laneID, *n)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tSTATUS\tTYPE\tLANE\tRUN\tTRIES\tRESULT")
	for _, e := range evs {
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%d\t%d\t%s\n", e.ID, e.Status, e.Type, e.LaneID, e.RunID, e.Attempts,
			clip(firstOf(e.Result, e.LastError), 70))
	}
	return w.Flush()
}

const memoryUsage = `usage: ak memory COMMAND [flags] [args]

Notes agent-kernel keeps between tasks, outside any repo. Every worker's brief
carries the user's notes and its repo's notes; workers save repo notes as
unreviewed until the user confirms them.
  list [-repo DIR|KEY] [-archived]
                            the user's notes and a line per repo, or one repo's
                            notes in full, unreviewed ones included
  add [-repo DIR|KEY] [-tier T] [-until TEXT] TEXT...
                            save a note about the user (every repo) or, with
                            -repo, about one repo
  confirm [-tier T] ID...   keep a worker's note, or confirm a note still holds
  forget [-reason TEXT] ID...
                            archive notes; nothing is deleted
  revise [-tier T] [-until TEXT] ID[,ID...] TEXT...
                            replace notes with one: correct one, or merge several

Tiers: pinned never ages (the default for user notes); aging is archived after
90 days unconfirmed (the default for repo notes); perishable is for a fact that
stops holding at a known point, given with -until, and is archived 7 days after
it was saved, confirmed or used. The kernel doesn't check -until: it's a label.
`

// memoryFlags are the flags each memory command takes.
var memoryFlags = map[string][]string{
	"list": {"repo", "archived"}, "add": {"repo", "tier", "until"}, "confirm": {"tier"}, "forget": {"reason"},
	"revise": {"tier", "until"},
}

func memoryCmd(args []string) error {
	if len(args) < 1 {
		return errors.New(strings.TrimSuffix(memoryUsage, "\n"))
	}
	sub, args := args[0], args[1:]
	switch sub {
	case "-h", "-help", "--help", "help":
		fmt.Print(memoryUsage)
		return nil
	}
	allowed, ok := memoryFlags[sub]
	if !ok {
		return fmt.Errorf("unknown memory command %q\n\n%s", sub, strings.TrimSuffix(memoryUsage, "\n"))
	}
	fs := flag.NewFlagSet("memory "+sub, flag.ExitOnError)
	repo := fs.String("repo", "", "a local checkout's path, or a repo key ak memory list shows")
	tier := fs.String("tier", "", "pinned, aging or perishable")
	until := fs.String("until", "", "for a perishable note: when it stops holding, such as \"PR 42 merges\"; a label the kernel doesn't check")
	reason := fs.String("reason", "", "why, kept with the archived notes")
	archived := fs.Bool("archived", false, "also list archived notes, newest first")
	fs.Parse(args)
	var err error
	fs.Visit(func(f *flag.Flag) {
		if !slices.Contains(allowed, f.Name) {
			err = fmt.Errorf("-%s does not apply to ak memory %s", f.Name, sub)
		}
	})
	if err != nil {
		return err
	}
	if sub != "list" && os.Getenv("AK_TOKEN") != "" {
		return fmt.Errorf("ak memory %s changes notes at the user's word, and this is a worker run (AK_TOKEN is set). "+
			"Save what you learned with remember instead", sub)
	}
	rest := fs.Args()
	// flag stops at the first argument that isn't one, so a flag after the
	// text would end up in the note. After --, the text is taken as is.
	for _, a := range rest {
		if len(args) > len(rest) && args[len(args)-len(rest)-1] == "--" {
			break
		}
		if name, _, _ := strings.Cut(strings.TrimLeft(a, "-"), "="); strings.HasPrefix(a, "-") && fs.Lookup(name) != nil {
			return fmt.Errorf("%s comes after the text; put flags first: ak memory %s [flags] ...", a, sub)
		}
	}
	text := strings.Join(rest, " ")
	var ids []int64
	switch sub {
	case "list":
		if len(rest) > 0 {
			return errors.New("usage: ak memory list [-repo DIR|KEY] [-archived]")
		}
	case "add":
		if text == "" {
			return errors.New("usage: ak memory add [-repo DIR|KEY] [-tier T] [-until TEXT] TEXT...")
		}
	case "revise":
		if len(rest) < 2 {
			return errors.New("usage: ak memory revise [-tier T] [-until TEXT] ID[,ID...] TEXT...")
		}
		// "3, 5" and "3 ,5" are one list of ids.
		n := 1
		for n < len(rest) && (strings.HasSuffix(rest[n-1], ",") || strings.HasPrefix(rest[n], ",")) {
			n++
		}
		if ids, err = parseIDs(strings.Join(rest[:n], ",")); err != nil {
			return err
		}
		if n < len(rest) && looksLikeID.MatchString(rest[n]) {
			return fmt.Errorf("is %s another id? Join ids with commas, as in %s,%s. Quote text that starts with a number",
				rest[n], strings.TrimSuffix(rest[n-1], ","), strings.TrimPrefix(rest[n], "#"))
		}
		if text = strings.Join(rest[n:], " "); text == "" {
			return errors.New("usage: ak memory revise [-tier T] [-until TEXT] ID[,ID...] TEXT...")
		}
	default:
		if ids, err = parseIDs(text); err != nil {
			return err
		}
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	svc := &captain.Service{S: s, Home: home(), CLI: true}
	var out string
	switch sub {
	case "list":
		out, err = svc.ListMemory(*repo, *archived)
	case "add":
		out, err = svc.AddMemory(*repo, text, *tier, *until)
	case "confirm":
		out, err = svc.ConfirmMemory(ids, *tier)
	case "forget":
		out, err = svc.ForgetMemory(ids, *reason)
	case "revise":
		out, err = svc.ReviseMemory(ids, text, *tier, *until)
	}
	if err != nil {
		return err
	}
	fmt.Print(strings.TrimSuffix(out, "\n") + "\n")
	return nil
}

const repoUsage = `usage: ak repo COMMAND [flags] [args]

  list                      the registered repos: path, origin, delivery, base,
                            account, checks and lanes not yet closed
  add -path DIR [-name N] [-delivery D] [-base B] [-account A] [-harness H] [-model ID] [-effort LEVEL]
                            register your own checkout; with a registered path,
                            change its name, delivery, base or account
  add -origin URL [-name N] [-delivery D] [-base B] [-account A] [-harness H] [-model ID] [-effort LEVEL]
                            clone URL into AK_HOME/repos/NAME and register it
  remove NAME               unregister a repo and its checks; deletes the clone
                            if the kernel made it, never your checkout; refused
                            while a lane of it isn't closed

-delivery (pr, push, local, no-mistakes) is enforced for every dev lane of the
repo; any stops enforcing one. -account names a gh login (gh auth login) the
kernel pushes, opens and follows PRs as for the repo; none goes back to gh's
active account. submit -repo takes a name as well as a path.
-harness, -model and -effort set defaults for this repo, over the global environment.
An empty value clears that default. Omitted flags leave defaults unchanged.
`

func repoCmd(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, repoUsage)
		return errors.New("ak repo needs a command")
	}
	sub, args := args[0], args[1:]
	if sub == "-h" || sub == "-help" || sub == "--help" || sub == "help" {
		fmt.Print(repoUsage)
		return nil
	}
	fs := flag.NewFlagSet("repo "+sub, flag.ExitOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, repoUsage) }
	var in captain.RepoAdd
	var harness, model, effort *string
	if sub == "add" {
		fs.StringVar(&in.Path, "path", "", "your own checkout")
		fs.StringVar(&in.Origin, "origin", "", "a git URL the kernel clones and manages")
		fs.StringVar(&in.Name, "name", "", "the repo's name (default: the directory or URL's last part)")
		fs.StringVar(&in.Delivery, "delivery", "", "pr, push, local or no-mistakes, enforced; any to stop enforcing")
		fs.StringVar(&in.Base, "base", "", "default base branch (default: origin's default branch)")
		fs.StringVar(&in.Account, "account", "", "gh login the kernel pushes and opens PRs as; none for gh's active account")
		harness = fs.String("harness", "", "default worker harness for this repo (empty clears the default)")
		model = fs.String("model", "", "default worker model ID for this repo (empty clears the default)")
		effort = fs.String("effort", "", "default worker reasoning effort for this repo (empty clears the default)")
	}
	fs.Parse(args)
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "harness":
			in.Harness = harness
		case "model":
			in.Model = model
		case "effort":
			in.ReasoningEffort = effort
		}
	})
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	svc := &captain.Service{S: s, Home: home(), CLI: true, Setup: &captain.Setup{Home: home(), GH: envOr("AK_GH", "gh")}}
	var out string
	switch {
	case sub == "list" && fs.NArg() == 0:
		out, err = svc.ListRepos()
	case sub == "add" && fs.NArg() == 0:
		out, err = svc.AddRepo(context.Background(), in)
	case sub == "remove" && fs.NArg() == 1:
		out, err = svc.RemoveRepo(fs.Arg(0))
	default:
		fmt.Fprint(os.Stderr, repoUsage)
		return fmt.Errorf("bad ak repo command: %s", strings.Join(append([]string{sub}, args...), " "))
	}
	if err != nil {
		return err
	}
	fmt.Print(captain.ForCLI(strings.TrimSuffix(out, "\n") + "\n"))
	return nil
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

// workerUsage maps the worker MCP tools to commands; a worker's brief sends
// it here when the tools are unavailable.
const workerUsage = `usage: ak worker COMMAND [flags]

The worker MCP tools as commands, for this run ($AK_TOKEN):
  progress -note TEXT [-wait MINUTES]
  needs_decision -question TEXT [-option TEXT]... [-recommend TEXT]
  blocked -reason TEXT
  complete -summary TEXT [-no-change] [-used ID,ID...] [-side-finding TEXT]...
  fail -reason TEXT
  remember -note TEXT [-until TEXT] [-corrects ID]
  ruling -what TEXT -why TEXT -cost TEXT
                            a call you made on your own when the task was unclear
  read                      read_messages: print and acknowledge the captain's messages

A reviewer has only progress, blocked and these:
  approve [-summary TEXT]
  request_changes -findings TEXT
  request_changes -finding SEVERITY:TEXT...   when the brief asks for severities
                            (blocking, should_fix or nit), one per finding
`

func workerCmd(args []string) error {
	if len(args) < 1 {
		return errors.New(strings.TrimSuffix(workerUsage, "\n"))
	}
	kind := args[0]
	switch kind {
	case "-h", "-help", "--help", "help":
		fmt.Print(workerUsage)
		return nil
	}
	if kind == worker.Read {
		return readMessages()
	}
	fs := flag.NewFlagSet("worker "+kind, flag.ExitOnError)
	note := fs.String("note", "", "progress: what you are doing now")
	wait := fs.Int("wait", 0, "progress: minutes you expect to work without tool calls")
	question := fs.String("question", "", "needs_decision: the question")
	var options multi
	fs.Var(&options, "option", "needs_decision: a choice (repeatable)")
	rec := fs.String("recommend", "", "needs_decision: your recommendation")
	reason := fs.String("reason", "", "blocked, fail: why")
	summary := fs.String("summary", "", "complete: what you changed; for a report task, your findings")
	noChange := fs.Bool("no-change", false, "complete: the task needs no change; -summary says why")
	findings := fs.String("findings", "", "request_changes: what the worker must fix")
	var severe multi
	fs.Var(&severe, "finding", "request_changes: SEVERITY:TEXT, a finding with its severity (repeatable)")
	var side multi
	fs.Var(&side, "side-finding", "complete: a problem you saw outside your task and did not fix (repeatable)")
	used := fs.String("used", "", "complete: ids of memory notes you relied on and found true, comma-separated")
	until := fs.String("until", "", "remember: when the fact stops holding (a label; the note is archived after 7 days unconfirmed)")
	corrects := fs.Int64("corrects", 0, "remember: the id of a note about this repo, written by a worker and not pinned, that this one shows is wrong")
	what := fs.String("what", "", "ruling: the call you made")
	why := fs.String("why", "", "ruling: why you chose it")
	cost := fs.String("cost", "", "ruling: what it costs if the call is wrong")
	fs.Parse(args[1:])
	if kind == worker.Remember {
		return remember(*note, *until, *corrects)
	}
	if kind == worker.RulingTool {
		k, err := relay(relayWait)
		if err != nil {
			return err
		}
		id, err := k.Rule(worker.Ruling{What: *what, Why: *why, Cost: *cost})
		if err != nil {
			return err
		}
		fmt.Printf("ruling noted as event %d\n", id)
		return nil
	}
	d := worker.Declaration{Kind: kind}
	switch kind {
	case "approve":
		d = worker.Declaration{Kind: worker.Complete, Verdict: worker.VerdictApprove, Note: *summary}
	case "request_changes":
		d = worker.Declaration{Kind: worker.Complete, Verdict: worker.VerdictChanges, Note: *findings}
		for _, f := range severe {
			sev, text, _ := strings.Cut(f, ":")
			d.Findings = append(d.Findings, store.Finding{Severity: strings.TrimSpace(sev), Text: text})
		}
	case worker.Progress:
		d.Note, d.WaitMinutes = *note, *wait
	case worker.NeedsDecision:
		d.Question, d.Options, d.Recommendation = *question, options, *rec
	case worker.Blocked, worker.Fail:
		d.Note = *reason
	case worker.Complete:
		d.Note, d.NoChange, d.SideFindings = *summary, *noChange, side
		ids, err := parseIDs(*used)
		if err != nil {
			return err
		}
		d.MemoryUsed = ids
	}
	k, err := relay(relayWait)
	if err != nil {
		return err
	}
	id, err := k.Declare(d)
	if err != nil {
		return err
	}
	fmt.Printf("accepted as event %d\n", id)
	return nil
}

// relayWait is how long a worker's report waits for a supervisor that
// can't be reached, a restart say, before it fails and the worker retries.
// Idle and fatal hooks wait as long, and adapters time them from HookWait.
const relayWait = adapter.HookWait

// relay reaches the supervisor's broker for this run; a worker's ak never
// opens ak.db.
func relay(wait time.Duration) (worker.Relay, error) {
	dir := os.Getenv("AK_RUN_DIR")
	if dir == "" {
		return worker.Relay{}, errors.New("AK_RUN_DIR is not set: this runs in a worker session agent-kernel started")
	}
	return worker.Relay{RunDir: dir, Token: os.Getenv("AK_TOKEN"), Wait: wait}, nil
}

func remember(note, until string, corrects int64) error {
	k, err := relay(relayWait)
	if err != nil {
		return err
	}
	id, err := k.Propose(worker.Learning{Note: note, Until: until, Corrects: corrects})
	if err != nil {
		return err
	}
	fmt.Printf("noted for this repo as event %d\n", id)
	return nil
}

var looksLikeID = regexp.MustCompile(`^#?[0-9]+,?$`)

// parseIDs reads note ids such as "3,5", "#3 #5" or "".
func parseIDs(s string) ([]int64, error) {
	var ids []int64
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' }) {
		id, err := strconv.ParseInt(strings.TrimPrefix(f, "#"), 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("%q is not a note id", f)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func readMessages() error {
	k, err := relay(relayWait)
	if err != nil {
		return err
	}
	ms, err := k.ReadMessages()
	if err != nil {
		return err
	}
	if len(ms) == 0 {
		fmt.Println("no new messages")
	}
	for _, m := range ms {
		fmt.Printf("message %d from the captain:\n%s\n\n", m.Seq, m.Text)
	}
	return nil
}

func mcpCmd() error {
	k, err := relay(relayWait)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return worker.Serve(ctx, k, version)
}

// mcpCaptain serves the captain tools to a chat assistant. It needs no token:
// it acts for the user who started the assistant. A worker whose harness loads
// the user's MCP servers (Copilot CLI) would start it too, and through it could
// turn off its own checks, answer its own question or write the user's notes,
// so it refuses to serve one.
func mcpCaptain(args []string) error {
	fs := flag.NewFlagSet("mcp-captain", flag.ExitOnError)
	noStart := fs.Bool("no-autostart", false, "never start a supervisor; commands queue until one runs")
	wait := fs.Duration("wait", 60*time.Second, "how long a tool waits for the supervisor's verdict")
	backend := fs.String("session-backend", "", "session backend for a supervisor it starts: tmux or hc "+
		"(default $AK_SESSION_BACKEND, else tmux)")
	fs.Parse(args)
	if os.Getenv("AK_TOKEN") != "" {
		return errors.New("ak mcp-captain serves the user's own assistant, and this is a worker run (AK_TOKEN is set). " +
			"A worker reports through its own ak server (ak mcp)")
	}
	h := home()
	var svArgs []string
	if *backend != "" {
		if backends(h)[*backend] == nil {
			return fmt.Errorf("unknown session backend %q (want tmux or hc)", *backend)
		}
		svArgs = []string{"-session-backend", *backend}
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if self, err = filepath.EvalSymlinks(self); err != nil {
		return err
	}
	st := captain.Starter{Home: h, Bin: self, Args: svArgs}
	b := *backend
	if b == "" {
		b = envOr("AK_SESSION_BACKEND", "tmux")
	}
	svc := &captain.Service{S: s, Home: h, LogPath: st.LogPath(), Wait: *wait,
		Attach: func(r *store.Run) (string, string) { return attach(h, r) },
		Setup:  newSetup(h, b, self)}
	if !*noStart {
		svc.Ensure = st.Ensure
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return captain.Serve(ctx, svc, version)
}

// hook records a harness hook. It always exits 0 so a kernel problem never
// blocks the harness; the broker logs errors other than a stale token in the
// run dir.
func hook(args []string) {
	// The harness writes the hook payload here; read all of it so it never
	// blocks on a full pipe.
	payload, _ := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	io.Copy(io.Discard, os.Stdin)
	if len(args) != 2 || os.Getenv("AK_TOKEN") == "" || os.Getenv("AK_RUN_DIR") == "" {
		return
	}
	var kind, detail string
	var ok bool
	switch args[0] {
	case "claude":
		if kind, ok = claude.HookKind(args[1]); !ok {
			return
		}
		detail = claude.StopError(args[1], payload)
		if why, bad := claude.LoginFailure(args[1], payload); bad {
			kind, detail = adapter.HookFatal, why
		}
	case "copilot":
		if kind, ok = copilot.HookKind(args[1]); !ok {
			return
		}
	default:
		return
	}
	// Busy and activity hooks try once, so a stopped supervisor doesn't slow
	// each tool call.
	var wait time.Duration
	if kind == adapter.HookIdle || kind == adapter.HookFatal {
		wait = adapter.HookWait
	}
	k, _ := relay(wait)
	k.Hook(kind, args[1], detail)
}

// sessionContext writes the plugin's SessionStart hook output. Inside a
// lane's worker or judge (AK_TOKEN set) it writes nothing: the routing rule
// is for the user's own sessions. It never creates the kernel home.
func sessionContext(in io.Reader, out io.Writer) {
	io.Copy(io.Discard, io.LimitReader(in, 1<<20))
	if os.Getenv("AK_TOKEN") != "" {
		return
	}
	var s *store.Store
	if db := supervisor.DBPath(home()); isFile(db) {
		if st, err := store.Open(db); err == nil {
			defer st.Close()
			s = st
		}
	}
	b, err := json.Marshal(map[string]any{"hookSpecificOutput": map[string]string{
		"hookEventName": "SessionStart", "additionalContext": captain.SessionContext(s, now())}})
	if err == nil {
		out.Write(append(b, '\n'))
	}
}

func isFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

// newSetup builds the setup checks for home h and a supervisor on backend.
func newSetup(h, backend, self string) *captain.Setup {
	pass, _ := claude.PassPatterns(os.Getenv("AK_PASS_ENV"))
	ad := &claude.Adapter{Bin: envOr("AK_CLAUDE", "claude"), Pass: pass}
	sb := captain.Tool{Name: "tmux", Bin: "tmux", Fix: "install tmux"}
	if backend == "hc" {
		sb = captain.Tool{Name: "hc", Bin: envOr("AK_HC", "hc"), Fix: "install Herdr Core, or use the tmux backend"}
	}
	gh := envOr("AK_GH", "gh")
	_, cfg := envMaxLive()
	harnessName := supervisor.DefaultHarness()
	if captain.Leader(h) != nil {
		s, err := store.Open(supervisor.DBPath(h))
		if err != nil {
			cfg = errors.Join(cfg, err)
		} else {
			name, err := supervisor.LeaderHarness(s.DB)
			s.Close()
			if err != nil {
				cfg = errors.Join(cfg, err)
			} else if name != "" {
				harnessName = name
			}
		}
	}
	setup := &captain.Setup{Config: cfg, Home: h, Bin: self, Harness: ad, HarnessBin: os.Getenv("AK_CLAUDE"), Launcher: claude.Launcher,
		Launched: os.Getenv("AK_LAUNCHER"), LaunchWarn: os.Getenv("AK_LAUNCH_WARN"), LaunchBuild: os.Getenv("AK_LAUNCH_BUILD"), AllowUnverified: os.Getenv("AK_ALLOW_UNVERIFIED") == "1",
		VerifiedVersions: claude.VerifiedVersions,
		Probe:            func() adapter.Login { return ad.ProbeLogin(90 * time.Second) },
		GHAuth:           func() error { return ghAuth(gh) },
		GH:               gh,
		Pinned:           func() bool { return pinned(h) },
		Tools: []captain.Tool{{Name: "git", Bin: "git", Fix: "install git"},
			{Name: "gh", Bin: gh, Scope: captain.ScopePR,
				Fix: "install the GitHub CLI (https://cli.github.com) and run `gh auth login`; pr lanes open their PR with it, and reports on a PR read it with it. push and local lanes and other reports don't need it"},
			sb}}
	switch harnessName {
	case "claude-code":
	case "copilot":
		p, _ := copilot.PassPatterns(os.Getenv("AK_PASS_ENV"))
		a := &copilot.Adapter{Bin: envOr("AK_COPILOT", "copilot"), Pass: p, Home: h}
		setup.Harness, setup.HarnessBin, setup.Launcher = a, os.Getenv("AK_COPILOT"), ""
		setup.Probe, setup.VerifiedVersions = a.CheckLogin, copilot.VerifiedVersions
	case "agy":
		a := &agy.Adapter{Bin: envOr("AK_AGY", "agy")}
		setup.Harness, setup.HarnessBin, setup.Launcher = setupHarness{a}, os.Getenv("AK_AGY"), ""
		setup.Probe, setup.VerifiedVersions = nil, agy.VerifiedVersions
	default:
		setup.Config = fmt.Errorf("unknown default harness %q, want claude-code, copilot or agy", harnessName)
	}
	return setup
}

type setupHarness struct{ adapter.Adapter }

func (s setupHarness) CheckLogin() adapter.Login {
	if a, ok := s.Adapter.(adapter.LoginChecker); ok {
		return a.CheckLogin()
	}
	return adapter.Login{State: adapter.LoginUnknown, Detail: "this harness cannot check its stored login"}
}

// pinned reports whether home's store has a skills pin. It never creates
// the store.
func pinned(home string) bool {
	db := supervisor.DBPath(home)
	if !isFile(db) {
		return false
	}
	s, err := store.Open(db)
	if err != nil {
		return false
	}
	defer s.Close()
	_, ok, _ := skills.Current(s.DB)
	return ok
}

func ghAuth(gh string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, gh, "auth", "status").CombinedOutput()
	if err == nil {
		return nil
	}
	msg := strings.Join(strings.Fields(string(out)), " ")
	if msg == "" {
		msg = err.Error()
	} else {
		msg = clip(msg, 303)
	}
	return fmt.Errorf("`gh auth status` failed: %s", msg)
}

func doctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	live := fs.Bool("live", false, "also send Claude Code one tiny test prompt (one small model call)")
	asJSON := fs.Bool("json", false, "print JSON")
	backend := fs.String("session-backend", envOr("AK_SESSION_BACKEND", "tmux"), "the backend to check: tmux or hc")
	fs.Parse(args)
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cs := newSetup(home(), *backend, resolveBin(self)).Run(*live)
	if *asJSON {
		b, _ := json.MarshalIndent(cs, "", "  ")
		fmt.Println(string(b))
	} else {
		fmt.Print(captain.FormatChecks(cs))
	}
	if !captain.Healthy(cs) {
		return errors.New("some checks failed")
	}
	return nil
}

func resolveBin(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

func versionCmd() error {
	fmt.Println("ak", version)
	a := &claude.Adapter{Bin: envOr("AK_CLAUDE", "claude")}
	v, err := a.Version()
	if err != nil {
		fmt.Println("claude-code: not found:", err)
		return nil
	}
	verified := "verified"
	if !a.Verified(v) {
		verified = fmt.Sprintf("NOT verified (verified: %s)", strings.Join(claude.VerifiedVersions, ", "))
	}
	fmt.Printf("claude-code %s, %s\n", v, verified)
	return nil
}
