package supervisor

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
)

func TestPollingKeepsUnverifiedRedirect(t *testing.T) {
	for _, tt := range []struct {
		name, old, current, newID string
	}{
		{"enterprise", "https://ghe.example/old/r/pull/7", "https://ghe.example/new/r/pull/7", "42"},
		{"lookup error", "https://github.com/old/r/pull/7", "https://github.com/new/r/pull/7", "invalid"},
		{"different id", "https://github.com/old/r/pull/7", "https://github.com/new/r/pull/7", "99"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e, ff := newFollowEnv(t)
			l, head, _ := e.following(ff)
			l.PRURL = tt.old
			if err := store.SaveLane(e.sv.S.DB, l, e.clk.Now()); err != nil {
				t.Fatal(err)
			}
			st := green(l, head)
			st.URL = tt.current
			ff.set(tt.old, st)
			forge := renamedFollowForge{followForge: ff, gh: prRenameGH(t)}
			if err := os.WriteFile(filepath.Join(os.Getenv("FAKE_GH_DIR"), "ids", "new", "r"), []byte(tt.newID), 0o600); err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			e.sv.cfg.Forge, e.sv.cfg.Log = forge, log.New(&logs, "", 0)
			e.forgeTick()
			got := e.want(l.ID, "following")
			f, err := store.GetForgePR(e.sv.S.DB, l.ID)
			if err != nil || f.Failures != 0 || f.LastError != "" || got.PRURL != tt.old || f.PRURL != tt.old {
				t.Fatalf("unverified redirect broke polling: lane=%+v poll=%+v err=%v", got, f, err)
			}
			if !strings.Contains(logs.String(), "keeping PR URL") {
				t.Fatalf("unverified rename was not logged: %s", logs.String())
			}
			before := ff.count()
			e.clk.Add(e.sv.cfg.FollowEvery)
			e.forgeTick()
			if ff.count() <= before {
				t.Fatal("following stopped polling after an unverified redirect")
			}
			if n := strings.Count(logs.String(), "keeping PR URL"); n != 1 {
				t.Fatalf("same redirect logged %d times: %s", n, logs.String())
			}
			st.URL = strings.Replace(tt.current, "/new/", "/next/", 1)
			ff.set(tt.old, st)
			e.clk.Add(e.sv.cfg.FollowEvery)
			e.forgeTick()
			if n := strings.Count(logs.String(), "keeping PR URL"); n != 2 || !strings.Contains(logs.String(), st.URL) {
				t.Fatalf("different redirect was not logged once: %s", logs.String())
			}
		})
	}
}

type renamedFollowForge struct {
	*followForge
	gh devlane.GH
}

func (f renamedFollowForge) SamePR(ctx context.Context, dir, old, current string) (string, error) {
	return f.gh.SamePR(ctx, dir, old, current)
}

func prRenameGH(t *testing.T) devlane.GH {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("FAKE_GH_DIR", dir)
	for _, owner := range []string{"old", "new"} {
		p := filepath.Join(dir, "ids", owner, "r")
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("42"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	bin, err := filepath.Abs("../../demo/fake-gh")
	if err != nil {
		t.Fatal(err)
	}
	return devlane.GH{Bin: bin}
}

func TestFollowingRenamedPR(t *testing.T) {
	e, ff := newFollowEnv(t)
	l, head, _ := e.following(ff)
	const old, current = "https://github.com/old/r/pull/7", "https://github.com/new/r/pull/7"
	l.PRURL = old
	if err := store.SaveLane(e.sv.S.DB, l, e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveForgePR(e.sv.S.DB, &store.ForgePR{LaneID: l.ID, PRURL: old}); err != nil {
		t.Fatal(err)
	}
	st := green(l, head)
	st.URL = current
	ff.set(old, st)
	ff.set(current, st)
	forge := renamedFollowForge{followForge: ff, gh: prRenameGH(t)}
	e.sv.cfg.Forge, e.cfg.Forge = forge, forge
	e.forgeTick()
	l = e.want(l.ID, "following")
	if l.PRURL != current {
		t.Fatalf("following lane kept old URL: %+v", l)
	}
	f, err := store.GetForgePR(e.sv.S.DB, l.ID)
	if err != nil || f.PRURL != current || f.LastError != "" || f.Failures != 0 {
		t.Fatalf("poll state = %+v, %v", f, err)
	}
	before := ff.count()
	e.reopen()
	e.clk.Add(e.sv.cfg.FollowEvery)
	e.forgeTick()
	if ff.count() <= before || e.want(l.ID, "following").PRURL != current {
		t.Fatal("following stopped polling after a restart")
	}
	views, err := Status(e.sv.S, e.clk.Now(), e.sv.cfg.BusyStale)
	if err != nil {
		t.Fatal(err)
	}
	text, err := ForgeText(e.sv.S.DB, e.want(l.ID, "following"), e.clk.Now())
	if err != nil || !strings.Contains(text, "open") || len(views) == 0 {
		t.Fatalf("renamed PR disappeared from views: %q, %v", text, err)
	}
}

func TestRenamedPRAttentionAndStalePoll(t *testing.T) {
	e, pf := newForgeEnv(t)
	e.forgeOn(true)
	l, head := e.delivered()
	const old, current = "https://github.com/old/r/pull/7", "https://github.com/new/r/pull/7"
	l.PRURL, l.Follow = old, devlane.FollowOff
	if err := store.SaveLane(e.sv.S.DB, l, e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	ff := &followForge{prForge: pf}
	forge := renamedFollowForge{followForge: ff, gh: prRenameGH(t)}
	e.sv.cfg.Forge, e.cfg.Forge = forge, forge
	st := green(l, head)
	st.URL = old
	ff.set(old, st)
	e.forgeTick()
	items := e.forgeItems()
	if len(items) != 1 || items[0].Kind != AttnMergeReady {
		t.Fatalf("missing original merge-ready item: %+v", items)
	}
	key, verdict := items[0].Key, items[0].Judge.Verdict.ID
	if same, err := devlane.ReconcilePR(t.Context(), e.sv.S, e.clk.Now(), l, forge, current); err != nil || !same {
		t.Fatalf("rename = %v, %v", same, err)
	}
	ff.forge.mu.Lock()
	ff.forge.prs[l.Branch].URL = current
	ff.forge.mu.Unlock()
	// A read already in flight for the old URL is still about this PR.
	st.URL = current
	if err := e.sv.forgeRead(l.ID, &forgeJob{prURL: old, st: &st}); err != nil {
		t.Fatal(err)
	}
	e.tick()
	items = e.forgeItems()
	if len(items) != 1 || items[0].Kind != AttnMergeReady || items[0].Key != key ||
		items[0].Judge.Verdict.ID != verdict || items[0].Note().PRURL != current {
		t.Fatalf("rename broke verdict/attention joins: %+v", items)
	}
	text, err := ForgeText(e.sv.S.DB, e.lane(l.ID), e.clk.Now())
	if err != nil || !strings.Contains(text, "green") {
		t.Fatalf("renamed PR lost its read: %q, %v", text, err)
	}
	f, err := store.GetForgePR(e.sv.S.DB, l.ID)
	if err != nil || DecodePRStatus(f.Status).URL != current {
		t.Fatalf("stale poll was dropped: %+v, %v", f, err)
	}
	e.reopen()
	if got := e.want(l.ID, "done"); got.PRURL != current {
		t.Fatalf("restart lost canonical PR: %+v", got)
	}
	if result := e.send(CmdCleanup, l.ID, Command{}); !strings.Contains(result, "worktree removed") {
		t.Fatalf("cleanup of renamed PR failed: %s", result)
	}
}

func TestCleanupLearnsPRRename(t *testing.T) {
	const old, current = "https://github.com/old/r/pull/7", "https://github.com/new/r/pull/7"
	for _, tt := range []struct {
		name, found, newID string
		accept             bool
	}{
		{"renamed owner", current, "42", true},
		{"different repo", current, "43", false},
		{"different number", "https://github.com/new/r/pull/8", "42", false},
		{"lookup error", current, "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e, ff := newFollowEnv(t)
			l, _, _ := e.following(ff)
			l.State, l.PRURL, l.Follow = "done", old, devlane.FollowOff
			if err := store.SaveLane(e.sv.S.DB, l, e.clk.Now()); err != nil {
				t.Fatal(err)
			}
			ff.forge.mu.Lock()
			ff.forge.prs[l.Branch].URL = tt.found
			ff.forge.mu.Unlock()
			forge := renamedFollowForge{followForge: ff, gh: prRenameGH(t)}
			if err := os.WriteFile(filepath.Join(os.Getenv("FAKE_GH_DIR"), "ids", "new", "r"), []byte(tt.newID), 0o600); err != nil {
				t.Fatal(err)
			}
			e.sv.cfg.Forge = forge
			result := e.send(CmdCleanup, l.ID, Command{})
			got := e.lane(l.ID)
			if tt.accept {
				if !strings.Contains(result, "worktree removed") || got.PRURL != current || exists(l.Worktree) {
					t.Fatalf("cleanup failed: %s, %+v", result, got)
				}
			} else if !strings.Contains(result, "rejected:") || got.PRURL != old || !exists(l.Worktree) {
				t.Fatalf("unverified cleanup was not refused: %s, %+v", result, got)
			}
		})
	}
}
