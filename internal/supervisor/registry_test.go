package supervisor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
)

func TestSubmitByRegistry(t *testing.T) {
	e := newEnv(t, adapter.Caps{HookLiveness: true}, nil)
	git(t, e.repo, "push", "-q", "origin", "HEAD:dev")
	if err := store.InsertRepo(e.sv.S.DB, &store.Repo{Name: "web", Path: e.repo, Delivery: "local", Base: "dev"}); err != nil {
		t.Fatal(err)
	}
	submit := func(c Command) (string, error) {
		c.Task = "x"
		id, _, err := Submit(e.sv.S, e.clk.Now(), "", c)
		return id, err
	}
	id, err := submit(Command{Repo: "web"})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	if l := e.lane(id); l.Repo != e.repo || l.Delivery != "local" || l.BaseBranch != "dev" {
		t.Fatalf("%+v", l)
	}
	// By path too, and the submit's own base wins.
	id, err = submit(Command{Repo: e.repo + "/.", Base: "main", Delivery: "local"})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	if l := e.lane(id); l.Delivery != "local" || l.BaseBranch != "main" {
		t.Fatalf("%+v", l)
	}
	if _, err := submit(Command{Repo: e.repo, Delivery: "pr"}); err == nil || !strings.Contains(err.Error(), "delivery local only") {
		t.Fatalf("%v", err)
	}
	// A report lane delivers nothing, so the enforced delivery doesn't apply.
	if _, err := submit(Command{Repo: "web", Kind: "report"}); err != nil {
		t.Fatal(err)
	}
	if _, err := submit(Command{Repo: "nope"}); err == nil || !strings.Contains(err.Error(), "no repo named nope") {
		t.Fatalf("%v", err)
	}

	// A client from before the registry sends a path and its own delivery.
	ev, _, err := store.InsertEvent(e.sv.S.DB, e.clk.Now(), store.NewEvent{Source: "captain", Type: "captain." + CmdSubmit,
		LaneID: "lold1", DedupKey: "old1", Payload: Command{Task: "x", Repo: e.repo, Delivery: "push"}})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	if got, _ := store.GetEvent(e.sv.S.DB, ev); !strings.Contains(got.Result, "delivery local only") {
		t.Fatalf("%+v", got)
	}
}

// A report on a PR URL can name a registered repo: ParsePR checks the URL
// against the registered checkout's origin.
func TestParsePRByRegistry(t *testing.T) {
	e := newEnv(t, adapter.Caps{HookLiveness: true}, nil)
	git(t, e.repo, "remote", "set-url", "origin", "git@github.com:o/r.git")
	if err := store.InsertRepo(e.sv.S.DB, &store.Repo{Name: "web", Path: e.repo}); err != nil {
		t.Fatal(err)
	}
	if d := RepoDir(e.sv.S.DB, " web "); d != e.repo {
		t.Fatalf("RepoDir(web) = %q", d)
	}
	if d := RepoDir(e.sv.S.DB, e.repo); d != e.repo {
		t.Fatalf("RepoDir(path) = %q", d)
	}
	if n, err := ParsePR("https://github.com/o/r/pull/7", RepoDir(e.sv.S.DB, "web")); err != nil || n != 7 {
		t.Fatalf("ParsePR = %d %v", n, err)
	}
}

// A supervisor from before accounts would push as gh's active account, so a
// submit for a repo with one is refused while it runs.
func TestCheckAccountRefusedByOldSupervisor(t *testing.T) {
	e := newEnv(t, hooked, nil)
	if _, err := devlane.UpdateRepoConfig(e.sv.S, 1, e.repo, func(rc *devlane.RepoConfig) { rc.Account = "bob" }); err != nil {
		t.Fatal(err)
	}
	c := Command{Task: "x", Repo: e.repo}
	if err := CheckAccount(e.sv.S.DB, "", c); err != nil && strings.Contains(err.Error(), "older ak") {
		t.Fatalf("this supervisor refused: %v", err)
	}
	if _, err := e.sv.S.DB.Exec(`UPDATE leader SET account_epoch = 0`); err != nil {
		t.Fatal(err)
	}
	if err := CheckAccount(e.sv.S.DB, "", c); err == nil || !strings.Contains(err.Error(), "older ak") {
		t.Fatalf("old supervisor: %v", err)
	}
	c.Delivery = devlane.DeliverLocal
	if err := CheckAccount(e.sv.S.DB, "", c); err != nil {
		t.Fatalf("local delivery: %v", err)
	}
}

// The account check reads the path the submit queues, and a repo with an
// account whose checkout it can't read is refused, not let through.
func TestCheckAccountPath(t *testing.T) {
	e := newEnv(t, hooked, nil)
	if _, err := devlane.UpdateRepoConfig(e.sv.S, 1, e.repo, func(rc *devlane.RepoConfig) { rc.Account = "bob" }); err != nil {
		t.Fatal(err)
	}
	t.Chdir(e.repo)
	if err := CheckAccount(e.sv.S.DB, "", Command{Task: "x", Repo: "./missing-dir/.."}); err == nil {
		t.Fatal("a path through a missing dir skipped the account check")
	}
	gone := filepath.Join(t.TempDir(), "gone")
	os.Mkdir(gone, 0o700)
	if err := store.InsertRepo(e.sv.S.DB, &store.Repo{Name: "gone", Path: gone}); err != nil {
		t.Fatal(err)
	}
	if err := devlane.SetRepoAccount(e.sv.S.DB, gone, "bob"); err != nil {
		t.Fatal(err)
	}
	if err := CheckAccount(e.sv.S.DB, "", Command{Task: "x", Repo: "gone"}); err == nil ||
		!strings.Contains(err.Error(), "can't be read") {
		t.Fatalf("unreadable checkout: %v", err)
	}
}

// A submit by a path inside a repo with an account, or by a symlink to it,
// queues the repo's registered path, so an ak from before accounts can't
// lead while it waits.
func TestSubmitQueuesRegisteredPath(t *testing.T) {
	e := newEnv(t, hooked, nil)
	root, err := devlane.RepoRoot(e.repo)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := devlane.UpdateRepoConfig(e.sv.S, 1, root, func(rc *devlane.RepoConfig) { rc.Account = "bob" }); err != nil {
		t.Fatal(err)
	}
	os.Mkdir(filepath.Join(root, "sub"), 0o700)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	const old = `INSERT INTO leader (id, epoch, pid, pid_start, boot_id, host, acquired_at, kinds_epoch, verify_epoch,
		judge_epoch, act_epoch, follow_epoch) VALUES (1, 1, 9, 's', 'b', 'h', 1, 1, 1, 1, 1, 1)
		ON CONFLICT(id) DO UPDATE SET epoch = epoch + 1, kinds_epoch = epoch + 1, verify_epoch = epoch + 1,
		judge_epoch = epoch + 1, act_epoch = epoch + 1, follow_epoch = epoch + 1, pid = excluded.pid`
	for _, repo := range []string{filepath.Join(root, "sub"), link} {
		if _, err := e.sv.S.DB.Exec(`UPDATE events SET status = 'done'`); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "x", Repo: repo, Delivery: devlane.DeliverLocal}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.sv.S.DB.Exec(old); err == nil || !strings.Contains(err.Error(), "github account") {
			t.Fatalf("older ak led with a submit by %s queued: %v", repo, err)
		}
	}
}

// A submit in a lane's worktree of a repo with an account is refused, by the
// account check and by Submit; one of a repo without an account isn't.
func TestSubmitInAccountLaneWorktree(t *testing.T) {
	e := newEnv(t, hooked, nil)
	root, err := devlane.RepoRoot(e.repo)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := devlane.UpdateRepoConfig(e.sv.S, 1, root, func(rc *devlane.RepoConfig) { rc.Review = true }); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, root, "worktree", "add", "-q", "-b", "ak/wt", wt)
	if wt, err = devlane.RepoRoot(wt); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertLane(e.sv.S.DB, &store.Lane{ID: "wt", Title: "t", State: "running", Repo: root,
		Worktree: wt}); err != nil {
		t.Fatal(err)
	}
	c := Command{Task: "x", Repo: wt, Delivery: devlane.DeliverLocal}
	if _, _, err := Submit(e.sv.S, e.clk.Now(), "", c); err != nil {
		t.Fatalf("no account: %v", err)
	}
	if _, err := devlane.UpdateRepoConfig(e.sv.S, 1, root, func(rc *devlane.RepoConfig) { rc.Account = "bob" }); err != nil {
		t.Fatal(err)
	}
	if err := CheckAccount(e.sv.S.DB, "", Command{Task: "x", Repo: wt}); err == nil || !strings.Contains(err.Error(), "lane's worktree") {
		t.Fatalf("account check: %v", err)
	}
	if _, _, err := Submit(e.sv.S, e.clk.Now(), "", c); err == nil || !strings.Contains(err.Error(), "lane's worktree") {
		t.Fatalf("submit: %v", err)
	}
	// Registered on its own before that was refused, by path and by name.
	if err := store.InsertRepo(e.sv.S.DB, &store.Repo{Name: "legacy", Path: wt}); err != nil {
		t.Fatal(err)
	}
	for _, repo := range []string{wt, "legacy"} {
		c.Repo = repo
		if _, _, err := Submit(e.sv.S, e.clk.Now(), "", c); err == nil || !strings.Contains(err.Error(), "lane's worktree") {
			t.Fatalf("submit to the registered worktree %s: %v", repo, err)
		}
		if err := CheckAccount(e.sv.S.DB, "", Command{Task: "x", Repo: repo}); err == nil ||
			!strings.Contains(err.Error(), "lane's worktree") {
			t.Fatalf("account check of the registered worktree %s: %v", repo, err)
		}
	}
}

// A submit event queued by a client from before the account check, here past
// Submit, which doesn't check the account, is refused by the supervisor.
func TestSubmitEventChecksAccount(t *testing.T) {
	e := newEnv(t, hooked, nil)
	if _, err := devlane.UpdateRepoConfig(e.sv.S, 1, e.repo, func(rc *devlane.RepoConfig) { rc.Account = "bob" }); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_GH_DIR", t.TempDir())
	fakeGH, _ := filepath.Abs("../../demo/fake-gh")
	e.sv.cfg.CheckAccount = func(q store.Q, c Command) error { return CheckAccount(q, fakeGH, c) }
	git(t, e.repo, "remote", "set-url", "origin", "https://github.com/o/r.git")
	id, evID, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "x", Repo: e.repo})
	if err != nil {
		t.Fatal(err)
	}
	e.tickOnce()
	if ev, _ := store.GetEvent(e.sv.S.DB, evID); !strings.Contains(ev.Result, "rejected: not submitted") ||
		!strings.Contains(ev.Result, "no gh login for account bob") {
		t.Fatalf("event: %+v", ev)
	}
	if _, err := store.GetLane(e.sv.S.DB, id); err == nil {
		t.Fatal("the lane was made")
	}
}

// A submit event whose account check gets no answer, such as gh not running,
// is tried again, not refused.
func TestSubmitEventAccountUnchecked(t *testing.T) {
	e := newEnv(t, hooked, nil)
	if _, err := devlane.UpdateRepoConfig(e.sv.S, 1, e.repo, func(rc *devlane.RepoConfig) { rc.Account = "bob" }); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "no-gh")
	e.sv.cfg.CheckAccount = func(q store.Q, c Command) error { return CheckAccount(q, missing, c) }
	git(t, e.repo, "remote", "set-url", "origin", "https://github.com/o/r.git")
	id, evID, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "x", Repo: e.repo})
	if err != nil {
		t.Fatal(err)
	}
	e.tickOnce()
	ev, _ := store.GetEvent(e.sv.S.DB, evID)
	if ev.Status != "pending" || ev.Attempts != 1 || strings.Contains(ev.Result, "rejected") ||
		!strings.Contains(ev.LastError, "could not be checked") {
		t.Fatalf("event: %+v", ev)
	}
	if _, err := store.GetLane(e.sv.S.DB, id); err == nil {
		t.Fatal("the lane was made")
	}
}
