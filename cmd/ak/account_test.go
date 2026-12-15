package main

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/adapter/stub"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/supervisor"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// TestAccountTokenStaysOutOfWorkers runs a pr lane on a repo with a GitHub
// account. The kernel opens the PR with the account's token, and the token
// never reaches the worker's environment, brief or run files, nor ak.db or
// the supervisor's log.
func TestAccountTokenStaysOutOfWorkers(t *testing.T) {
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	for k, v := range map[string]string{"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "ak test", "GIT_COMMITTER_NAME": "ak test",
		"GIT_AUTHOR_EMAIL": "ak@example.invalid", "GIT_COMMITTER_EMAIL": "ak@example.invalid"} {
		t.Setenv(k, v)
	}
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	origin, repo, home := filepath.Join(tmp, "origin.git"), filepath.Join(tmp, "repo"), filepath.Join(tmp, "home")
	run("init", "-q", "--bare", "-b", "main", origin)
	run("clone", "-q", origin, repo)
	os.WriteFile(filepath.Join(repo, "README"), []byte("hi\n"), 0o644)
	run("-C", repo, "add", ".")
	run("-C", repo, "commit", "-qm", "init")
	run("-C", repo, "push", "-q", "origin", "HEAD:main")
	run("-C", repo, "remote", "set-head", "origin", "main")

	const token = "gho_accountTokenSentinel0123456789"
	ghDir := filepath.Join(tmp, "gh")
	os.MkdirAll(filepath.Join(ghDir, "accounts"), 0o700)
	os.WriteFile(filepath.Join(ghDir, "accounts", "alice"), []byte(token+"\n"), 0o600)
	t.Setenv("FAKE_GH_DIR", ghDir)
	fakeGH, _ := filepath.Abs("../../demo/fake-gh")

	var logBuf bytes.Buffer
	var logMu sync.Mutex
	ad := &stub.Adapter{Capability: adapter.Caps{HookLiveness: true, CanResume: true}}
	sv, err := supervisor.Open(supervisor.Config{Home: home, AKBin: "/bin/false", Adapter: ad,
		Forge: devlane.GH{Bin: fakeGH}, Log: log.New(lockedWriter{&logMu, &logBuf}, "", 0), Backend: "stub",
		ExitTimeout: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InsertRepo(sv.S.DB, &store.Repo{Name: "repo", Path: repo, Origin: origin}); err != nil {
		t.Fatal(err)
	}
	if _, err := devlane.UpdateRepoConfig(sv.S, 1, repo, func(rc *devlane.RepoConfig) {
		rc.Account, rc.NoFollow = "alice", true
	}); err != nil {
		t.Fatal(err)
	}
	devlane.UseAccounts(sv.S.DB, fakeGH)
	t.Cleanup(func() { devlane.UseAccounts(nil, "") })

	var seen []string // what a worker could see, gathered while it runs
	var seenMu sync.Mutex
	ad.Behave = func(r *stub.Run) {
		seenMu.Lock()
		defer seenMu.Unlock()
		seen = append(seen, strings.Join(os.Environ(), "\n"), fmt.Sprintf("%+v", r.Spec))
		filepath.WalkDir(r.Spec.RunDir, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				b, _ := os.ReadFile(p)
				seen = append(seen, p+":\n"+string(b))
			}
			return nil
		})
		os.WriteFile(filepath.Join(r.Spec.Worktree, "hello.txt"), []byte("hi\n"), 0o644)
		exec.Command("git", "-C", r.Spec.Worktree, "add", ".").Run()
		exec.Command("git", "-C", r.Spec.Worktree, "commit", "-qm", "add hello.txt").Run()
		worker.Declare(sv.S, time.Now().Unix(), r.Spec.Token, worker.Declaration{Kind: worker.Complete, Note: "added"})
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { sv.Run(ctx, 50*time.Millisecond); close(done) }()
	t.Cleanup(func() {
		stop()
		<-done
		sv.Close()
	})

	env := []string{"AK_HOME=" + home}
	out, stderr, code := ak(t, env, "", "submit", "-repo", "repo", "add hello.txt")
	if code != 0 {
		t.Fatalf("submit: code %d %s", code, stderr)
	}
	id := strings.Fields(out)[0]
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		l, _ := store.GetLane(sv.S.DB, id)
		if l.PRURL != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no PR: %+v", l)
		}
	}
	tokens, _ := os.ReadFile(filepath.Join(ghDir, "tokens.log"))
	if !strings.Contains(string(tokens), token+" pr create --base main --head ak/"+id) {
		t.Fatalf("the PR was not opened as the account:\n%s", tokens)
	}
	out, _, _ = ak(t, env, "", "show", id)
	if !strings.Contains(out, "account   alice (github)") {
		t.Fatalf("show does not name the account:\n%s", out)
	}
	seenMu.Lock()
	defer seenMu.Unlock()
	if len(seen) == 0 {
		t.Fatal("the worker never ran")
	}
	logMu.Lock()
	seen = append(seen, out, logBuf.String())
	logMu.Unlock()
	filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			b, _ := os.ReadFile(p)
			seen = append(seen, p+":\n"+string(b))
		}
		return nil
	})
	for _, s := range seen {
		if strings.Contains(s, token) {
			t.Fatalf("the token leaked into:\n%s", s)
		}
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
