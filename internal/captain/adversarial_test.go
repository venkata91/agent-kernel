package captain

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/venkata91/agent-kernel/internal/memory"
	"github.com/venkata91/agent-kernel/internal/store"
)

func TestAddRepoReusedName(t *testing.T) {
	for _, newCheckout := range []bool{false, true} {
		t.Run(map[bool]string{false: "registered checkout", true: "new checkout"}[newCheckout], func(t *testing.T) {
			_, s, home, _, repo := repoKit(t)
			dir := t.TempDir()
			t.Setenv("FAKE_GH_DIR", dir)
			for _, name := range []string{"a", "b"} {
				p := filepath.Join(dir, "ids", "o", name)
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte("42"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			bin, _ := filepath.Abs("../../demo/fake-gh")
			c := connect(t, &Service{S: s, Home: home, Setup: &Setup{Home: home, GH: bin}})
			const a, b = "https://github.com/o/a.git", "https://github.com/o/b.git"
			const oldPR, newPR = "https://github.com/o/a/pull/7", "https://github.com/o/b/pull/7"
			git(t, repo, "remote", "set-url", "origin", a)
			c.ok("add_repo", map[string]any{"path": repo})
			if _, err := memory.Add(s.DB, 10, memory.Note{Scope: memory.Repo, Repo: memory.OriginKey(a, ""), Text: "X only"}); err != nil {
				t.Fatal(err)
			}
			git(t, repo, "remote", "set-url", "origin", b)
			c.ok("add_repo", map[string]any{"path": repo})
			if err := s.Tx(func(tx *sql.Tx) error { return store.RenamePRURL(tx, 11, oldPR, newPR, "42") }); err != nil {
				t.Fatal(err)
			}
			if newCheckout {
				target := filepath.Join(t.TempDir(), "reused")
				git(t, filepath.Dir(target), "clone", "-q", repo, target)
				repo = target
			}
			if err := os.WriteFile(filepath.Join(dir, "ids", "o", "a"), []byte("99"), 0o600); err != nil {
				t.Fatal(err)
			}
			git(t, repo, "remote", "set-url", "origin", a)
			c.ok("add_repo", map[string]any{"path": repo})
			y, err := memory.Add(s.DB, 20, memory.Note{Scope: memory.Repo, Repo: memory.OriginKey(a, ""), Text: "Y only"})
			if err != nil || y.Note.Repo != memory.OriginKey(a, "") {
				t.Fatalf("reused name wrote another repo's notes: %+v, %v", y, err)
			}
			x, err := memory.Load(s.DB, memory.OriginKey(b, ""))
			if err != nil || len(x.Approved) != 1 || x.Approved[0].Text != "X only" {
				t.Fatalf("re-registration mixed repo notes: %+v, %v", x, err)
			}
			if u, err := store.CanonicalPRURL(s.DB, oldPR); err != nil || u != oldPR {
				t.Fatalf("re-registration retained another repo's PR alias: %q, %v", u, err)
			}
		})
	}
}

func TestAdvAddRepoOldRepoGone(t *testing.T) {
	_, s, home, _, repo := repoKit(t)
	dir := t.TempDir()
	t.Setenv("FAKE_GH_DIR", dir)
	p := filepath.Join(dir, "ids", "new", "r")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("99"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin, _ := filepath.Abs("../../demo/fake-gh")
	c := connect(t, &Service{S: s, Home: home, Setup: &Setup{Home: home, GH: bin}})
	git(t, repo, "remote", "set-url", "origin", "https://github.com/old/r.git")
	c.ok("add_repo", map[string]any{"path": repo})
	git(t, repo, "remote", "set-url", "origin", "https://github.com/new/r.git")
	out, isErr := c.call("add_repo", map[string]any{"path": repo})
	r, err := store.RepoAt(s.DB, repo)
	if err != nil || isErr || r.Origin != "https://github.com/new/r.git" {
		t.Fatalf("re-register refused: isErr=%v repo=%+v err=%v out=%s", isErr, r, err, out)
	}
}
