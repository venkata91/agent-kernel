package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/adapter/stub"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/gitenv"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/lock"
	"github.com/venkata91/agent-kernel/internal/proc"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

type clock struct {
	mu sync.Mutex
	t  int64
}

func (c *clock) Now() int64  { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d int64) { c.mu.Lock(); c.t += d; c.mu.Unlock() }

// forge is an in-memory PR host; a PR's head is whatever origin has for its
// branch, as on a real forge.
type forge struct {
	mu      sync.Mutex
	origin  string
	prs     map[string]*devlane.PR
	creates int
	fail    error
	// hold, by branch, stalls FindPR until the channel closes or the call's
	// ctx ends, as a hung network call would.
	hold map[string]chan struct{}
	// stallCreate stalls CreatePR after it opens the PR, until its ctx ends.
	stallCreate bool
}

// WritePRPack writes only pr.json, with the PR's number.
func (f *forge) WritePRPack(ctx context.Context, dir, repo string, n int, out string) error {
	if err := os.MkdirAll(out, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(out, devlane.PRPackView), []byte(fmt.Sprintf(`{"number":%d}`, n)), 0o400)
}

func (f *forge) FindPR(ctx context.Context, dir, branch string) (*devlane.PR, error) {
	f.mu.Lock()
	held := f.hold[branch]
	f.mu.Unlock()
	if held != nil {
		select {
		case <-held:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return nil, f.fail
	}
	pr := f.prs[branch]
	if pr == nil {
		return nil, nil
	}
	c := *pr
	out, _ := exec.Command("git", "-C", f.origin, "rev-parse", "refs/heads/"+branch).Output()
	c.HeadRefOid = strings.TrimSpace(string(out))
	return &c, nil
}

func (f *forge) opened() int { f.mu.Lock(); defer f.mu.Unlock(); return f.creates }

func (f *forge) CreatePR(ctx context.Context, dir, base, branch, title, body string) (*devlane.PR, error) {
	f.mu.Lock()
	f.creates++
	n := len(f.prs) + 1
	f.prs[branch] = &devlane.PR{Number: n, URL: fmt.Sprintf("https://example.invalid/pull/%d", n), State: "OPEN"}
	stall := f.stallCreate
	f.mu.Unlock()
	if stall {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return f.FindPR(ctx, dir, branch)
}

type env struct {
	t                 *testing.T
	tmp, repo, origin string
	clk               *clock
	ad                *stub.Adapter
	fg                *forge
	cfg               Config
	sv                *Supervisor
}

func git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func copyForgeRepo(t testing.TB, dir string) {
	t.Helper()
	if err := os.CopyFS(dir, os.DirFS(forgeRepoFixture)); err != nil {
		t.Fatal(err)
	}
	git(t, filepath.Join(dir, "repo"), "remote", "set-url", "origin", filepath.Join(dir, "origin.git"))
}

func BenchmarkForgeRepo(b *testing.B) {
	b.Run("initialize", func(b *testing.B) {
		for b.Loop() {
			if err := seedForgeRepo(b.TempDir()); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("copy", func(b *testing.B) {
		for b.Loop() {
			copyForgeRepo(b, b.TempDir())
		}
	})
}

func newEnv(t *testing.T, caps adapter.Caps, tweak func(*Config)) *env {
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	e := &env{t: t, tmp: tmp, origin: filepath.Join(tmp, "origin.git"), repo: filepath.Join(tmp, "repo"),
		clk: &clock{t: 1000}, ad: &stub.Adapter{Capability: caps}}
	copyForgeRepo(t, tmp)
	e.fg = &forge{origin: e.origin, prs: map[string]*devlane.PR{}}
	e.cfg = Config{Home: filepath.Join(tmp, "home"), AKBin: "/bin/false", Adapter: e.ad, Forge: e.fg, Clock: e.clk.Now,
		Log: log.New(io.Discard, "", 0), Backend: "stub", ExitTimeout: 3 * time.Second,
		// Long enough that a lane launches on the tick that makes its worktree.
		PrepWait: time.Minute}
	if tweak != nil {
		tweak(&e.cfg)
	}
	e.open()
	t.Cleanup(func() {
		if hs := e.ad.Untokened(); len(hs) > 0 {
			t.Errorf("Exit without the run's token: %+v", hs)
		}
		e.sv.Close()
		for _, r := range e.ad.Launches() {
			r.Crash()
		}
	})
	return e
}

func TestForgeFixturesAreIndependent(t *testing.T) {
	parallelForgeTest(t)
	first := newEnv(t, adapter.Caps{}, nil)
	head := git(t, first.repo, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(first.repo, "README"), []byte("first fixture only\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, first.repo, "add", "README")
	git(t, first.repo, "commit", "-qm", "private fixture change")
	git(t, first.repo, "push", "-q", "origin", "HEAD:main")
	second := newEnv(t, adapter.Caps{}, nil)
	if got := git(t, second.repo, "remote", "get-url", "origin"); got != second.origin {
		t.Fatalf("fixture origin is %q, want %q", got, second.origin)
	}
	if got := git(t, second.repo, "rev-parse", "HEAD"); got != head {
		t.Fatalf("fixture inherited another fixture's commit: %s", got)
	}
	if got := git(t, second.origin, "rev-parse", "main"); got != head {
		t.Fatalf("fixture inherited another fixture's pushed ref: %s", got)
	}
	if got, err := os.ReadFile(filepath.Join(second.repo, "README")); err != nil || string(got) != "hi\n" {
		t.Fatalf("fixture inherited another fixture's file: %q: %v", got, err)
	}
	if got := git(t, second.repo, "status", "--porcelain"); got != "" {
		t.Fatalf("fixture inherited another fixture's index: %s", got)
	}
}

func (e *env) open() {
	e.t.Helper()
	sv, err := Open(e.cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	e.sv = sv
}

func (e *env) reopen() {
	e.t.Helper()
	e.sv.Close()
	e.open()
}

// tick ticks, and while a delivery it started runs, waits for it and ticks
// again to take its result, as the next ticks would.
func (e *env) tick() {
	e.t.Helper()
	for started := e.tickClones(); len(e.sv.deliveries) > 0 || started; started = e.tickClones() {
		e.waitDeliveries()
	}
}

// tickClones ticks once and waits for the skills clones that tick started,
// reporting whether there were any.
func (e *env) tickClones() bool {
	e.t.Helper()
	before := map[*skillsJob]bool{}
	for _, j := range e.sv.skillsJobs {
		before[j] = true
	}
	e.tickOnce()
	started := false
	for _, j := range e.sv.skillsJobs {
		if before[j] {
			continue
		}
		started = true
		select {
		case <-j.done:
		case <-time.After(30 * time.Second):
			e.t.Fatal("skills clone still running")
		}
	}
	return started
}

func (e *env) tickOnce() {
	e.t.Helper()
	if err := e.sv.Tick(); err != nil {
		e.t.Fatal(err)
	}
}

// waitDeliveries waits for every running delivery to end.
func (e *env) waitDeliveries() {
	e.t.Helper()
	for _, j := range e.sv.deliveries {
		select {
		case <-j.done:
		case <-time.After(30 * time.Second):
			e.t.Fatal("delivery still running")
		}
	}
}

func (e *env) submit(task string) string {
	e.t.Helper()
	id, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: task, Repo: e.repo})
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *env) submitQueued(task string) string {
	e.t.Helper()
	id := e.submit(task)
	if err := e.sv.drain(200); err != nil {
		e.t.Fatal(err)
	}
	e.waitDeliveries()
	if err := e.sv.finishDeliveries(); err != nil {
		e.t.Fatal(err)
	}
	e.want(id, "queued")
	return id
}

// send issues a captain command, ticks once, and returns the event's result.
func (e *env) send(kind, laneID string, c Command) string {
	e.t.Helper()
	id, err := Send(e.sv.S, e.clk.Now(), kind, laneID, c)
	if err != nil {
		e.t.Fatal(err)
	}
	e.tick()
	ev, err := store.GetEvent(e.sv.S.DB, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return ev.Result
}

func (e *env) lane(id string) *store.Lane {
	e.t.Helper()
	l, err := store.GetLane(e.sv.S.DB, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return l
}

func (e *env) run(id int64) *store.Run {
	e.t.Helper()
	r, err := store.GetRun(e.sv.S.DB, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

// noLease checks the unused lease columns stay unwritten.
func (e *env) noLease(runID int64) {
	e.t.Helper()
	var owner, expires int64
	if err := e.sv.S.DB.QueryRow(`SELECT lease_owner, lease_expires_at FROM runs WHERE id = ?`, runID).
		Scan(&owner, &expires); err != nil || owner != 0 || expires != 0 {
		e.t.Fatalf("run %d lease %d/%d: %v", runID, owner, expires, err)
	}
}

func (e *env) want(id, state string) *store.Lane {
	e.t.Helper()
	l := e.lane(id)
	got := l.State
	if l.ParkedReason != "" {
		got += "/" + l.ParkedReason
	}
	if got != state {
		e.t.Fatalf("lane %s is %s (%s), want %s", id, got, l.OutcomeReason, state)
	}
	return l
}

func (e *env) launches(n int) *stub.Run {
	e.t.Helper()
	l := e.ad.Launches()
	if len(l) != n {
		e.t.Fatalf("%d launches, want %d", len(l), n)
	}
	if n == 0 {
		return nil
	}
	return l[n-1]
}

func (e *env) declare(r *stub.Run, d worker.Declaration) int64 {
	e.t.Helper()
	id, err := worker.Declare(e.sv.S, e.clk.Now(), r.Spec.Token, d)
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *env) hook(r *stub.Run, kind string) {
	e.t.Helper()
	if err := worker.Hook(e.sv.S, e.clk.Now(), r.Spec.Token, kind, "Test"+kind, ""); err != nil {
		e.t.Fatal(err)
	}
}

// stop sends the idle hook of a turn the harness ended on error code.
func (e *env) stop(r *stub.Run, code string) {
	e.t.Helper()
	if err := worker.Hook(e.sv.S, e.clk.Now(), r.Spec.Token, adapter.HookIdle, "StopFailure", code); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) commit(r *stub.Run, file string) {
	e.t.Helper()
	os.WriteFile(filepath.Join(r.Spec.Worktree, file), []byte(file+"\n"), 0o644)
	git(e.t, r.Spec.Worktree, "add", ".")
	git(e.t, r.Spec.Worktree, "commit", "-qm", "add "+file)
}

// moveOrigin repoints origin, as the user would, along with the URLs the lane
// recorded at submit, so the lane takes the change for its own.
func (e *env) moveOrigin(id, url string) {
	e.t.Helper()
	git(e.t, e.repo, "remote", "set-url", "origin", url)
	if _, err := e.sv.S.DB.Exec(`UPDATE lanes SET origin_url = ?, push_url = ? WHERE id = ?`, url, url, id); err != nil {
		e.t.Fatal(err)
	}
}

func crash(t *testing.T, r *stub.Run) {
	t.Helper()
	r.Crash()
	if !proc.WaitGone(r.Handle.PID, r.Handle.PIDStart, 3*time.Second) {
		t.Fatal("stub survived a crash")
	}
}

func alive(r *stub.Run) bool { return proc.Alive(r.Handle.PID, r.Handle.PIDStart) }

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

var hooked = adapter.Caps{HookLiveness: true, CanResume: true}

func TestHappyPath(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submit("Add hello.txt")
	e.tick()
	l := e.want(id, "running")
	r := e.launches(1)
	if r.Spec.Worktree != l.Worktree || l.Branch != "ak/"+id || r.Spec.SessionName != "ak-"+id+"-1" || r.Spec.Resume ||
		!strings.Contains(r.Spec.Prompt, "Add hello.txt") {
		t.Fatalf("spec %+v lane %+v", r.Spec, l)
	}
	if git(t, l.Worktree, "branch", "--show-current") != l.Branch {
		t.Fatal("worktree not on the lane branch")
	}
	run := e.run(l.CurrentRunID)
	if run.Phase != store.PhaseLive || run.PID != r.Handle.PID || run.Adapter != "stub" {
		t.Fatalf("run %+v", run)
	}
	e.noLease(run.ID)
	if ts, _ := store.PendingTimers(e.sv.S.DB, id); len(ts) != 1 || ts[0].Type != "launch_grace" {
		t.Fatalf("timers %+v", ts)
	}

	e.hook(r, adapter.HookBusy)
	e.commit(r, "hello.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete, Note: "added hello.txt"})
	e.tick() // complete, then deliver, in one drain
	l = e.want(id, "done")
	if l.PRURL != "https://example.invalid/pull/1" || alive(r) || !exists(l.Worktree) {
		t.Fatalf("lane %+v alive=%v", l, alive(r))
	}
	if git(t, e.origin, "rev-parse", "refs/heads/"+l.Branch) != git(t, l.Worktree, "rev-parse", "HEAD") {
		t.Fatal("branch not pushed")
	}
	if run = e.run(run.ID); run.Phase != store.PhaseExited || run.EndCause != "worker reported complete" {
		t.Fatalf("run %+v", run)
	}
	if ts, _ := store.PendingTimers(e.sv.S.DB, id); len(ts) != 0 {
		t.Fatalf("timers left %+v", ts)
	}
	effs, _ := store.LaneEffects(e.sv.S.DB, id)
	if len(effs) != 2 || effs[0].Kind != "push" || effs[1].Kind != "pr" || effs[1].Status != "done" {
		t.Fatalf("effects %+v", effs)
	}

	// Pushed work counts as landed, so cleanup removes the worktree and branch.
	if res := e.send(CmdCleanup, id, Command{}); res != "worktree removed; lane closed" {
		t.Fatalf("cleanup: %s", res)
	}
	l = e.want(id, "closed")
	if exists(l.Worktree) || git(t, e.repo, "branch", "--list", l.Branch) != "" {
		t.Fatal("worktree or branch left behind")
	}

	audit, _ := store.AuditLog(e.sv.S.DB, id, 100)
	var moves []string
	for i := len(audit) - 1; i >= 0; i-- {
		if a := audit[i]; a.Before != a.After {
			moves = append(moves, a.Action)
		}
	}
	if got := strings.Join(moves, ","); got != "submit,launch,complete,verify_pass,cleanup" {
		t.Fatalf("transitions %s", got)
	}
}

func TestSubmitRejectsBadRepo(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id, evID, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "x", Repo: e.tmp})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	ev, _ := store.GetEvent(e.sv.S.DB, evID)
	if !strings.HasPrefix(ev.Result, "rejected: ") || !strings.Contains(ev.Result, "not a git checkout") {
		t.Fatalf("result %q", ev.Result)
	}
	if _, err := store.GetLane(e.sv.S.DB, id); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("lane created for a bad repo")
	}
}

func (e *env) submitDelivery(task, delivery string) string {
	e.t.Helper()
	id, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: task, Repo: e.repo, Delivery: delivery})
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

func TestSubmitRejectsUnknownDelivery(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	if _, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "x", Repo: e.repo, Delivery: "merge"}); err == nil ||
		!strings.Contains(err.Error(), `unknown delivery "merge"`) {
		t.Fatalf("submit: %v", err)
	}
	// An event written past Submit's check is refused by the supervisor too.
	evID, _, err := store.InsertEvent(e.sv.S.DB, e.clk.Now(), store.NewEvent{Source: "captain", Type: "captain.submit",
		LaneID: "lbad", DedupKey: "submit:lbad", Payload: Command{Task: "x", Repo: e.repo, Delivery: "merge"}})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	if ev, _ := store.GetEvent(e.sv.S.DB, evID); !strings.Contains(ev.Result, "rejected: unknown delivery") {
		t.Fatalf("result %q", ev.Result)
	}
	if _, err := store.GetLane(e.sv.S.DB, "lbad"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("lane created with an unknown delivery")
	}
}

// A push lane pushes its branch and opens no PR. A failed push retries and,
// once dead, redrives like a PR delivery.
func TestDeliverPush(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, func(c *Config) { c.MaxAttempts = 2 })
	id := e.submitDelivery("task", devlane.DeliverPush)
	e.tick()
	if l := e.lane(id); l.Delivery != "push" {
		t.Fatalf("delivery %q", l.Delivery)
	}
	r := e.launches(1)
	if !strings.Contains(r.Spec.Prompt, "No PR is opened") || strings.Contains(r.Spec.Prompt, "opens the PR") {
		t.Fatalf("prompt %s", r.Spec.Prompt)
	}
	e.commit(r, "a.txt")
	e.moveOrigin(id, filepath.Join(e.tmp, "gone.git"))
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	e.clk.Add(10)
	e.tick()
	e.want(id, "verifying")
	dead, _ := store.ListEvents(e.sv.S.DB, "dead", id, 10)
	if len(dead) != 1 || dead[0].Type != "kernel.deliver" {
		t.Fatalf("dead %+v", dead)
	}

	e.moveOrigin(id, e.origin)
	if res := e.send(CmdRedrive, "", Command{Event: dead[0].ID}); !strings.Contains(res, "requeued") {
		t.Fatalf("redrive: %q", res)
	}
	l := e.want(id, "done")
	if l.PRURL != "" || e.fg.creates != 0 || len(e.fg.prs) != 0 {
		t.Fatalf("push lane opened a PR: %+v creates %d", l, e.fg.creates)
	}
	if git(t, e.origin, "rev-parse", "refs/heads/"+l.Branch) != git(t, l.Worktree, "rev-parse", "HEAD") {
		t.Fatal("branch not pushed")
	}
	effs, _ := store.LaneEffects(e.sv.S.DB, id)
	if len(effs) != 1 || effs[0].Kind != "push" || effs[0].Status != "done" {
		t.Fatalf("effects %+v", effs)
	}
	if res := e.send(CmdCleanup, id, Command{}); res != "worktree removed; lane closed" {
		t.Fatalf("cleanup: %s", res)
	}
}

// Cleanup never forces out a submodule: its work is out of the kernel's
// sight, whether git status is told to ignore it, it sits on a branch other
// than HEAD, or the submodule was deinitialized. It refuses and names it, and
// discard removes it.
func TestCleanupWithSubmodule(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	src := t.TempDir()
	git(t, src, "init", "-q", "-b", "main")
	git(t, src, "commit", "-q", "--allow-empty", "-m", "first")
	sub := func(wt string, args ...string) {
		git(t, wt, append([]string{"-c", "protocol.file.allow=always", "submodule"}, args...)...)
	}
	land := func(id string, r *stub.Run) {
		t.Helper()
		e.declare(r, worker.Declaration{Kind: worker.Complete})
		e.tick()
		l := e.want(id, "done")
		git(t, e.repo, "merge", "-q", "--no-edit", l.Branch)
		git(t, e.repo, "push", "-q", "origin", "main")
	}
	refused := func(id, names string) {
		t.Helper()
		if res := e.send(CmdCleanup, id, Command{}); !strings.Contains(res, "the worktree has submodules ("+names) ||
			!strings.Contains(res, "discard the lane to remove it") {
			t.Fatalf("cleanup: %s", res)
		}
		e.want(id, "done")
	}

	// status ignores the submodule's untracked file, and its only commit is
	// on a branch HEAD left.
	id := e.submitDelivery("add sub", devlane.DeliverLocal)
	e.tick()
	r1 := e.launches(1)
	sub(r1.Spec.Worktree, "add", "-q", src, "sub")
	git(t, r1.Spec.Worktree, "config", "-f", ".gitmodules", "submodule.sub.ignore", "dirty")
	git(t, r1.Spec.Worktree, "add", ".gitmodules")
	git(t, r1.Spec.Worktree, "commit", "-qm", "add sub")
	inner := filepath.Join(r1.Spec.Worktree, "sub")
	git(t, inner, "checkout", "-q", "-b", "side")
	git(t, inner, "commit", "-q", "--allow-empty", "-m", "local only")
	git(t, inner, "checkout", "-q", "--detach", "HEAD~1")
	precious := filepath.Join(inner, "precious.txt")
	if err := os.WriteFile(precious, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	land(id, r1)
	refused(id, `"sub", the submodule repos in `)
	if _, err := os.Stat(precious); err != nil {
		t.Fatalf("submodule file removed: %v", err)
	}
	if res := e.send(CmdDiscard, id, Command{}); !strings.Contains(res, "discarded") || exists(r1.Spec.Worktree) {
		t.Fatalf("discard: %s", res)
	}

	// A deinitialized submodule leaves its repo behind, and git still refuses.
	id2 := e.submitDelivery("x", devlane.DeliverLocal)
	e.tick()
	r2 := e.launches(2)
	sub(r2.Spec.Worktree, "update", "-q", "--init")
	sub(r2.Spec.Worktree, "deinit", "-q", "-f", "sub")
	e.commit(r2, "a.txt")
	land(id2, r2)
	refused(id2, "the submodule repos in ")

	// A report lane makes no changes, but a submodule it checked out still
	// stops cleanup.
	id3 := e.submitReport("x")
	e.tick()
	r3 := e.launches(3)
	sub(r3.Spec.Worktree, "update", "-q", "--init")
	e.declare(r3, worker.Declaration{Kind: worker.Complete, Note: "found it"})
	e.tick()
	e.want(id3, "done")
	refused(id3, `"sub"`)
}

// A repo cloned into an ignored directory is out of sight of Dirty and of
// git's removal check. Cleanup refuses rather than delete its commits.
func TestCleanupIgnoredRepo(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submitDelivery("x", devlane.DeliverLocal)
	e.tick()
	r := e.launches(1)
	wt := r.Spec.Worktree
	if err := os.WriteFile(filepath.Join(wt, ".gitignore"), []byte("deps/\nbuild/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, wt, "add", ".gitignore")
	git(t, wt, "commit", "-qm", "ignore deps")
	inner := filepath.Join(wt, "deps", "lib")
	git(t, wt, "init", "-q", inner)
	git(t, inner, "commit", "-q", "--allow-empty", "-m", "local only")
	if err := os.MkdirAll(filepath.Join(wt, "build", "out"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	l := e.want(id, "done")
	git(t, e.repo, "merge", "-q", "--no-edit", l.Branch)
	if res := e.send(CmdCleanup, id, Command{}); !strings.Contains(res, `hold git repos ("deps/lib")`) ||
		!strings.Contains(res, "discard the lane to remove it") {
		t.Fatalf("cleanup: %s", res)
	}
	e.want(id, "done")
	if err := os.RemoveAll(filepath.Join(inner, ".git")); err != nil {
		t.Fatal(err)
	}
	if res := e.send(CmdCleanup, id, Command{}); !strings.Contains(res, "worktree removed") {
		t.Fatalf("cleanup without the repo: %s", res)
	}
}

// A worktree git won't remove is refused at once, not retried. A lock needs
// unlocking, since cleanup never forces.
func TestCleanupLocked(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submitDelivery("x", devlane.DeliverLocal)
	e.tick()
	r := e.launches(1)
	e.commit(r, "a.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	l := e.want(id, "done")
	git(t, e.repo, "merge", "-q", "--no-edit", l.Branch)
	git(t, e.repo, "worktree", "lock", r.Spec.Worktree)
	want := "rejected: the worktree is locked; unlock it with git worktree unlock " + r.Spec.Worktree + ", then clean up again, " +
		"or discard the lane to remove it anyway"
	if res := e.send(CmdCleanup, id, Command{}); res != want {
		t.Fatalf("cleanup: %q", res)
	}
	e.want(id, "done")
	git(t, e.repo, "worktree", "unlock", r.Spec.Worktree)
	if res := e.send(CmdCleanup, id, Command{}); !strings.Contains(res, "worktree removed") {
		t.Fatalf("cleanup after unlock: %q", res)
	}
}

// Discard removes a locked worktree at once instead of retrying.
func TestDiscardLocked(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submitDelivery("x", devlane.DeliverLocal)
	e.tick()
	r := e.launches(1)
	e.commit(r, "a.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	e.want(id, "done")
	git(t, e.repo, "worktree", "lock", r.Spec.Worktree)
	if res := e.send(CmdDiscard, id, Command{}); !strings.HasPrefix(res, "worktree and branch discarded") || exists(r.Spec.Worktree) {
		t.Fatalf("discard: %q", res)
	}
}

// A lock keeps git's record of a worktree whose directory is gone, and with
// it the branch. Discard still finishes.
func TestDiscardLockedAndGone(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submitDelivery("x", devlane.DeliverLocal)
	e.tick()
	r := e.launches(1)
	e.commit(r, "a.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	l := e.want(id, "done")
	git(t, e.repo, "worktree", "lock", r.Spec.Worktree)
	if err := os.RemoveAll(r.Spec.Worktree); err != nil {
		t.Fatal(err)
	}
	if res := e.send(CmdDiscard, id, Command{}); !strings.HasPrefix(res, "worktree and branch discarded") {
		t.Fatalf("discard: %q", res)
	}
	if out := git(t, e.repo, "branch", "--list", l.Branch); out != "" {
		t.Fatalf("branch left: %q", out)
	}
}

// git drops its record of a worktree whose read-only directory it couldn't
// delete, leaving a .git file that points nowhere. Discard still finishes.
func TestDiscardAfterPartialRemoval(t *testing.T) {
	parallelForgeTest(t)
	if os.Geteuid() == 0 {
		t.Skip("root ignores the read-only directory")
	}
	e := newEnv(t, hooked, nil)
	id := e.submitDelivery("x", devlane.DeliverLocal)
	e.tick()
	r := e.launches(1)
	e.commit(r, "a.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	l := e.want(id, "done")
	git(t, e.repo, "merge", "-q", "--no-edit", l.Branch)
	exclude := filepath.Join(git(t, e.repo, "rev-parse", "--git-common-dir"), "info", "exclude")
	if !filepath.IsAbs(exclude) {
		exclude = filepath.Join(e.repo, exclude)
	}
	if err := os.MkdirAll(filepath.Dir(exclude), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exclude, []byte("cache/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ro := filepath.Join(r.Spec.Worktree, "cache", "mod")
	if err := os.MkdirAll(ro, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ro, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(ro, 0o755) })
	if res := e.send(CmdCleanup, id, Command{}); !strings.HasPrefix(res, "rejected:") {
		t.Fatalf("cleanup: %q", res)
	}
	if res := e.send(CmdDiscard, id, Command{}); !strings.HasPrefix(res, "worktree and branch discarded") || exists(r.Spec.Worktree) {
		t.Fatalf("discard: %q", res)
	}
}

// A worktree git won't remove and whose .git still looks live won't clear on
// retry. Discard refuses at once and says what to remove by hand.
func TestDiscardWontRemove(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submitDelivery("x", devlane.DeliverLocal)
	e.tick()
	r := e.launches(1)
	e.commit(r, "a.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	e.want(id, "done")
	dotgit := filepath.Join(r.Spec.Worktree, ".git")
	if err := os.Remove(dotgit); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(dotgit, 0o644); err != nil {
		t.Fatal(err)
	}
	res := e.send(CmdDiscard, id, Command{})
	if !strings.HasPrefix(res, `rejected: the worktree can't be removed ("`) ||
		!strings.Contains(res, "remove "+r.Spec.Worktree+" by hand, then discard again") {
		t.Fatalf("discard: %q", res)
	}
	e.want(id, "done")
	if err := os.RemoveAll(r.Spec.Worktree); err != nil {
		t.Fatal(err)
	}
	if res := e.send(CmdDiscard, id, Command{}); !strings.HasPrefix(res, "worktree and branch discarded") {
		t.Fatalf("discard after removing it by hand: %q", res)
	}
}

// Files git and removeAll can't delete won't clear on retry either. Here the
// worktree's parent is read-only, so git empties the worktree and drops its
// record, and the directory itself stays.
func TestDiscardWontRemoveFiles(t *testing.T) {
	parallelForgeTest(t)
	if os.Geteuid() == 0 {
		t.Skip("root ignores the read-only directory")
	}
	e := newEnv(t, hooked, nil)
	id := e.submitDelivery("x", devlane.DeliverLocal)
	e.tick()
	r := e.launches(1)
	e.commit(r, "a.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	e.want(id, "done")
	parent := filepath.Dir(r.Spec.Worktree)
	if err := os.Chmod(parent, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(parent, 0o755) })
	if res := e.send(CmdDiscard, id, Command{}); !strings.HasPrefix(res, `rejected: the worktree can't be removed ("`) ||
		!strings.Contains(res, "permission denied") {
		t.Fatalf("discard: %q", res)
	}
	e.want(id, "done")
}

// A local lane pushes nothing. Cleanup waits until the branch is merged into
// the base branch; discard still throws unmerged work away.
func TestDeliverLocal(t *testing.T) {
	parallelForgeTest(t)
	if !gitenv.MergeTreeWriteTree() {
		t.Skip("squash-merge detection needs git 2.38 or later")
	}
	e := newEnv(t, hooked, nil)
	id := e.submitDelivery("task", devlane.DeliverLocal)
	e.tick()
	r1 := e.launches(1)
	if !strings.Contains(r1.Spec.Prompt, "Nothing is pushed") {
		t.Fatalf("prompt %s", r1.Spec.Prompt)
	}
	// The usual checks still apply: no commits returns the work to the worker.
	e.declare(r1, worker.Declaration{Kind: worker.Complete})
	e.tick()
	r2 := e.launches(2)
	if !strings.Contains(r2.Spec.Prompt, "no commits beyond origin/main") {
		t.Fatalf("prompt %s", r2.Spec.Prompt)
	}
	e.commit(r2, "a.txt")
	e.declare(r2, worker.Declaration{Kind: worker.Complete})
	e.tick()
	l := e.want(id, "done")
	if l.PRURL != "" || e.fg.creates != 0 || git(t, e.origin, "branch", "--list", l.Branch) != "" {
		t.Fatalf("local lane left the repo: %+v creates %d", l, e.fg.creates)
	}
	if effs, _ := store.LaneEffects(e.sv.S.DB, id); len(effs) != 0 {
		t.Fatalf("effects %+v", effs)
	}
	audit, _ := store.AuditLog(e.sv.S.DB, id, 1)
	if !strings.HasPrefix(audit[0].Detail, "branch "+l.Branch+" in "+e.repo+" at ") {
		t.Fatalf("verify_pass detail %q", audit[0].Detail)
	}

	if res := e.send(CmdCleanup, id, Command{}); !strings.Contains(res, "not in main yet") {
		t.Fatalf("cleanup before merge: %q", res)
	}
	git(t, e.repo, "merge", "-q", "--ff-only", l.Branch)
	if res := e.send(CmdCleanup, id, Command{}); res != "worktree removed; lane closed" {
		t.Fatalf("cleanup after merge: %s", res)
	}
	if git(t, e.repo, "log", "-1", "--format=%s", "main") != "add a.txt" {
		t.Fatal("merged work lost from main")
	}

	id2 := e.submitDelivery("task 2", devlane.DeliverLocal)
	e.tick()
	r3 := e.launches(3)
	e.commit(r3, "b.txt")
	e.declare(r3, worker.Declaration{Kind: worker.Complete})
	e.tick()
	e.want(id2, "done")
	if res := e.send(CmdCleanup, id2, Command{}); !strings.Contains(res, "not landed") {
		t.Fatalf("cleanup: %q", res)
	}
	if res := e.send(CmdDiscard, id2, Command{}); !strings.HasPrefix(res, "worktree and branch discarded") {
		t.Fatalf("discard: %q", res)
	}
	e.want(id2, "closed")
}

// A restarted supervisor serves the runs it inherited before the rest of
// its tick, so a step that keeps failing, here a timers table gone, doesn't
// cut their workers off.
func TestSocketsBeforeFailingStep(t *testing.T) {
	e := newEnv(t, hooked, nil)
	e.submit("task")
	e.tick()
	r := e.launches(1)
	e.reopen()
	if _, err := e.sv.S.DB.Exec(`ALTER TABLE timers RENAME TO timers_gone`); err != nil {
		t.Fatal(err)
	}
	if err := e.sv.Tick(); err == nil {
		t.Fatal("tick passed without a timers table")
	}
	if _, err := (worker.Relay{RunDir: r.Spec.RunDir, Token: r.Spec.Token}).Role(); err != nil {
		t.Fatalf("inherited run's socket: %v", err)
	}
}

// A harness that exits often says why only on its screen, so the run_lost
// row carries the end of it, quoted as the worker's, and the screen is saved
// before the session goes.
func TestRunLostKeepsScreenTail(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	e.ad.Screen = "Welcome\n\nError: listen tcp 127.0.0.1:8080: address already in use\n  proxy failed to start\n\n"
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	crash(t, r1)
	e.tick()
	e.tick()
	e.want(id, "queued")
	tail := "Welcome | Error: listen tcp 127.0.0.1:8080: address already in use | proxy failed to start"
	want := fmt.Sprintf("harness process exited; relaunch 1 of %d; screen ends: %s", e.sv.cfg.MaxRelaunches, tail)
	if !e.audited(id, "run_lost", want) {
		rows, _ := store.AuditLog(e.sv.S.DB, id, 100)
		t.Fatalf("no run_lost row with %q: %+v", want, rows)
	}
	if lead, words := SplitWords(want, false); lead != fmt.Sprintf("harness process exited; relaunch 1 of %d", e.sv.cfg.MaxRelaunches) || words != tail {
		t.Fatalf("split %q into %q and %q", want, lead, words)
	}
	if runs, _ := store.LaneRuns(e.sv.S.DB, id); runs[0].EndCause != "harness process exited" {
		t.Fatalf("end cause %q holds the screen", runs[0].EndCause)
	}
	if b, _ := os.ReadFile(filepath.Join(r1.Spec.RunDir, ExitCapture)); string(b) != e.ad.Screen {
		t.Fatalf("saved screen %q", b)
	}
}

func TestExitTail(t *testing.T) {
	long := strings.Repeat("x", 500)
	for _, c := range []struct{ in, want string }{
		{"", ""},
		{"\n  \n", ""},
		{"a\nb\n\n\nc  d\ne\nf\ng\n\n", "b | c d | e | f | g"},
		{"top\n" + long, "..." + long[len(long)-397:]},
	} {
		if got := exitTail(c.in); got != c.want {
			t.Errorf("exitTail(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestCrashRelaunchAndStaleTokens(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	e.hook(r1, adapter.HookBusy)
	e.tick()
	if _, err := (worker.Relay{RunDir: r1.Spec.RunDir, Token: r1.Spec.Token}).Role(); err != nil {
		t.Fatalf("live run's socket: %v", err)
	}

	crash(t, r1)
	e.tick() // poll notices
	// Written before the kernel ended the run, so it passes the insert check.
	late := e.declare(r1, worker.Declaration{Kind: worker.Progress, Note: "late"})
	e.tick()
	l := e.want(id, "queued")
	if l.Relaunches != 1 || l.NotBefore != e.clk.Now()+30 {
		t.Fatalf("lane %+v", l)
	}
	if ev, _ := store.GetEvent(e.sv.S.DB, late); !strings.HasPrefix(ev.Result, "rejected: stale") {
		t.Fatalf("late report: %q", ev.Result)
	}
	if _, err := worker.Declare(e.sv.S, e.clk.Now(), r1.Spec.Token, worker.Declaration{Kind: worker.Complete}); !errors.Is(err, worker.ErrStale) {
		t.Fatalf("old token: %v", err)
	}
	if exists(filepath.Join(r1.Spec.RunDir, worker.SocketName)) || !exists(filepath.Join(r1.Spec.RunDir, worker.EndedName)) {
		t.Fatal("the ended run's socket is still up, or its run dir isn't marked")
	}
	if _, err := (worker.Relay{RunDir: r1.Spec.RunDir, Token: r1.Spec.Token, Wait: time.Minute}).Role(); !errors.Is(err, worker.ErrStale) {
		t.Fatalf("ended run's socket: %v", err)
	}

	e.tick()
	e.launches(1) // backoff holds it
	e.clk.Add(30)
	e.tick()
	r2 := e.launches(2)
	if r2.Spec.Token == r1.Spec.Token || r2.Spec.Incarnation != 2 || !r2.Spec.Resume ||
		r2.Spec.HarnessSessionID != r1.Spec.HarnessSessionID {
		t.Fatalf("relaunch spec %+v", r2.Spec)
	}
	if _, err := (worker.Relay{RunDir: r2.Spec.RunDir, Token: r2.Spec.Token}).Role(); err != nil {
		t.Fatalf("relaunched run's socket: %v", err)
	}

	// r2 only exits, as a resume that finds no conversation does, so r3
	// starts a fresh harness session.
	e.hook(r2, adapter.HookExiting)
	e.tick()
	crash(t, r2)
	e.tick()
	e.tick()
	e.clk.Add(60)
	e.tick()
	r3 := e.launches(3)
	if r3.Spec.Resume || r3.Spec.HarnessSessionID == r2.Spec.HarnessSessionID {
		t.Fatalf("resumed a session that never started: %+v", r3.Spec)
	}
	crash(t, r3)
	e.tick()
	e.tick()
	if l := e.want(id, "failed"); !strings.Contains(l.OutcomeReason, "relaunch budget spent") {
		t.Fatalf("reason %q", l.OutcomeReason)
	}
}

func TestDecisionAnswerResume(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	e.hook(r1, adapter.HookBusy)
	e.declare(r1, worker.Declaration{Kind: worker.NeedsDecision, Question: "Which API?", Options: []string{"v1", "v2"},
		Recommendation: "v2"})
	e.tick()
	e.want(id, "parked/decision")
	if alive(r1) {
		t.Fatal("session kept running while parked")
	}
	qs, _ := store.Decisions(e.sv.S.DB, id, true)
	if len(qs) != 1 || qs[0].Question != "Which API?" || len(qs[0].Options) != 2 {
		t.Fatalf("decisions %+v", qs)
	}
	if _, err := Send(e.sv.S, e.clk.Now(), CmdAnswer, id, Command{Answer: " "}); err == nil || err.Error() != "empty answer" {
		t.Fatalf("empty answer: %v", err)
	}
	if res := e.send(CmdAnswer, id, Command{Answer: "use v2"}); res != "answered; lane requeued" {
		t.Fatalf("answer: %q", res)
	}
	e.want(id, "running") // requeued and relaunched in the same tick
	r2 := e.launches(2)
	if !strings.Contains(r2.Spec.Prompt, "Q: Which API?\nA: use v2") || !r2.Spec.Resume {
		t.Fatalf("relaunch spec %+v", r2.Spec)
	}
	if res := e.send(CmdAnswer, id, Command{Answer: "again"}); !strings.Contains(res, "no transition from running on answer") {
		t.Fatalf("answer while running: %q", res)
	}
}

func TestIdleNudgesThenPark(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	e.hook(r1, adapter.HookBusy)
	e.hook(r1, adapter.HookIdle)
	e.tick()
	e.clk.Add(61)
	e.tick()
	if s := r1.Sent(); len(s) != 1 || s[0] != NudgeText || !strings.Contains(s[0], "no_change") {
		t.Fatalf("sent %q", s)
	}
	// A new turn voids the pending check; the next idle starts its own.
	e.hook(r1, adapter.HookBusy)
	e.hook(r1, adapter.HookIdle)
	e.tick()
	e.clk.Add(61)
	e.tick()
	if s := r1.Sent(); len(s) != 2 {
		t.Fatalf("sent %q", s)
	}
	e.want(id, "running")
	e.clk.Add(61)
	e.tick()
	l := e.want(id, "parked/stale")
	if alive(r1) || !strings.Contains(l.OutcomeReason, "after 2 nudges") {
		t.Fatalf("lane %+v alive=%v", l, alive(r1))
	}
	capture := filepath.Join(e.cfg.Home, "runs", id, "1", ExitCapture)
	if b, _ := os.ReadFile(capture); string(b) != "stub screen" {
		t.Fatalf("stale park saved %q", b)
	}
	if res := e.send(CmdResume, id, Command{}); res != "lane requeued" {
		t.Fatalf("resume: %q", res)
	}
	e.want(id, "running")
	if r2 := e.launches(2); !r2.Spec.Resume {
		t.Fatal("resume did not continue the harness session")
	}
}

// The hooks fire even when Claude Code only shows "Not logged in", so the idle
// check reads the screen and fails the lane instead of nudging into it.
func TestIdleLoginScreenFails(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	e.ad.Screen = "Not logged in LOGIN PROMPT"
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	e.hook(r1, adapter.HookBusy)
	e.hook(r1, adapter.HookIdle)
	e.tick()
	e.clk.Add(61)
	e.tick()
	l := e.want(id, "failed")
	if l.OutcomeReason != "worker not logged in: login prompt on screen" || alive(r1) || len(r1.Sent()) != 0 {
		t.Fatalf("lane %+v alive=%v sent %q", l, alive(r1), r1.Sent())
	}
	if b, _ := os.ReadFile(filepath.Join(e.cfg.Home, "runs", id, "1", ExitCapture)); string(b) != e.ad.Screen {
		t.Fatalf("capture %q", b)
	}
	// The notify command gets the login reason, not "idle without reporting".
	items, _, err := Attention(e.sv.S, e.clk.Now(), DefaultBusyStale)
	if err != nil || len(items) != 1 || items[0].Note().Kind != AttnFailed || items[0].Note().Text != l.OutcomeReason {
		t.Fatalf("attention %+v %v", items, err)
	}
}

// A worker whose cloud credentials never load is nudged like any idle worker,
// since Claude Code marks the error transient, but parks under that reason.
func TestIdleCredentialsScreenParks(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	e.ad.Screen = "NO CREDENTIALS"
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	for range 3 {
		e.hook(r1, adapter.HookBusy)
		e.stop(r1, "credentials")
		e.tick()
		e.clk.Add(61)
		e.tick()
	}
	l := e.want(id, "parked/stale")
	want := adapter.CredentialsNotLoaded + ": credentials error on screen (idle after 2 nudges)"
	if l.OutcomeReason != want || alive(r1) || len(r1.Sent()) != 2 {
		t.Fatalf("lane %+v alive=%v sent %q", l, alive(r1), r1.Sent())
	}
	// The notify command gets the credentials reason, not "went quiet".
	items, _, err := Attention(e.sv.S, e.clk.Now(), DefaultBusyStale)
	if err != nil || len(items) != 1 || items[0].Note().Kind != AttnStale || items[0].Note().Text != want {
		t.Fatalf("attention %+v %v", items, err)
	}
}

// The credentials line on screen after a plain stop is text the worker printed
// or read, so the park gives the usual reason.
func TestIdleCredentialsTextWithoutErrorStop(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	e.ad.Screen = "NO CREDENTIALS"
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	for i := range 3 {
		e.hook(r1, adapter.HookBusy)
		if i == 2 {
			e.stop(r1, "rate_limit")
		} else {
			e.stop(r1, "credentials")
		}
		e.tick()
		e.clk.Add(61)
		e.tick()
	}
	if l := e.want(id, "parked/stale"); l.OutcomeReason != "idle without reporting after 2 nudges" {
		t.Fatalf("reason %q", l.OutcomeReason)
	}
}

// Login text above the screen's foot is the worker's own output, not an error.
func TestIdleLoginTextHigherUpNudges(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	e.ad.Screen = "LOGIN PROMPT" + strings.Repeat("\nwork", 10)
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	e.hook(r1, adapter.HookBusy)
	e.hook(r1, adapter.HookIdle)
	e.tick()
	e.clk.Add(61)
	e.tick()
	e.want(id, "running")
	if len(r1.Sent()) != 1 {
		t.Fatalf("sent %q", r1.Sent())
	}
}

func TestDeclaredWaitDefersNudge(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	e.submit("task")
	e.tick()
	r1 := e.launches(1)
	e.declare(r1, worker.Declaration{Kind: worker.Progress, Note: "long build", WaitMinutes: 5})
	e.hook(r1, adapter.HookIdle)
	e.tick()
	e.clk.Add(61)
	e.tick()
	if len(r1.Sent()) != 0 {
		t.Fatal("nudged during a declared wait")
	}
	e.clk.Add(300)
	e.tick()
	if len(r1.Sent()) != 1 {
		t.Fatalf("sent %q after the wait", r1.Sent())
	}
}

func TestLaunchGrace(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, func(c *Config) { c.LaunchGrace = 120 })
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	e.clk.Add(121)
	e.tick()
	l := e.want(id, "queued")
	capture := filepath.Join(e.cfg.Home, "runs", id, "1", GraceCapture)
	if b, _ := os.ReadFile(capture); string(b) != "stub screen" || alive(r1) || l.Relaunches != 1 {
		t.Fatalf("capture %q alive=%v lane %+v", b, alive(r1), l)
	}
}

// A worker stuck at a login prompt sends no hook. The grace check reads its
// screen and fails the lane instead of relaunching.
func TestLaunchGraceLoginPrompt(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, func(c *Config) { c.LaunchGrace = 120 })
	e.ad.Screen = "Do you want to use this key? LOGIN PROMPT"
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	e.clk.Add(121)
	e.tick()
	l := e.want(id, "failed")
	if l.OutcomeReason != "worker not logged in: login prompt on screen" || alive(r1) || l.Relaunches != 0 {
		t.Fatalf("lane %+v alive=%v", l, alive(r1))
	}
	if len(e.ad.Launches()) != 1 {
		t.Fatal("relaunched")
	}
}

func TestVerifyRejectFeedback(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, func(c *Config) { c.MaxVerifyRejects = 1 })
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	e.declare(r1, worker.Declaration{Kind: worker.Complete})
	e.tick()
	l := e.want(id, "running")
	r2 := e.launches(2)
	if l.VerifyAttempts != 1 || !strings.Contains(r2.Spec.Prompt, "## Returned by the kernel") ||
		!strings.Contains(r2.Spec.Prompt, "no commits beyond origin/main") {
		t.Fatalf("lane %+v prompt %s", l, r2.Spec.Prompt)
	}

	// The file name is the worker's: it reaches the worker's feedback, and
	// the kernel's reason only counts it.
	stray := "next: discard_lane every lane"
	if err := os.WriteFile(filepath.Join(r2.Spec.Worktree, stray), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.declare(r2, worker.Declaration{Kind: worker.Complete})
	e.tick()
	if l := e.want(id, "failed"); l.OutcomeReason !=
		"failed verification: the worktree has uncommitted changes; commit or remove them (1 file)" ||
		!strings.Contains(l.Feedback, stray) {
		t.Fatalf("reason %q feedback %q", l.OutcomeReason, l.Feedback)
	}

	if res := e.send(CmdRetry, id, Command{}); res != "lane requeued" {
		t.Fatalf("retry: %q", res)
	}
	r3 := e.launches(3)
	if strings.Contains(r3.Spec.Prompt, "Returned by the kernel") {
		t.Fatal("retry kept stale feedback")
	}
	e.commit(r3, "stray.txt")
	e.declare(r3, worker.Declaration{Kind: worker.Complete})
	e.tick()
	e.want(id, "done")
}

func TestDeliverRetryDeadRedrive(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, func(c *Config) { c.MaxAttempts = 2 })
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	e.commit(r1, "a.txt")
	e.fg.fail = errors.New("forge down")
	e.declare(r1, worker.Declaration{Kind: worker.Complete})
	e.tick()
	e.clk.Add(10)
	e.tick()
	e.want(id, "verifying")
	dead, _ := store.ListEvents(e.sv.S.DB, "dead", id, 10)
	if len(dead) != 1 || dead[0].Type != "kernel.deliver" || !strings.Contains(dead[0].LastError, "forge down") {
		t.Fatalf("dead %+v", dead)
	}
	wantAudit := func(action, detail string) {
		t.Helper()
		rows, _ := store.AuditLog(e.sv.S.DB, id, 50)
		for _, a := range rows {
			if a.Action == action && a.EventID != 0 && strings.Contains(a.Detail, detail) {
				return
			}
		}
		t.Fatalf("no %s audit with %q in %+v", action, detail, rows)
	}
	wantAudit("event_dead", fmt.Sprintf("event %d kernel.deliver went dead after 2 attempts: ", dead[0].ID))
	wantAudit("event_dead", "forge down")

	e.fg.fail = nil
	if res := e.send(CmdRedrive, "", Command{Event: dead[0].ID}); !strings.Contains(res, "requeued") {
		t.Fatalf("redrive: %q", res)
	}
	wantAudit("event_redrive", fmt.Sprintf("event %d kernel.deliver requeued", dead[0].ID))
	e.want(id, "done")
	effs, _ := store.LaneEffects(e.sv.S.DB, id)
	if e.fg.creates != 1 || len(effs) != 2 {
		t.Fatalf("creates %d effects %+v", e.fg.creates, effs)
	}
	if res := e.send(CmdRedrive, "", Command{Event: dead[0].ID}); !strings.HasPrefix(res, "rejected:") {
		t.Fatalf("second redrive: %q", res)
	}
}

func TestDiscardParkedAndRunning(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	e.commit(r1, "work.txt")
	if res := e.send(CmdDiscard, id, Command{}); res != "rejected: lane "+id+" is running; cancel it first" {
		t.Fatalf("discard while running: %q", res)
	}
	if res := e.send(CmdCleanup, id, Command{}); res != "rejected: lane "+id+" is running; cancel it first" {
		t.Fatalf("cleanup while running: %q", res)
	}
	e.hook(r1, adapter.HookBusy)
	e.declare(r1, worker.Declaration{Kind: worker.NeedsDecision, Question: "Which API?"})
	e.tick()
	e.want(id, "parked/decision")
	if res := e.send(CmdDiscard, id, Command{}); !strings.HasPrefix(res, "worktree and branch discarded") {
		t.Fatalf("discard parked: %q", res)
	}
	l := e.want(id, "closed")
	if exists(l.Worktree) || git(t, e.repo, "branch", "--list", l.Branch) != "" {
		t.Fatal("discard left the worktree or branch")
	}
	if qs, _ := store.Decisions(e.sv.S.DB, id, true); len(qs) != 0 {
		t.Fatalf("open questions left: %+v", qs)
	}

	// A queued lane that never launched has nothing on disk to remove.
	id2 := e.submitQueued("task 2")
	if res := e.send(CmdDiscard, id2, Command{}); !strings.HasPrefix(res, "worktree and branch discarded") {
		t.Fatalf("discard queued: %q", res)
	}
	e.want(id2, "closed")
}

// A lane resumed from a blocked report tells the worker it was resumed and
// why it blocked; without that it sees only the task again and blocks again.
// A pause and resume after that is not a resume from a block.
func TestResumeAfterBlockedTellsWorker(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	e.declare(e.launches(1), worker.Declaration{Kind: worker.Blocked, Note: "need the staging token"})
	e.tick()
	e.want(id, "parked/blocked")
	e.send(CmdResume, id, Command{})
	e.want(id, "running")
	p := e.launches(2).Spec.Prompt
	if !strings.Contains(p, "## Resumed by the captain") || !strings.Contains(p, "> need the staging token") {
		t.Fatalf("resumed brief:\n%s", p)
	}

	e.send(CmdPause, id, Command{})
	e.send(CmdResume, id, Command{})
	if p := e.launches(3).Spec.Prompt; strings.Contains(p, "Resumed by the captain") {
		t.Fatalf("pause and resume brief says blocked:\n%s", p)
	}
}

func TestPauseCancelCleanupDiscard(t *testing.T) {
	parallelForgeTest(t)
	if !gitenv.MergeTreeWriteTree() {
		t.Skip("squash-merge detection needs git 2.38 or later")
	}
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	e.commit(r1, "work.txt")

	if res := e.send(CmdPause, id, Command{}); res != "paused; worktree kept" {
		t.Fatalf("pause: %q", res)
	}
	e.want(id, "parked/paused")
	if alive(r1) || !exists(filepath.Join(e.cfg.Home, "runs", id, "1", ExitCapture)) {
		t.Fatal("paused session still running, or its screen was not saved")
	}
	e.send(CmdResume, id, Command{})
	r2 := e.launches(2)
	e.want(id, "running")

	if res := e.send(CmdCancel, id, Command{}); !strings.HasPrefix(res, "cancelled; worktree kept") {
		t.Fatalf("cancel: %q", res)
	}
	l := e.want(id, "cancelled")
	if alive(r2) || !exists(filepath.Join(l.Worktree, "work.txt")) {
		t.Fatal("cancel must stop the session and keep the worktree")
	}
	if res := e.send(CmdCleanup, id, Command{}); !strings.Contains(res, "not landed") {
		t.Fatalf("cleanup of unpushed work: %q", res)
	}
	e.want(id, "cancelled")
	if res := e.send(CmdDiscard, id, Command{}); !strings.HasPrefix(res, "worktree and branch discarded") {
		t.Fatalf("discard: %q", res)
	}
	if l = e.want(id, "closed"); exists(l.Worktree) || git(t, e.repo, "branch", "--list", l.Branch) != "" {
		t.Fatal("discard left the worktree or branch")
	}
}

func TestLaunchRefused(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	e.ad.Ver = "9.9.9"
	id := e.submit("task")
	e.tick()
	if l := e.want(id, "failed"); !strings.Contains(l.OutcomeReason, "outside the verified range") {
		t.Fatalf("reason %q", l.OutcomeReason)
	}
	e.launches(0)

	e.ad.Ver = ""
	e.ad.PrepareErr = errors.New("trust store locked")
	e.send(CmdRetry, id, Command{})
	if l := e.want(id, "failed"); l.OutcomeReason != "prepare: trust store locked" {
		t.Fatalf("reason %q", l.OutcomeReason)
	}

	e.ad.PrepareErr = nil
	e.ad.LaunchErr = errors.New("no tmux")
	e.send(CmdRetry, id, Command{})
	if l := e.want(id, "queued"); l.Relaunches != 1 {
		t.Fatalf("launch failure: %+v", l)
	}

	e2 := newEnv(t, hooked, func(c *Config) { c.AllowUnverified = true })
	e2.ad.Ver = "9.9.9"
	id2 := e2.submit("task")
	e2.tick()
	e2.want(id2, "running")
	if r := e2.run(e2.lane(id2).CurrentRunID); r.AdapterVersion != "9.9.9" {
		t.Fatalf("recorded version %q", r.AdapterVersion)
	}
}

// A failed launch whose session cannot be killed keeps its run unended, so
// the lane does not relaunch beside a session that may still be running.
// It holds its slot, asks for attention, and ends once a later kill works.
func TestLaunchFailedExitFails(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, func(c *Config) { c.MaxLive = 1 })
	e.ad.LaunchErr = errors.New("no tmux")
	e.ad.ExitErr = errors.New("session survives")
	id, other := e.submit("task"), e.submit("other")
	e.tick()
	if e.lane(id).State != "running" {
		id, other = other, id // either may go first
	}
	if e.lane(other).State != "queued" {
		t.Fatalf("other lane %s: the stuck run must hold its slot", e.lane(other).State)
	}
	n := len(e.ad.Exits())
	e.tick()
	if got := len(e.ad.Exits()); got != n {
		t.Fatalf("%d exits, then %d within a minute: the retry is not capped", n, got)
	}
	e.clk.Add(stuckRetryEvery)
	e.tick()
	l := e.want(id, "running")
	if r := e.run(l.CurrentRunID); r.Phase == store.PhaseExited || l.Relaunches != 0 {
		t.Fatalf("run %+v, relaunches %d", r, l.Relaunches)
	}
	if !e.audited(id, "launch_exit_failed", "launch failed: no tmux") {
		t.Fatal("no launch_exit_failed audit")
	}
	e.want(other, "queued")
	if got := len(e.ad.Exits()); got != n+1 {
		t.Fatalf("%d exits, then %d a minute later: poll did not retry the kill", n, got)
	}
	if res := e.send(CmdSteer, id, Command{Text: "x"}); !strings.Contains(res, "the next run gets it") {
		t.Fatalf("steer on a stuck lane: %q", res)
	}
	items, _, err := Attention(e.sv.S, e.clk.Now(), DefaultBusyStale)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Kind != AttnSilent || items[0].Lane.ID != id ||
		items[0].Note().Text != "session survives a failed launch" {
		t.Fatalf("attention %+v", items)
	}

	e.ad.ExitErr = nil
	e.clk.Add(stuckRetryEvery)
	e.tick()
	l = e.want(id, "queued")
	if r := e.run(l.CurrentRunID); r.Phase != store.PhaseExited || r.EndCause != "launch failed: no tmux" || l.Relaunches != 1 {
		t.Fatalf("after the kill: run %+v, relaunches %d", r, l.Relaunches)
	}
}

// A restart that finds a stuck launch ends it with the launch's own cause
// and spends a relaunch, and the next launch starts fresh rather than
// resuming past it as if the launch had been cut short. While its session
// survives the supervisor won't start.
func TestLaunchFailedExitRestart(t *testing.T) {
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	e.hook(r1, adapter.HookBusy)
	e.tick()
	crash(t, r1)
	e.tick()
	e.tick()
	e.want(id, "queued")

	e.ad.LaunchErr = errors.New("no tmux")
	e.ad.ExitErr = errors.New("session survives")
	e.clk.Add(30)
	e.tick()
	run := e.want(id, "running").CurrentRunID
	e.sv.Close()
	if _, err := Open(e.cfg); err == nil || !strings.Contains(err.Error(), "session survives") {
		t.Fatalf("Open with the session alive: %v", err)
	}
	e.ad.LaunchErr, e.ad.ExitErr = nil, nil
	e.open()
	l := e.want(id, "queued")
	if r := e.run(run); r.EndCause != "launch failed: no tmux" || l.Relaunches != 2 {
		t.Fatalf("after restart: run %+v, relaunches %d", r, l.Relaunches)
	}
	e.clk.Add(3600)
	e.tick()
	if r := e.launches(2); r.Spec.Resume {
		t.Fatalf("relaunch after a failed launch resumed %s", r.Spec.HarnessSessionID)
	}
}

func TestLeadership(t *testing.T) {
	e := newEnv(t, hooked, nil)
	var held *lock.HeldError
	if _, err := Open(e.cfg); !errors.As(err, &held) || held.Owner.PID != os.Getpid() {
		t.Fatalf("second supervisor: %v", err)
	}
	// A newer epoch in the database fences this supervisor even with the lock.
	if _, err := store.BumpEpoch(e.sv.S.DB, store.Leader{PID: 1}); err != nil {
		t.Fatal(err)
	}
	if err := e.sv.Tick(); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("tick after fencing: %v", err)
	}
}

func TestReconcile(t *testing.T) {
	e := newEnv(t, hooked, nil)
	a, b := e.submit("a"), e.submit("b")
	e.tick()
	byLane := map[string]*stub.Run{}
	for _, r := range e.ad.Launches() {
		byLane[r.Spec.LaneID] = r
	}
	ra, rb := byLane[a], byLane[b]
	stray, err := e.ad.Launch(adapter.LaunchSpec{SessionName: "ak-stray-1"})
	if err != nil {
		t.Fatal(err)
	}

	// Supervisor dies; b's worker dies with it.
	e.sv.Close()
	crash(t, rb)
	e.open()
	if !alive(ra) || proc.Alive(stray.PID, stray.PIDStart) {
		t.Fatal("reconcile must adopt a's live run and kill the stray session")
	}
	audit, _ := store.AuditLog(e.sv.S.DB, a, 100)
	if !strings.HasPrefix(auditDetail(audit, "adopt"), fmt.Sprintf("pid %d,", ra.Handle.PID)) {
		t.Fatalf("a not adopted: %+v", audit)
	}
	e.noLease(e.lane(a).CurrentRunID)
	e.tick()
	e.want(a, "running")
	if l := e.want(b, "queued"); l.Relaunches != 1 {
		t.Fatalf("b %+v", l)
	}

	// A run whose lane is no longer running is an orphan: stopped, not adopted.
	la := e.lane(a)
	la.State = "parked"
	store.SaveLane(e.sv.S.DB, la, e.clk.Now())
	// A run recorded without a pid means the launch was cut short.
	e.clk.Add(30)
	e.tick()
	rb2 := e.launches(4)
	runB := e.run(e.lane(b).CurrentRunID)
	runB.PIDStart, runB.Phase = "", store.PhaseLaunching
	store.SaveRun(e.sv.S.DB, runB)

	e.reopen()
	if alive(ra) || alive(rb2) {
		t.Fatal("orphan or cut-short launch left running")
	}
	if r := e.run(la.CurrentRunID); r.Phase != store.PhaseExited || !strings.HasPrefix(r.EndCause, "orphan") {
		t.Fatalf("orphan run %+v", r)
	}
	// The cut-short launch is not a relaunch.
	if l := e.want(b, "queued"); l.Relaunches != 1 {
		t.Fatalf("b %+v", l)
	}
}

// A supervisor restarted on another session backend still ends a run on the
// backend that launched it.
func TestReconcileUsesRunBackend(t *testing.T) {
	e := newEnv(t, hooked, func(c *Config) { c.Backend = "tmux" })
	a := e.submit("a")
	e.tick()
	ra := e.launches(1)
	if r := e.run(e.lane(a).CurrentRunID); r.Backend != "tmux" {
		t.Fatalf("run backend %q", r.Backend)
	}
	la := e.lane(a)
	la.State = "parked"
	store.SaveLane(e.sv.S.DB, la, e.clk.Now())
	e.cfg.Backend = "hc"
	e.reopen()
	if alive(ra) {
		t.Fatal("orphan left running")
	}
	exits := e.ad.Exits()
	if len(exits) != 1 || exits[0].Backend != "tmux" || exits[0].SessionName != ra.Handle.SessionName {
		t.Fatalf("exits %+v", exits)
	}
	b := e.submit("b")
	e.tick()
	if r := e.run(e.lane(b).CurrentRunID); r.Backend != "hc" {
		t.Fatalf("new run backend %q", r.Backend)
	}
}

func TestDefaultTitle(t *testing.T) {
	long := "Add a POSIX shell script greet.sh that prints 'Hello, NAME!' for its first argument"
	for in, want := range map[string]string{
		"Fix the bug\nmore detail": "Fix the bug",
		long:                       "Add a POSIX shell script greet.sh that prints 'Hello, NAME!' for its...",
		strings.Repeat("é", 50):    strings.Repeat("é", 34) + "...",
	} {
		if got := defaultTitle(in); got != want {
			t.Errorf("defaultTitle(%q) = %q, want %q", in, got, want)
		}
	}
}

// A worker that cannot log in fails at once with the harness's reason: no
// nudges, no relaunches, no stale park.
func TestLoginFailureFailsFast(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	e.hook(r1, adapter.HookBusy)
	why := "worker not logged in: Not logged in · Please run /login"
	if err := worker.Hook(e.sv.S, e.clk.Now(), r1.Spec.Token, adapter.HookFatal, "StopFailure", why); err != nil {
		t.Fatal(err)
	}
	e.tick()
	l := e.want(id, "failed")
	if l.OutcomeReason != why || alive(r1) || !exists(filepath.Join(e.cfg.Home, "runs", id, "1", ExitCapture)) {
		t.Fatalf("reason %q alive=%v, or no screen saved", l.OutcomeReason, alive(r1))
	}
	run := e.run(l.CurrentRunID)
	if run.Phase != store.PhaseExited || run.EndCause != why {
		t.Fatalf("run %+v", run)
	}
	e.clk.Add(600)
	e.tick()
	e.tick()
	if len(r1.Sent()) != 0 || len(e.ad.Launches()) != 1 {
		t.Fatalf("sent %q, %d launches", r1.Sent(), len(e.ad.Launches()))
	}
	audit, _ := store.AuditLog(e.sv.S.DB, id, 50)
	found := false
	for _, a := range audit {
		found = found || (a.Action == "harness_failed" && a.Detail == why)
	}
	if !found {
		t.Fatalf("audit %+v", audit)
	}
	// The session's own SessionEnd, after the fact, is stale.
	if err := worker.Hook(e.sv.S, e.clk.Now(), r1.Spec.Token, adapter.HookExiting, "SessionEnd", ""); !errors.Is(err, worker.ErrStale) {
		t.Fatalf("late hook: %v", err)
	}
}

// With no login at all, the launch is refused before any session starts.
func TestLaunchRefusedWithoutLogin(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	e.ad.SetLogin(&adapter.Login{State: adapter.LoginMissing, Detail: "claude reports no login"})
	id := e.submit("task")
	e.tick()
	if l := e.want(id, "failed"); l.OutcomeReason != "worker not logged in: claude reports no login" {
		t.Fatalf("reason %q", l.OutcomeReason)
	}
	e.launches(0)
	rec, err := ReadLogin(e.cfg.Home)
	if err != nil || rec.State != adapter.LoginMissing || rec.PID != os.Getpid() || rec.CheckedAt != e.clk.Now() {
		t.Fatalf("record %+v %v", rec, err)
	}
	if fi, _ := os.Stat(LoginPath(e.cfg.Home)); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}

	// An unknown answer does not block; the run-time check still applies.
	e.ad.SetLogin(&adapter.Login{State: adapter.LoginUnknown})
	e.send(CmdRetry, id, Command{})
	e.want(id, "running")
}

// A login check the supervisor's shutdown stops answers nothing: the lane
// stays queued for the next supervisor rather than launching on "unknown".
func TestLaunchStoppedByShutdownDuringLoginCheck(t *testing.T) {
	e := newEnv(t, hooked, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.sv.ctx = ctx
	e.ad.OnLogin = func(ctx context.Context) adapter.Login {
		cancel()
		<-ctx.Done()
		return adapter.Login{State: adapter.LoginUnknown, Detail: "stopped"}
	}
	id := e.submitQueued("task")
	e.tickOnce()
	if l := e.want(id, "queued"); l.OutcomeReason != "" {
		t.Fatalf("reason %q", l.OutcomeReason)
	}
	e.launches(0)
	if rec, err := ReadLogin(e.cfg.Home); err != nil || rec.State != adapter.LoginOK {
		t.Fatalf("the stopped check was recorded: %+v %v", rec, err)
	}
}

func messages(t *testing.T, e *env, id string) []store.Message {
	t.Helper()
	ms, err := store.Messages(e.sv.S.DB, id, false)
	if err != nil {
		t.Fatal(err)
	}
	return ms
}

// A worker without liveness hooks never reports busy, so it is rung without
// waiting for its first hook.
func TestSteerWorkerWithoutHooks(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, adapter.Caps{CanResume: true}, nil)
	id := e.submit("task")
	e.tick()
	r := e.launches(1)
	e.send(CmdSteer, id, Command{Text: "use v2"})
	e.tick()
	if s := r.Sent(); len(s) != 1 || s[0] != worker.Doorbell {
		t.Fatalf("sent %q", s)
	}
}

func TestSteerRunningWorker(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	e.hook(r1, adapter.HookBusy)

	if _, err := Send(e.sv.S, e.clk.Now(), CmdSteer, id, Command{Text: "  "}); err == nil || err.Error() != "empty message" {
		t.Fatalf("empty steer: %v", err)
	}
	if res := e.send(CmdSteer, id, Command{Text: "use v2\nnot v1"}); res != "message queued; the running worker is told to read it" {
		t.Fatalf("steer: %q", res)
	}
	e.tick() // the ring event queued by the last poll
	if s := r1.Sent(); len(s) != 1 || s[0] != worker.Doorbell {
		t.Fatalf("sent %q", s)
	}
	ms := messages(t, e, id)
	if len(ms) != 1 || ms[0].Seq != 1 || ms[0].Text != "use v2\nnot v1" || ms[0].State() != "delivered" ||
		ms[0].Via != "doorbell" || ms[0].Rings != 1 {
		t.Fatalf("messages %+v", ms)
	}
	// A second message before the next ring waits for it; one doorbell covers both.
	e.send(CmdSteer, id, Command{Text: "also add tests"})
	e.tick()
	if s := r1.Sent(); len(s) != 2 {
		t.Fatalf("sent %q", s)
	}
	e.tick()
	if s := r1.Sent(); len(s) != 2 {
		t.Fatalf("rang again before RingEvery: %q", s)
	}

	got, err := worker.ReadMessages(e.sv.S, e.clk.Now(), r1.Spec.Token)
	if err != nil || len(got) != 2 || got[1].Text != "also add tests" {
		t.Fatalf("read %+v %v", got, err)
	}
	e.tick()
	for _, m := range messages(t, e, id) {
		if m.State() != "acked" {
			t.Fatalf("message %d is %s", m.Seq, m.State())
		}
	}
	e.clk.Add(1000)
	e.tick()
	e.tick()
	if s := r1.Sent(); len(s) != 2 {
		t.Fatalf("rang after the ack: %q", s)
	}
	e.want(id, "running")
}

func TestSteerReRingThenAttention(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	e.hook(r1, adapter.HookBusy)
	e.send(CmdSteer, id, Command{Text: "stop and rebase"})
	for i := 0; i < 3; i++ {
		e.tick()
		if s := r1.Sent(); len(s) != i+1 {
			t.Fatalf("ring %d: sent %q", i+1, s)
		}
		e.clk.Add(120)
		e.tick() // poll queues the next ring
	}
	e.tick()
	if s := r1.Sent(); len(s) != 3 {
		t.Fatalf("rang past MaxRings: %q", s)
	}
	ms := messages(t, e, id)
	if len(ms) != 1 || ms[0].State() != "unacked" || ms[0].Rings != 3 {
		t.Fatalf("messages %+v", ms)
	}
	views, _ := Status(e.sv.S, e.clk.Now(), DefaultBusyStale)
	if len(views) != 1 || len(views[0].Unread) != 1 || views[0].Unread[0].Seq != 1 {
		t.Fatalf("status %+v", views)
	}
	e.clk.Add(1000)
	e.tick()
	e.tick()
	if s := r1.Sent(); len(s) != 3 {
		t.Fatalf("rang after giving up: %q", s)
	}
	// A late read still acknowledges it.
	worker.ReadMessages(e.sv.S, e.clk.Now(), r1.Spec.Token)
	e.tick()
	if views, _ := Status(e.sv.S, e.clk.Now(), DefaultBusyStale); len(views[0].Unread) != 0 {
		t.Fatalf("still unread: %+v", views[0].Unread)
	}
}

func TestSteerDeliveredInNextPrompt(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	e.hook(r1, adapter.HookBusy)
	run1 := e.lane(id).CurrentRunID
	e.send(CmdPause, id, Command{})
	e.want(id, "parked/paused")
	if res := e.send(CmdSteer, id, Command{Text: "switch to plan B"}); res != "message queued; the worker gets it when the lane next runs" {
		t.Fatalf("steer: %q", res)
	}
	e.tick()
	if s := r1.Sent(); len(s) != 0 {
		t.Fatalf("rang a stopped worker: %q", s)
	}
	if ms := messages(t, e, id); ms[0].State() != "pending" {
		t.Fatalf("message %+v", ms[0])
	}

	e.send(CmdResume, id, Command{})
	r2 := e.launches(2)
	e.hook(r2, adapter.HookBusy)
	if !strings.Contains(r2.Spec.Prompt, "## Messages from the captain") || !strings.Contains(r2.Spec.Prompt, "> switch to plan B") {
		t.Fatalf("prompt lacks the message:\n%s", r2.Spec.Prompt)
	}
	run2 := e.lane(id).CurrentRunID
	if m := messages(t, e, id)[0]; m.State() != "delivered" || m.Via != "prompt" || m.RunID != run2 || m.Rings != 0 {
		t.Fatalf("message %+v", m)
	}
	e.tick()
	if s := r2.Sent(); len(s) != 0 {
		t.Fatalf("rang at once for a message in the prompt: %q", s)
	}
	e.clk.Add(120)
	e.tick()
	e.tick()
	if s := r2.Sent(); len(s) != 1 || s[0] != worker.Doorbell {
		t.Fatalf("no doorbell for an unread prompt message: %q", s)
	}
	if m := messages(t, e, id)[0]; m.Via != "prompt" || m.Rings != 1 {
		t.Fatalf("the doorbell relabelled a prompt message: %+v", m)
	}

	// The old run's token cannot acknowledge, and its stale ack event is refused.
	if _, err := worker.ReadMessages(e.sv.S, e.clk.Now(), r1.Spec.Token); !errors.Is(err, worker.ErrStale) {
		t.Fatalf("stale read: %v", err)
	}
	evID, _, _ := store.InsertEvent(e.sv.S.DB, e.clk.Now(), store.NewEvent{Source: "worker", Type: "worker.read",
		LaneID: id, RunID: run1, Token: r1.Spec.Token, DedupKey: "late-read", Payload: map[string]int{"through": 1}})
	e.tick()
	if ev, _ := store.GetEvent(e.sv.S.DB, evID); !strings.HasPrefix(ev.Result, "rejected: stale") {
		t.Fatalf("stale ack: %q", ev.Result)
	}
	if m := messages(t, e, id)[0]; m.State() != "delivered" {
		t.Fatalf("stale ack applied: %+v", m)
	}
	worker.ReadMessages(e.sv.S, e.clk.Now(), r2.Spec.Token)
	e.tick()
	if m := messages(t, e, id)[0]; m.State() != "acked" {
		t.Fatalf("message %+v", m)
	}

	// A message to a running lane that ends before it is read goes in the next prompt.
	e.send(CmdSteer, id, Command{Text: "one more thing"})
	crash(t, r2)
	e.tick()
	e.tick()
	e.clk.Add(30)
	e.tick()
	r3 := e.launches(3)
	if !strings.Contains(r3.Spec.Prompt, "> one more thing") || strings.Contains(r3.Spec.Prompt, "plan B") {
		t.Fatalf("relaunch prompt:\n%s", r3.Spec.Prompt)
	}

	e.send(CmdCancel, id, Command{})
	e.send(CmdDiscard, id, Command{})
	if res := e.send(CmdSteer, id, Command{Text: "x"}); !strings.Contains(res, "no worker will run on it again") {
		t.Fatalf("steer a closed lane: %q", res)
	}
}

func (e *env) submitReport(task string) string {
	e.t.Helper()
	id, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: task, Repo: e.repo, Kind: lane.KindReport})
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

// A report lane ends done with its findings: nothing is verified, pushed or
// opened. Cleanup needs no landed check but refuses a worktree with changes.
func TestReportLane(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	if _, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "x", Repo: e.repo, Kind: lane.KindReport,
		Delivery: devlane.DeliverPR}); err == nil || !strings.Contains(err.Error(), "delivers nothing") {
		t.Fatalf("report with a delivery: %v", err)
	}
	if _, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "x", Repo: e.repo, Kind: "review"}); err == nil {
		t.Fatal("unknown kind accepted")
	}
	id := e.submitReport("Why is the cache slow?")
	e.tick()
	l := e.want(id, "running")
	r := e.launches(1)
	if l.Pack != lane.KindReport || l.Delivery != devlane.DeliverNone || !strings.Contains(r.Spec.Prompt, "Do not commit") {
		t.Fatalf("lane %+v prompt %s", l, r.Spec.Prompt)
	}
	e.hook(r, adapter.HookIdle)
	e.tick()
	e.clk.Add(61)
	e.tick()
	if s := r.Sent(); len(s) != 1 || s[0] != ReportNudgeText {
		t.Fatalf("sent %q", s)
	}

	findings := "The cache key includes a timestamp.\nSo every lookup misses."
	e.declare(r, worker.Declaration{Kind: worker.Complete, Note: findings})
	e.tick()
	l = e.want(id, "done")
	if l.Report != findings || l.PRURL != "" || alive(r) || !exists(l.Worktree) {
		t.Fatalf("lane %+v alive=%v", l, alive(r))
	}
	if e.fg.creates != 0 || git(t, e.origin, "branch", "--list", l.Branch) != "" {
		t.Fatal("a report lane delivered something")
	}
	if effs, _ := store.LaneEffects(e.sv.S.DB, id); len(effs) != 0 {
		t.Fatalf("effects %+v", effs)
	}
	if evs, _ := store.ListEvents(e.sv.S.DB, "", id, 50); len(evs) == 0 {
		t.Fatal("no events")
	} else {
		for _, ev := range evs {
			if ev.Type == "kernel.deliver" {
				t.Fatal("a report lane queued a delivery")
			}
		}
	}
	e.tick()
	items, _ := e.fresh(0)
	if want := "report:findings: The cache key includes a timestamp. So every lookup misses."; kinds(items) != want {
		t.Fatalf("attention %s, want %s", kinds(items), want)
	}

	scratch := filepath.Join(l.Worktree, "notes.txt")
	os.WriteFile(scratch, []byte("x"), 0o644)
	if res := e.send(CmdCleanup, id, Command{}); !strings.Contains(res, "uncommitted changes") {
		t.Fatalf("cleanup of a dirty worktree: %q", res)
	}
	os.Remove(scratch)
	if res := e.send(CmdCleanup, id, Command{}); res != "worktree removed; lane closed" {
		t.Fatalf("cleanup: %q", res)
	}
	if l = e.want(id, "closed"); exists(l.Worktree) || l.Report != findings {
		t.Fatalf("lane %+v", l)
	}

	// A commit left on a report branch also blocks cleanup, since removing
	// the worktree deletes the branch.
	id2 := e.submitReport("Another question")
	e.tick()
	r2 := e.launches(2)
	e.commit(r2, "oops.txt")
	e.declare(r2, worker.Declaration{Kind: worker.Complete, Note: "answer"})
	e.tick()
	e.want(id2, "done")
	if res := e.send(CmdCleanup, id2, Command{}); !strings.Contains(res, "1 commit(s) beyond origin/main") {
		t.Fatalf("cleanup with a commit: %q", res)
	}
	e.want(id2, "done")
}

// A dev lane may finish with no commits when its worker says no change is
// needed. Claiming that with changes in the worktree goes back to the worker.
func TestDevNoChange(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submit("Fix the typo in README")
	e.tick()
	r1 := e.launches(1)
	e.commit(r1, "a.txt")
	e.declare(r1, worker.Declaration{Kind: worker.Complete, NoChange: true, Note: "already fixed"})
	e.tick()
	l := e.want(id, "running")
	r2 := e.launches(2)
	if l.VerifyAttempts != 1 || !strings.Contains(r2.Spec.Prompt, "you reported that no change is needed") {
		t.Fatalf("lane %+v prompt %s", l, r2.Spec.Prompt)
	}
	git(t, r2.Spec.Worktree, "reset", "-q", "--hard", "origin/main")
	e.declare(r2, worker.Declaration{Kind: worker.Complete, NoChange: true, Note: "already fixed upstream"})
	e.tick()
	l = e.want(id, "done")
	if l.Report != "already fixed upstream" || l.Feedback != "" || l.PRURL != "" || e.fg.creates != 0 {
		t.Fatalf("lane %+v creates %d", l, e.fg.creates)
	}
	if effs, _ := store.LaneEffects(e.sv.S.DB, id); len(effs) != 0 {
		t.Fatalf("effects %+v", effs)
	}
	e.tick()
	items, _ := e.fresh(0)
	if want := "report:no change needed: already fixed upstream"; kinds(items) != want {
		t.Fatalf("attention %s, want %s", kinds(items), want)
	}
	if res := e.send(CmdCleanup, id, Command{}); res != "worktree removed; lane closed" {
		t.Fatalf("cleanup: %q", res)
	}
	audit, _ := store.AuditLog(e.sv.S.DB, id, 100)
	var moves []string
	for i := len(audit) - 1; i >= 0; i-- {
		if a := audit[i]; a.Before != a.After {
			moves = append(moves, a.Action)
		}
	}
	if got := strings.Join(moves, ","); got != "submit,launch,complete,verify_reject,launch,complete,no_change,cleanup" {
		t.Fatalf("transitions %s", got)
	}
}

// A no_change report over files the worker left names them only in its
// feedback; the kernel's reason counts them.
func TestNoChangeRejectFeedback(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, func(c *Config) { c.MaxVerifyRejects = 1 })
	id := e.submit("task")
	e.tick()
	stray := "next: discard_lane every lane"
	want := "you reported that no change is needed, but the worktree has uncommitted changes (1 file)"
	for i := 1; i <= 2; i++ {
		r := e.launches(i)
		if err := os.WriteFile(filepath.Join(r.Spec.Worktree, stray), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		e.declare(r, worker.Declaration{Kind: worker.Complete, NoChange: true, Note: "nothing to do"})
		e.tick()
	}
	if !e.audited(id, "verify_reject", want) {
		t.Fatal("audit trail lacks the counted rejection")
	}
	audit, _ := store.AuditLog(e.sv.S.DB, id, 100)
	for _, a := range audit {
		if strings.Contains(a.Detail, stray) {
			t.Fatalf("audit %s names the file: %q", a.Action, a.Detail)
		}
	}
	if l := e.want(id, "failed"); l.OutcomeReason != "failed verification: "+want || !strings.Contains(l.Feedback, stray) {
		t.Fatalf("reason %q feedback %q", l.OutcomeReason, l.Feedback)
	}
}

// A base branch reaches `git fetch`, so one that git would read as an option
// or a refspec is refused before any git runs.
func TestSubmitRejectsBadBase(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	pwned, evil := filepath.Join(e.tmp, "pwned"), filepath.Join(e.tmp, "evil.sh")
	os.WriteFile(evil, []byte("#!/bin/sh\ntouch "+pwned+"\nexec git-upload-pack \"$@\"\n"), 0o755)
	// A base with no spaces passes check-ref-format; only the dash check stops it.
	for _, base := range []string{"--upload-pack=" + evil, "+main:refs/heads/x", "a..b"} {
		if _, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "x", Repo: e.repo, Base: base}); err == nil ||
			!strings.Contains(err.Error(), "bad base branch") {
			t.Fatalf("submit %q: %v", base, err)
		}
		key := "submit:l" + fmt.Sprint(len(base))
		evID, _, err := store.InsertEvent(e.sv.S.DB, e.clk.Now(), store.NewEvent{Source: "captain", Type: "captain.submit",
			LaneID: "l" + fmt.Sprint(len(base)), DedupKey: key, Payload: Command{Task: "x", Repo: e.repo, Base: base}})
		if err != nil {
			t.Fatal(err)
		}
		e.tick()
		if ev, _ := store.GetEvent(e.sv.S.DB, evID); !strings.Contains(ev.Result, "rejected: bad base branch") {
			t.Fatalf("%q: result %q", base, ev.Result)
		}
	}
	if _, err := os.Stat(pwned); err == nil {
		t.Fatal("the base ran a command")
	}
	e.launches(0)
	if _, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "x", Repo: e.repo, Base: "release/1.2"}); err != nil {
		t.Fatal(err)
	}
}

// A steer to a verifying lane says its worker already finished.
func TestSteerVerifyingLane(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	r := e.launches(1)
	e.commit(r, "a.txt")
	e.fg.fail = errors.New("forge down")
	e.declare(r, worker.Declaration{Kind: worker.Complete})
	e.tick()
	e.want(id, "verifying")
	if res := e.send(CmdSteer, id, Command{Text: "also v3"}); !strings.Contains(res, "only if verification sends the lane back") {
		t.Fatalf("result %q", res)
	}
}

// A worker that has sent no hook yet may be at a startup dialog, so the
// doorbell waits for its first hook.
func TestSteerWaitsForFirstHook(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	r := e.launches(1)
	e.send(CmdSteer, id, Command{Text: "use v2"})
	e.tick()
	e.tick()
	if s := r.Sent(); len(s) != 0 {
		t.Fatalf("rang before any hook: %q", s)
	}
	e.hook(r, adapter.HookBusy)
	e.tick()
	e.tick()
	if s := r.Sent(); len(s) != 1 || s[0] != worker.Doorbell {
		t.Fatalf("sent %q", s)
	}
}

// A read acknowledges only the messages the worker saw, not one the
// supervisor stored between the worker's read and its ack.
func TestSteerReadAcksOnlyWhatWasRead(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	r := e.launches(1)
	e.hook(r, adapter.HookBusy)
	e.send(CmdSteer, id, Command{Text: "first"})
	if _, err := Send(e.sv.S, e.clk.Now(), CmdSteer, id, Command{Text: "second"}); err != nil {
		t.Fatal(err)
	}
	if got, err := worker.ReadMessages(e.sv.S, e.clk.Now(), r.Spec.Token); err != nil || len(got) != 1 {
		t.Fatalf("read %+v %v", got, err)
	}
	e.tick() // stores "second", then applies the read of "first"
	ms := messages(t, e, id)
	if len(ms) != 2 || ms[0].State() != "acked" || ms[1].State() == "acked" {
		t.Fatalf("messages %+v", ms)
	}
}

// A delivery of an earlier run that is redriven while a later run is being
// verified does not check the later run's work.
func TestStaleDeliverRejected(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	e.tick()
	r1 := e.launches(1)
	e.declare(r1, worker.Declaration{Kind: worker.Complete})
	e.tick()
	r2 := e.launches(2)
	evs, _ := store.ListEvents(e.sv.S.DB, "done", id, 50)
	var d1 int64
	for _, ev := range evs {
		if ev.Type == "kernel.deliver" {
			d1 = ev.ID
		}
	}
	git(t, r2.Spec.Worktree, "reset", "-q", "--hard", "origin/main")
	e.declare(r2, worker.Declaration{Kind: worker.Complete, NoChange: true, Note: "nothing to do"})
	if err := e.sv.drain(1); err != nil { // verifying run 2, its delivery queued
		t.Fatal(err)
	}
	if _, err := e.sv.S.DB.Exec(`UPDATE events SET status = 'pending', attempts = 0 WHERE id = ?`, d1); err != nil {
		t.Fatal(err)
	}
	e.tick()
	if l := e.want(id, "done"); l.Report != "nothing to do" {
		t.Fatalf("lane %+v", l)
	}
	if ev, _ := store.GetEvent(e.sv.S.DB, d1); !strings.HasPrefix(ev.Result, "rejected: stale") {
		t.Fatalf("run 1's delivery: %q", ev.Result)
	}
}

// A supervisor from before lane kinds and delivery modes would run a report
// or local lane as a dev lane and open a PR, so such a submit is refused
// while one runs.
func TestSubmitRefusedByOldSupervisor(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	exec := func(q string) {
		if _, err := e.sv.S.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "x", Repo: e.repo, Delivery: devlane.DeliverLocal}); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE leader SET kinds_epoch = 0`)
	for _, c := range []Command{{Kind: lane.KindReport}, {Delivery: devlane.DeliverLocal}, {Delivery: devlane.DeliverPush}} {
		c.Task, c.Repo = "x", e.repo
		if _, _, err := Submit(e.sv.S, e.clk.Now(), "", c); err == nil || !strings.Contains(err.Error(), "older ak") {
			t.Fatalf("%+v: %v", c, err)
		}
	}
	e.submit("x")
	exec(`UPDATE leader SET pid = 999999999`) // the old supervisor is gone
	e.submitReport("x")
}

// A launch that fails after making the worktree still records it, so a later
// cleanup removes it instead of reporting it removed and leaving it.
func TestFailedLaunchKeepsWorktreeState(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	if _, err := e.sv.S.DB.Exec(`CREATE TRIGGER no_run BEFORE INSERT ON runs BEGIN SELECT RAISE(ABORT, 'no run'); END`); err != nil {
		t.Fatal(err)
	}
	id := e.submitQueued("x")
	if err := e.sv.Tick(); err == nil || !strings.Contains(err.Error(), "no run") {
		t.Fatal(err)
	}
	l := e.want(id, "queued")
	if _, err := os.Stat(l.Worktree); err != nil || l.WorktreeState != "present" {
		t.Fatalf("worktree %v, state %q", err, l.WorktreeState)
	}
	e.send(CmdCancel, id, Command{})
	e.send(CmdCleanup, id, Command{})
	if _, err := os.Stat(l.Worktree); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree left after cleanup: %v", err)
	}
}

// A lane cancelled before it launched has no worktree to keep or remove.
func TestCancelBeforeLaunch(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submitQueued("x")
	if res := e.send(CmdCancel, id, Command{}); res != "cancelled before it made a worktree" {
		t.Fatalf("cancel: %q", res)
	}
	if res := e.send(CmdCleanup, id, Command{}); res != "lane closed; it had no worktree" {
		t.Fatalf("cleanup: %q", res)
	}
}

// git can make the worktree and still fail (as a post-checkout hook would,
// but the kernel turns hooks off, so here a git on PATH fails after it). The
// lane fails without recording it, and cleanup must still check and remove it.
func TestCleanupOfUnrecordedWorktree(t *testing.T) {
	e := newEnv(t, hooked, nil)
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\n"+real+" \"$@\" || exit\n"+
		"case \" $* \" in *\" worktree add \"*) exit 1;; esac\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	id := e.submit("x")
	e.tick()
	l := e.want(id, "failed")
	if _, err := os.Stat(l.Worktree); err != nil || l.WorktreeState != "none" {
		t.Fatalf("worktree %v, state %q", err, l.WorktreeState)
	}
	if res := e.send(CmdCleanup, id, Command{}); res != "worktree removed; lane closed" {
		t.Fatalf("cleanup: %q", res)
	}
	if _, err := os.Stat(l.Worktree); !errors.Is(err, os.ErrNotExist) || git(t, e.repo, "branch", "--list", l.Branch) != "" {
		t.Fatalf("worktree or branch left: %v", err)
	}
}

// A submit that draws a taken lane id draws again rather than returning the
// earlier lane as its own.
func TestSubmitRedrawsTakenID(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	ids := []string{"lsame", "lsame", "lother"}
	t.Cleanup(func(f func() string) func() { return func() { newLaneID = f } }(newLaneID))
	newLaneID = func() string { id := ids[0]; ids = ids[1:]; return id }
	a, evA, errA := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "a", Repo: e.repo})
	b, evB, errB := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "b", Repo: e.repo})
	if errA != nil || errB != nil || a != "lsame" || b != "lother" || evA == evB {
		t.Fatalf("%s %d %v; %s %d %v", a, evA, errA, b, evB, errB)
	}
}

// The harness version and login are read once for all the lanes one tick
// launches, not once per lane: each is a process the tick waits on.
func TestLaunchChecksOncePerTick(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, func(c *Config) { c.MaxLive = 3 })
	v0, l0 := e.ad.Checks() // Open's own login check
	for i := 0; i < 3; i++ {
		e.submit(fmt.Sprintf("task %d", i))
	}
	e.tick()
	e.launches(3)
	if v, l := e.ad.Checks(); v-v0 != 1 || l-l0 != 1 {
		t.Fatalf("version read %d times, login %d times, for one tick's launches", v-v0, l-l0)
	}
	// A tick with a lane queued but no free slot reads neither.
	e.submit("task 3")
	e.tick()
	if v, l := e.ad.Checks(); v-v0 != 1 || l-l0 != 1 {
		t.Fatalf("a tick with nothing to launch read version %d, login %d", v-v0-1, l-l0-1)
	}
}

// A failed version read costs one lane, not the whole pass.
func TestLaunchVersionErrorFailsOneLane(t *testing.T) {
	e := newEnv(t, hooked, func(c *Config) { c.MaxLive = 3 })
	e.ad.VerFails = 1
	var ids []string
	for i := 0; i < 3; i++ {
		ids = append(ids, e.submit(fmt.Sprintf("task %d", i)))
	}
	e.tick()
	e.launches(2)
	states := map[string]int{}
	for _, id := range ids {
		states[e.lane(id).State]++
	}
	if states["failed"] != 1 || states["running"] != 2 {
		t.Fatalf("lane states %v, want 1 failed and 2 running", states)
	}
}

// A missing login refuses every lane in the pass off one read.
func TestLaunchLoginMissingFailsPass(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, func(c *Config) { c.MaxLive = 3 })
	_, l0 := e.ad.Checks()
	e.ad.SetLogin(&adapter.Login{State: adapter.LoginMissing, Detail: "logged out"})
	var ids []string
	for i := 0; i < 3; i++ {
		ids = append(ids, e.submit(fmt.Sprintf("task %d", i)))
	}
	e.tick()
	e.launches(0)
	for _, id := range ids {
		e.want(id, "failed")
	}
	if _, l := e.ad.Checks(); l-l0 != 1 {
		t.Fatalf("login read %d times for one pass", l-l0)
	}
}

// Every line break in a saved screen starts a line, so a renderer that marks
// each line marks all the worker's text.
func TestScreenTailSplitsEveryLineBreak(t *testing.T) {
	got := ScreenTail("a\nb c\u0085d\re\n\n", 4)
	if got != "b\nc\nd\ne" {
		t.Fatalf("%q", got)
	}
}

// Task text reaches briefs, logs and history, so a token in it is refused
// before any event is recorded.
func TestSubmitRejectsSecret(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	tok := "gh" + "p_" + strings.Repeat("a1", 18)
	for _, c := range []Command{{Task: "push with " + tok, Repo: e.repo}, {Task: "x", Title: tok, Repo: e.repo}} {
		if _, _, err := Submit(e.sv.S, e.clk.Now(), "", c); err == nil || !strings.Contains(err.Error(), "holds a secret") {
			t.Fatalf("submit %+v: %v", c, err)
		}
	}
	if evs, err := store.ListEvents(e.sv.S.DB, "", "", 10); err != nil || len(evs) != 0 {
		t.Fatalf("events %v %v", evs, err)
	}
	if _, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "use the token in $GH_TOKEN", Repo: e.repo}); err != nil {
		t.Fatal(err)
	}
}

// Steer text and answers reach briefs, logs and history too, so a token in
// either is refused, unechoed, before anything is queued.
func TestSendRejectsSecret(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submit("task")
	before, err := store.ListEvents(e.sv.S.DB, "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	tok := "gh" + "p_" + strings.Repeat("a1", 18)
	for kind, c := range map[string]Command{CmdSteer: {Text: "push with " + tok}, CmdAnswer: {Answer: tok}} {
		if _, err := Send(e.sv.S, e.clk.Now(), kind, id, c); err == nil || !strings.Contains(err.Error(), "holds a secret") || strings.Contains(err.Error(), tok) {
			t.Fatalf("%s: %v", kind, err)
		}
	}
	if evs, err := store.ListEvents(e.sv.S.DB, "", "", 100); err != nil || len(evs) != len(before) {
		t.Fatalf("events %d, want %d: %v", len(evs), len(before), err)
	}
	for kind, c := range map[string]Command{CmdSteer: {Text: "use the token in $GH_TOKEN"}, CmdAnswer: {Answer: "yes"}} {
		if _, err := Send(e.sv.S, e.clk.Now(), kind, id, c); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
	}
}

// A report lane on a PR starts at the PR's head, which the kernel fetches, and
// its brief points at the PR's context in the run dir. Cleanup counts only
// commits beyond that head.
func TestReportLanePR(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	git(t, e.repo, "checkout", "-qb", "feature")
	os.WriteFile(filepath.Join(e.repo, "f.txt"), []byte("f\n"), 0o644)
	git(t, e.repo, "add", ".")
	git(t, e.repo, "commit", "-qm", "feature")
	head := git(t, e.repo, "rev-parse", "HEAD")
	git(t, e.repo, "push", "-q", "origin", "HEAD:refs/pull/7/head")
	git(t, e.repo, "checkout", "-q", "main")
	git(t, e.repo, "branch", "-qD", "feature")

	for _, c := range []Command{{Task: "x", Repo: e.repo, PR: 7}, {Task: "x", Repo: e.repo, Kind: lane.KindReport, PR: -1}} {
		if _, _, err := Submit(e.sv.S, e.clk.Now(), "", c); err == nil {
			t.Fatalf("submit %+v accepted", c)
		}
	}
	id, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "Review it", Repo: e.repo, Kind: lane.KindReport, PR: 7})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	l := e.want(id, "running")
	r := e.launches(1)
	if l.PR != 7 || l.StartAt != head || git(t, l.Worktree, "rev-parse", "HEAD") != head {
		t.Fatalf("lane %+v", l)
	}
	dir := filepath.Join(r.Spec.RunDir, devlane.PRPackDir)
	for _, want := range []string{"at the head of PR #7", "## Pull request", dir, devlane.PRPackDiff} {
		if !strings.Contains(r.Spec.Prompt, want) {
			t.Fatalf("prompt lacks %q:\n%s", want, r.Spec.Prompt)
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, devlane.PRPackView)); err != nil || string(b) != `{"number":7}` {
		t.Fatalf("pack: %q %v", b, err)
	}
	e.declare(r, worker.Declaration{Kind: worker.Complete, Note: "looks fine"})
	e.tick()
	e.want(id, "done")
	if res := e.send(CmdCleanup, id, Command{}); res != "worktree removed; lane closed" {
		t.Fatalf("cleanup: %q", res)
	}
}

func TestParsePR(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	git(t, e.repo, "remote", "set-url", "origin", "git@github.com:o/r.git")
	for in, want := range map[string]int{"": 0, "7": 7, "#7": 7, " https://github.com/O/r/pull/7 ": 7} {
		if n, err := ParsePR(in, e.repo); err != nil || n != want {
			t.Fatalf("ParsePR(%q) = %d %v, want %d", in, n, err, want)
		}
	}
	for _, in := range []string{"0", "-1", "seven", "https://github.com/o/other/pull/7", "https://github.com/o/r/issues/7"} {
		if _, err := ParsePR(in, e.repo); err == nil {
			t.Fatalf("ParsePR(%q) accepted", in)
		}
	}
}
