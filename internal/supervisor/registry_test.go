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
		id, _, err := Submit(e.sv.S, e.clk.Now(), c)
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
