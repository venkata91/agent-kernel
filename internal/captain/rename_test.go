package captain

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/memory"
	"github.com/venkata91/agent-kernel/internal/store"
)

func TestAddRepoRename(t *testing.T) {
	for _, tt := range []struct {
		name, id string
		wantMove bool
	}{
		{"same id", "42", true},
		{"different id", "43", false},
		{"lookup error", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, s, home, _, repo := repoKit(t)
			dir := t.TempDir()
			t.Setenv("FAKE_GH_DIR", dir)
			for path, content := range map[string]string{
				"accounts/new-account": "new-account-token", "ids/old/r": "42", "ids/new/r": tt.id,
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
			if (tt.id == "") != isErr {
				t.Fatalf("registration error = %v: %s", isErr, out)
			}
			registered, err := store.RepoAt(s.DB, repo)
			if err != nil || tt.id == "" && registered.Origin != old {
				t.Fatalf("failed lookup changed registration: %+v, %v", registered, err)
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
			if !strings.Contains(string(calls), "new-account-token api --hostname github.com --jq .id repos/old/r") ||
				strings.Contains(string(calls), "old-account") {
				t.Fatalf("identity check used wrong account: %s", calls)
			}
			if tt.wantMove {
				c.ok("list_memory", map[string]any{"repo": memory.OriginKey(old, "")}, "Keep these notes")
			}
		})
	}
}
