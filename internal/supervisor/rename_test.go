package supervisor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/memory"
	"github.com/venkata91/agent-kernel/internal/store"
)

func TestVerifiedOriginRename(t *testing.T) {
	e := newEnv(t, hooked, nil)
	const old = "https://github.com/old/r.git"
	const current = "https://github.com/new/r.git"
	id := e.submit("Preserve notes through rename")
	e.tick()
	l := e.lane(id)
	l.OriginURL, l.PushURL = old, old
	if err := store.SetLaneOrigin(e.sv.S.DB, l.ID, old, old, e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	git(t, e.repo, "remote", "set-url", "origin", current)
	bin, _ := filepath.Abs("../../demo/fake-gh")
	dir := t.TempDir()
	t.Setenv("FAKE_GH_DIR", dir)
	for _, owner := range []string{"old", "new"} {
		if err := os.MkdirAll(filepath.Join(dir, "ids", owner), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "ids", owner, "r"), []byte("42\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "accounts"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "accounts", "renamed-account"), []byte("renamed-account-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertRepo(e.sv.S.DB, &store.Repo{Name: "repo", Path: e.repo, Origin: old, Account: "renamed-account"}); err != nil {
		t.Fatal(err)
	}
	devlane.UseAccounts(e.sv.S.DB, bin)
	t.Cleanup(func() { devlane.UseAccounts(nil, "") })
	e.sv.cfg.Forge = devlane.GH{Bin: bin}
	m, err := memory.Add(e.sv.S.DB, e.clk.Now(), memory.Note{Scope: memory.Repo,
		Repo: memory.OriginKey(old, ""), Text: "Preserved repo note"})
	if err != nil {
		t.Fatal(err)
	}
	if why := e.sv.originMoved(l); why != "" {
		t.Fatal(why)
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "tokens.log"))
	if !strings.Contains(string(calls), "renamed-account-token api --hostname github.com --jq .id repos/old/r") ||
		!strings.Contains(string(calls), "renamed-account-token api --hostname github.com --jq .id repos/new/r") {
		t.Fatalf("rename check did not use configured account: %s", calls)
	}
	got := e.lane(id)
	if got.OriginURL != current || got.PushURL != current {
		t.Fatalf("rename not persisted: %+v", got)
	}
	rows, err := store.AuditLog(e.sv.S.DB, id, 100)
	if err != nil || !strings.Contains(auditDetail(rows, "repo_renamed"), "repo was renamed from "+old+" to "+current) {
		t.Fatalf("missing rename history: %+v, %v", rows, err)
	}
	got.OriginURL = old // Another lane recorded before the rename.
	section, ids, _, err := e.sv.memoryFor(got)
	if err != nil || len(ids) != 1 || ids[0] != m.Note.ID || !strings.Contains(section, "Preserved repo note") {
		t.Fatalf("old lane lost notes: %q, %v, %v", section, ids, err)
	}
}
