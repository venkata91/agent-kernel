package captain

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/memory"
	"github.com/venkata91/agent-kernel/internal/store"
)

func TestSubmitUsesSetupGHForAliases(t *testing.T) {
	_, s, home, _, repo := repoKit(t)
	dir := t.TempDir()
	t.Setenv("FAKE_GH_DIR", dir)
	for path, content := range map[string]string{
		"accounts/alice": "alice-token", "ids/o/r": "99",
	} {
		p := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	bin, _ := filepath.Abs("../../demo/fake-gh")
	c := connect(t, &Service{S: s, Home: home, Setup: &Setup{Home: home, GH: bin}})
	git(t, repo, "remote", "set-url", "origin", "https://github.com/o/r.git")
	c.ok("add_repo", map[string]any{"path": repo, "account": "alice"})
	const a, b = "github.com/o/r", "github.com/o/renamed"
	if err := s.Tx(func(tx *sql.Tx) error { return memory.Rekey(tx, a, b, "42") }); err != nil {
		t.Fatal(err)
	}
	plainGH := t.TempDir()
	if err := os.Symlink("/bin/false", filepath.Join(plainGH, "gh")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", plainGH+string(os.PathListSeparator)+os.Getenv("PATH"))
	c.ok("submit_task", map[string]any{"repo": repo, "task": "new task", "delivery": "local"})
	if key, err := store.MemoryRepo(s.DB, a); err != nil || key != a {
		t.Fatalf("submit did not expire the reused name: %q, %v", key, err)
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "tokens.log"))
	if !strings.Contains(string(calls), "alice-token api --hostname github.com --jq .id repos/o/r") {
		t.Fatalf("submit did not use the configured account and binary: %s", calls)
	}
}

func TestAddRepoRename(t *testing.T) {
	for _, tt := range []struct {
		name, id, apiError, failAt string
		wantMove, wantErr          bool
	}{
		{"same id", "42", "", "", true, false},
		{"different id", "43", "", "", false, false},
		{"lookup error", "42", "network timeout", "new", false, true},
		{"deleted old name", "42", "gh: Not Found (HTTP 404)", "old", false, false},
		{"gone old name", "42", "gh: Gone (HTTP 410)", "old", false, false},
		{"inaccessible new name", "42", "gh: Not Found (HTTP 404)", "new", false, true},
		{"both names inaccessible", "42", "gh: Not Found (HTTP 404)", "both", false, true},
		{"gone new name", "42", "gh: Gone (HTTP 410)", "new", false, true},
		{"unauthorized", "42", "gh: Unauthorized (HTTP 401)", "new", false, true},
		{"forbidden", "42", "gh: Forbidden (HTTP 403)", "new", false, true},
		{"server error", "42", "gh: Bad Gateway (HTTP 502)", "new", false, true},
		{"old lookup error", "42", "network timeout", "old", false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, s, home, _, repo := repoKit(t)
			dir := t.TempDir()
			t.Setenv("FAKE_GH_DIR", dir)
			for path, content := range map[string]string{
				"accounts/new-account": "new-account-token", "accounts/right-account": "right-account-token",
				"ids/old/r": "42", "ids/new/r": tt.id,
			} {
				if content == "" {
					continue
				}
				p := filepath.Join(dir, path)
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			errorPath := filepath.Join(dir, "id-errors", tt.failAt, "r")
			if tt.failAt == "both" {
				errorPath = filepath.Join(dir, "api-error")
			}
			if tt.apiError != "" {
				if err := os.MkdirAll(filepath.Dir(errorPath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(errorPath, []byte(tt.apiError), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			bin, _ := filepath.Abs("../../demo/fake-gh")
			c := connect(t, &Service{S: s, Home: home, Setup: &Setup{Home: home, GH: bin}})
			const old, current = "https://github.com/old/r.git", "https://github.com/new/r.git"
			git(t, repo, "remote", "set-url", "origin", old)
			c.ok("add_repo", map[string]any{"path": repo, "account": "old-account"})
			m, err := memory.Add(s.DB, time.Now().Unix(), memory.Note{Scope: memory.Repo, Repo: memory.OriginKey(old, ""),
				Text: "Keep these notes"})
			if err != nil {
				t.Fatal(err)
			}
			git(t, repo, "remote", "set-url", "origin", current)
			out, isErr := c.call("add_repo", map[string]any{"path": repo, "account": "new-account"})
			if tt.wantErr != isErr {
				t.Fatalf("registration error = %v: %s", isErr, out)
			}
			registered, err := store.RepoAt(s.DB, repo)
			wantOrigin, wantAccount := current, "new-account"
			if tt.wantErr {
				wantOrigin, wantAccount = old, "old-account"
			}
			if err != nil || registered.Origin != wantOrigin || registered.Account != wantAccount {
				t.Fatalf("registration = %+v, %v; want origin %s and account %s", registered, err, wantOrigin, wantAccount)
			}
			got, err := store.GetMemory(s.DB, m.Note.ID)
			want := memory.OriginKey(old, "")
			if tt.wantMove {
				want = memory.OriginKey(current, "")
			}
			if err != nil || got.Repo != want {
				t.Fatalf("note = %+v, %v; want %s", got, err, want)
			}
			calls, _ := os.ReadFile(filepath.Join(dir, "tokens.log"))
			if !strings.Contains(string(calls), "new-account-token api --hostname github.com --jq .id repos/new/r") ||
				strings.Contains(string(calls), "old-account") {
				t.Fatalf("identity check used wrong account: %s", calls)
			}
			if tt.wantMove {
				c.ok("list_memory", map[string]any{"repo": memory.OriginKey(old, "")}, "Keep these notes")
			}
			if tt.name == "inaccessible new name" {
				if err := os.Remove(errorPath); err != nil {
					t.Fatal(err)
				}
				c.ok("add_repo", map[string]any{"path": repo, "account": "right-account"})
				got, err := store.GetMemory(s.DB, m.Note.ID)
				if err != nil || got.Repo != memory.OriginKey(current, "") {
					t.Fatalf("retry stranded notes: %+v, %v", got, err)
				}
			}
		})
	}
}
