package supervisor

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/memory"
	"github.com/venkata91/agent-kernel/internal/store"
)

func TestSubmitReusedRepoName(t *testing.T) {
	for _, tt := range []struct {
		name, id string
		wantErr  bool
	}{
		{"same repo", "42", false},
		{"reused name", "99", false},
		{"missing name", "", false},
		{"lookup error", "invalid", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, hooked, nil)
			const a, b = "github.com/old/r", "github.com/new/r"
			if _, err := memory.Add(e.sv.S.DB, 10, memory.Note{Scope: memory.Repo, Repo: a, Text: "X only"}); err != nil {
				t.Fatal(err)
			}
			if err := e.sv.S.Tx(func(tx *sql.Tx) error { return memory.Rekey(tx, a, b, "42") }); err != nil {
				t.Fatal(err)
			}
			gh := prRenameGH(t)
			if err := os.WriteFile(filepath.Join(os.Getenv("FAKE_GH_DIR"), "ids", "old", "r"), []byte(tt.id), 0o600); err != nil {
				t.Fatal(err)
			}
			if tt.id == "" {
				if err := os.Remove(filepath.Join(os.Getenv("FAKE_GH_DIR"), "ids", "old", "r")); err != nil {
					t.Fatal(err)
				}
			}
			devlane.UseAccounts(e.sv.S.DB, gh.Bin)
			t.Cleanup(func() { devlane.UseAccounts(nil, "") })
			git(t, e.repo, "remote", "set-url", "origin", "https://github.com/old/r.git")
			_, _, err := Submit(e.sv.S, e.clk.Now(), Command{Task: "new task", Repo: e.repo, Delivery: "local"})
			if (err != nil) != tt.wantErr {
				t.Fatalf("submit: %v", err)
			}
			want := b
			if tt.id == "99" {
				want = a
			}
			if key, err := store.MemoryRepo(e.sv.S.DB, a); err != nil || key != want {
				t.Fatalf("submit alias = %q, %v", key, err)
			}
		})
	}
}

func TestOriginCheckTimeoutAndCache(t *testing.T) {
	e := newEnv(t, hooked, nil)
	id := e.submit("Bound rename checks")
	e.tick()
	l := e.lane(id)
	l.OriginURL, l.PushURL = "https://github.com/old/r.git", "https://github.com/old/r.git"
	git(t, e.repo, "remote", "set-url", "origin", "https://github.com/new/r.git")
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	t.Setenv("GH_CHECK_LOG", calls)
	bin := filepath.Join(dir, "gh")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf 'call\\n' >> \"$GH_CHECK_LOG\"\nsleep 60\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	e.sv.cfg.Forge, e.sv.cfg.DeliverTimeout = devlane.GH{Bin: bin}, 2*time.Second
	oldTimeout := originCheckTimeout
	originCheckTimeout = 100 * time.Millisecond
	t.Cleanup(func() { originCheckTimeout = oldTimeout })
	start := time.Now()
	if why := e.sv.originMoved(l); why == "" {
		t.Fatal("hung identity check accepted the origin")
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Errorf("origin check used the delivery timeout: %v", elapsed)
	}
	if why := e.sv.originMoved(l); why == "" {
		t.Fatal("cached refusal accepted the origin")
	}
	count := func(want int) {
		t.Helper()
		out, err := os.ReadFile(calls)
		if err != nil || strings.Count(string(out), "call\n") != want {
			t.Fatalf("forge calls = %q, %v; want %d", out, err, want)
		}
	}
	count(1)
	git(t, e.repo, "remote", "set-url", "origin", "https://github.com/another/r.git")
	e.sv.originMoved(l)
	count(2)
	e.clk.Add(originCheckEvery)
	e.sv.originMoved(l)
	count(3)
}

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
