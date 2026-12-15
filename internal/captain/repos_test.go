package captain

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/proc"
	"github.com/venkata91/agent-kernel/internal/store"
)

// repoKit is a store and a checkout of a bare origin, without a supervisor.
func repoKit(t *testing.T) (c *client, s *store.Store, home, origin, repo string) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "ak test")
	t.Setenv("GIT_COMMITTER_NAME", "ak test")
	t.Setenv("GIT_AUTHOR_EMAIL", "ak@example.invalid")
	t.Setenv("GIT_COMMITTER_EMAIL", "ak@example.invalid")
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	origin, repo, home = filepath.Join(tmp, "web.git"), filepath.Join(tmp, "app"), filepath.Join(tmp, "home")
	git(t, tmp, "init", "-q", "--bare", "-b", "main", origin)
	git(t, tmp, "clone", "-q", origin, repo)
	git(t, repo, "commit", "-q", "--allow-empty", "-m", "init")
	git(t, repo, "push", "-q", "origin", "HEAD:main")
	os.MkdirAll(home, 0o700)
	s, err := store.Open(filepath.Join(home, "ak.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return connect(t, &Service{S: s, Home: home}), s, home, origin, repo
}

func TestAddListRemoveRepo(t *testing.T) {
	c, s, home, origin, repo := repoKit(t)
	c.ok("list_repos", nil, "no repos registered")
	c.ok("add_repo", map[string]any{"path": filepath.Join(repo, "."), "delivery": "local", "base": "dev"},
		"registered repo app.", repo+" (your checkout)", "delivery: local, enforced", "base: dev")
	if out, isErr := c.call("add_repo", map[string]any{"path": repo, "origin": origin}); !isErr ||
		!strings.Contains(out, "not both") {
		t.Fatalf("%v %s", isErr, out)
	}
	if out, isErr := c.call("add_repo", map[string]any{"path": repo, "delivery": "fax"}); !isErr {
		t.Fatalf("bad delivery taken: %s", out)
	}
	// The same path again renames it and clears enforcement, keeping base.
	c.ok("add_repo", map[string]any{"path": repo, "name": "front", "delivery": "any"},
		"updated repo front.", "delivery: any", "base: dev")

	c.ok("add_repo", map[string]any{"origin": origin}, "cloned and registered repo web.", "(a clone the kernel made)")
	clone := ManagedDir(home, "web")
	if _, err := os.Stat(filepath.Join(clone, ".git")); err != nil {
		t.Fatal(err)
	}
	if out, isErr := c.call("add_repo", map[string]any{"origin": origin, "name": "web3"}); !isErr ||
		!strings.Contains(out, "already cloned as repo web") {
		t.Fatalf("%v %s", isErr, out)
	}
	if out, isErr := c.call("add_repo", map[string]any{"origin": origin + "x", "name": "front"}); !isErr ||
		!strings.Contains(out, "taken") {
		t.Fatalf("%v %s", isErr, out)
	}
	out := c.ok("list_repos", nil, "front  "+repo, "web  "+clone, "origin: "+origin)
	if strings.Index(out, "front") > strings.Index(out, "web  ") {
		t.Fatalf("not sorted:\n%s", out)
	}

	// A lane not yet closed blocks removal; a closed one doesn't.
	l := &store.Lane{ID: "l1", Repo: clone, Pack: "dev", Title: "t", Task: "t", BaseBranch: "main", Branch: "ak/l1",
		State: "parked"}
	if err := store.InsertLane(s.DB, l); err != nil {
		t.Fatal(err)
	}
	c.ok("list_repos", nil, "lanes: l1 parked")
	if out, isErr := c.call("remove_repo", map[string]any{"name": "web"}); !isErr || !strings.Contains(out, "l1 parked") {
		t.Fatalf("%v %s", isErr, out)
	}
	s.DB.Exec(`UPDATE lanes SET state = 'closed' WHERE id = 'l1'`)

	// So does work in the clone no remote has.
	git(t, clone, "commit", "-q", "--allow-empty", "-m", "local only")
	if out, isErr := c.call("remove_repo", map[string]any{"name": "web"}); !isErr ||
		!strings.Contains(out, "commits no remote has") {
		t.Fatalf("%v %s", isErr, out)
	}
	git(t, clone, "reset", "-q", "--hard", "origin/main")
	os.WriteFile(filepath.Join(clone, "x"), []byte("x"), 0o644)
	if out, isErr := c.call("remove_repo", map[string]any{"name": "web"}); !isErr ||
		!strings.Contains(out, "uncommitted changes") {
		t.Fatalf("%v %s", isErr, out)
	}
	os.Remove(filepath.Join(clone, "x"))

	c.ok("remove_repo", map[string]any{"name": "web"}, "deleted the kernel's clone")
	if _, err := os.Stat(clone); !os.IsNotExist(err) {
		t.Fatalf("clone still there: %v", err)
	}
	c.ok("remove_repo", map[string]any{"name": "front"}, "untouched")
	if _, err := os.Stat(repo); err != nil {
		t.Fatal(err)
	}
	if out, isErr := c.call("remove_repo", map[string]any{"name": "front"}); !isErr || !strings.Contains(out, "no repo named") {
		t.Fatalf("%v %s", isErr, out)
	}
}

func TestRemoveRepoWaitsForSubmit(t *testing.T) {
	c, s, _, _, repo := repoKit(t)
	c.ok("add_repo", map[string]any{"path": repo})
	store.InsertEvent(s.DB, 1, store.NewEvent{Source: "captain", Type: "captain.submit", DedupKey: "s1",
		Payload: map[string]string{"repo": repo}})
	if out, isErr := c.call("remove_repo", map[string]any{"name": "app"}); !isErr ||
		!strings.Contains(out, "not handled yet") {
		t.Fatalf("%v %s", isErr, out)
	}
}

func TestRepoNameFromURL(t *testing.T) {
	for in, want := range map[string]string{"git@github.com:o/web.git": "web", "https://x/o/api/": "api",
		"/srv/git/tools.git": "tools", "host:proj": "proj"} {
		if got := repoNameFromURL(in); got != want {
			t.Errorf("%s: %q", in, got)
		}
	}
}

func TestSubmitTaskByName(t *testing.T) {
	home, repo, s := kernel(t)
	c := connect(t, &Service{S: s, Home: home, Wait: 10 * time.Second})
	c.ok("add_repo", map[string]any{"path": repo, "name": "app", "delivery": "local"}, "registered repo app.")
	c.ok("submit_task", map[string]any{"repo": "app", "task": "add hello.txt"}, "queued lane", repo, "delivery local")
	if out, isErr := c.call("submit_task", map[string]any{"repo": "app", "task": "x", "delivery": "pr"}); !isErr ||
		!strings.Contains(out, "delivery local only") {
		t.Fatalf("%v %s", isErr, out)
	}
	if out, isErr := c.call("submit_task", map[string]any{"repo": "nope", "task": "x"}); !isErr ||
		!strings.Contains(out, "no repo named nope") {
		t.Fatalf("%v %s", isErr, out)
	}
}

func TestRepoAccount(t *testing.T) {
	_, s, home, _, repo := repoKit(t)
	ghDir := t.TempDir()
	t.Setenv("FAKE_GH_DIR", ghDir)
	fakeGH, _ := filepath.Abs("../../demo/fake-gh")
	c := connect(t, &Service{S: s, Home: home, Setup: &Setup{Home: home, GH: fakeGH}})
	git(t, repo, "remote", "set-url", "--push", "origin", "https://github.com/o/r.git")

	if out, isErr := c.call("add_repo", map[string]any{"path": repo, "account": "-bad"}); !isErr {
		t.Fatalf("bad account taken: %s", out)
	}
	c.ok("add_repo", map[string]any{"path": repo, "account": "bob"}, "github account: bob")
	c.ok("list_repos", nil, "github account: bob")

	// bob has no gh login: a pr or push submit is refused, a local one isn't.
	out, isErr := c.call("submit_task", map[string]any{"repo": repo, "task": "x"})
	if !isErr || !strings.Contains(out, "not submitted") || !strings.Contains(out, "gh auth login --hostname github.com") {
		t.Fatalf("%v %s", isErr, out)
	}
	if out, isErr := c.call("submit_task", map[string]any{"repo": repo, "task": "x", "delivery": "push"}); !isErr ||
		!strings.Contains(out, "not submitted") || !strings.Contains(out, "gh auth login --hostname github.com") {
		t.Fatalf("push delivery: %v %s", isErr, out)
	}
	c.ok("submit_task", map[string]any{"repo": repo, "task": "x", "delivery": "local"}, "queued as event")

	// A login that can't push is refused too; one that can is let through.
	os.MkdirAll(filepath.Join(ghDir, "accounts"), 0o700)
	os.WriteFile(filepath.Join(ghDir, "accounts", "bob"), []byte("tok-bob\n"), 0o600)
	if out, isErr := c.call("submit_task", map[string]any{"repo": repo, "task": "x"}); !isErr ||
		!strings.Contains(out, "cannot push to o/r") {
		t.Fatalf("%v %s", isErr, out)
	}
	os.MkdirAll(filepath.Join(ghDir, "push"), 0o700)
	os.WriteFile(filepath.Join(ghDir, "push", "tok-bob"), nil, 0o600)
	out = c.ok("submit_task", map[string]any{"repo": repo, "task": "x"}, "queued as event")
	if strings.Contains(out, "tok-bob") {
		t.Fatalf("token in the reply: %s", out)
	}
	if err := store.InsertLane(s.DB, &store.Lane{ID: "l1", Title: "t", State: "running", Repo: repo}); err != nil {
		t.Fatal(err)
	}
	c.ok("show_lane", map[string]any{"lane": "l1"}, "github account: bob")

	out = c.ok("add_repo", map[string]any{"path": repo, "account": "none"})
	if strings.Contains(out, "github account") {
		t.Fatalf("account not cleared: %s", out)
	}
	// Only none itself clears it: a login that starts with none is a login.
	c.ok("add_repo", map[string]any{"path": repo, "account": "nonealice"}, "github account: nonealice")
}

// A repo's account is saved with its registration, or neither is.
func TestRepoAccountWithRegistration(t *testing.T) {
	c, s, _, origin, repo := repoKit(t)
	if _, err := s.DB.Exec(`CREATE TRIGGER no_account BEFORE UPDATE OF account ON repos
		BEGIN SELECT RAISE(ABORT, 'no account'); END`); err != nil {
		t.Fatal(err)
	}
	if out, isErr := c.call("add_repo", map[string]any{"path": repo, "account": "bob"}); !isErr {
		t.Fatalf("registered without its account: %s", out)
	}
	if out, isErr := c.call("add_repo", map[string]any{"origin": origin, "account": "bob"}); !isErr {
		t.Fatalf("cloned without its account: %s", out)
	}
	c.ok("list_repos", nil, "no repos registered")
	if _, err := s.DB.Exec(`DROP TRIGGER no_account`); err != nil {
		t.Fatal(err)
	}
	// The account joins the checks the repo already has.
	if _, err := devlane.UpdateRepoConfig(s, 1, repo, func(rc *devlane.RepoConfig) { rc.Review = true }); err != nil {
		t.Fatal(err)
	}
	c.ok("add_repo", map[string]any{"path": repo, "account": "bob"}, "github account: bob")
	if rc, err := devlane.LoadRepoConfig(s.DB, repo); err != nil || !rc.Review || rc.Account != "bob" {
		t.Fatalf("%+v %v", rc, err)
	}
}

// A repo added by origin under a home reached through a symlink is
// registered where lanes look it up, so its account still applies.
func TestRepoAccountSymlinkedHome(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("FAKE_GH_DIR", t.TempDir())
	tmp := t.TempDir()
	origin, real, home := filepath.Join(tmp, "web.git"), filepath.Join(tmp, "real"), filepath.Join(tmp, "home")
	git(t, tmp, "init", "-q", "--bare", "-b", "main", origin)
	os.MkdirAll(real, 0o700)
	if err := os.Symlink(real, home); err != nil {
		t.Skip(err)
	}
	s, err := store.Open(filepath.Join(home, "ak.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	fakeGH, _ := filepath.Abs("../../demo/fake-gh")
	c := connect(t, &Service{S: s, Home: home, Setup: &Setup{Home: home, GH: fakeGH}})
	c.ok("add_repo", map[string]any{"origin": origin, "account": "bob"}, "github account: bob")

	root, err := devlane.RepoRoot(ManagedDir(home, "web"))
	if err != nil {
		t.Fatal(err)
	}
	if rc, err := devlane.LoadRepoConfig(s.DB, root); err != nil || rc.Account != "bob" {
		t.Fatalf("account not found at %s: %+v %v", root, rc, err)
	}
	git(t, root, "remote", "set-url", "--push", "origin", "https://github.com/o/r.git")
	if out, isErr := c.call("submit_task", map[string]any{"repo": "web", "task": "x"}); !isErr ||
		!strings.Contains(out, "not submitted") {
		t.Fatalf("submit not checked as bob: %v %s", isErr, out)
	}

	// So is a checkout added by a path through the symlink.
	app := filepath.Join(home, "app")
	git(t, tmp, "clone", "-q", origin, app)
	c.ok("add_repo", map[string]any{"path": app, "account": "carol"}, "github account: carol")
	if root, err = devlane.RepoRoot(app); err != nil {
		t.Fatal(err)
	}
	if rc, err := devlane.LoadRepoConfig(s.DB, root); err != nil || rc.Account != "carol" {
		t.Fatalf("account not found at %s: %+v %v", root, rc, err)
	}
}

// An account isn't set while a supervisor too old to use it runs the repo's
// work: it would go on delivering that work as the default login.
func TestRepoAccountOldLeader(t *testing.T) {
	c, s, _, _, repo := repoKit(t)
	c.ok("add_repo", map[string]any{"path": repo}, "registered repo app.")
	if _, err := store.BumpEpoch(s.DB, store.Leader{PID: os.Getpid(), PIDStart: proc.StartTime(os.Getpid())}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`UPDATE leader SET account_epoch = 0`); err != nil {
		t.Fatal(err)
	}
	c.ok("add_repo", map[string]any{"path": repo, "account": "bob"}, "github account: bob") // no work yet
	c.ok("add_repo", map[string]any{"path": repo, "account": "none"}, "updated repo app.")
	if err := store.InsertLane(s.DB, &store.Lane{ID: "l1", Pack: "dev", Title: "t", Task: "do", Repo: repo,
		BaseBranch: "main", Branch: "ak/l1", State: "running"}); err != nil {
		t.Fatal(err)
	}
	if out, isErr := c.call("add_repo", map[string]any{"path": repo, "account": "bob"}); !isErr ||
		!strings.Contains(out, "older ak") {
		t.Fatalf("%v %s", isErr, out)
	}
	if rc, err := devlane.LoadRepoConfig(s.DB, repo); err != nil || rc.Account != "" {
		t.Fatalf("%+v %v", rc, err)
	}
	if _, err := s.DB.Exec(`UPDATE leader SET account_epoch = epoch`); err != nil {
		t.Fatal(err)
	}
	c.ok("add_repo", map[string]any{"path": repo, "account": "bob"}, "github account: bob")
}
