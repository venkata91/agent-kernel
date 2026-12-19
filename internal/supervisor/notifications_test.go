package supervisor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

type notificationForge struct {
	*threadForge
	nmu           sync.Mutex
	notifications devlane.PRNotifications
	cursors       []notificationState
	err           error
	gh            *devlane.GH
}

func (f *notificationForge) Notifications(ctx context.Context, dir, host, etag, since string) (devlane.PRNotifications, error) {
	f.nmu.Lock()
	defer f.nmu.Unlock()
	f.cursors = append(f.cursors, notificationState{ETag: etag, Since: since})
	if f.gh != nil {
		return f.gh.Notifications(ctx, dir, host, etag, since)
	}
	return f.notifications, f.err
}

func (e *env) notificationTick() {
	e.t.Helper()
	e.tick()
	for _, j := range e.sv.notificationJobs {
		<-j.done
	}
	e.forgeTick()
}

func TestNotificationsKeepPendingCIAndMovedHeadsOnFollowCadence(t *testing.T) {
	parallelForgeTest(t)
	for _, mode := range []string{"run", "check", "moved"} {
		t.Run(mode, func(t *testing.T) {
			e, tf, l, head := newThreadEnv(t)
			e.declare(e.launches(2), worker.Declaration{Kind: worker.Complete, NoChange: true, Note: "Already handled",
				ThreadOutcomes: []store.ThreadOutcome{{Thread: "thread-1", Action: "no_change", Reply: "Already guarded."}}})
			e.forgeTick()
			f := &notificationForge{threadForge: tf}
			e.sv.cfg.Forge, e.cfg.Forge = f, f
			st := green(l, head)
			switch mode {
			case "run":
				st.Runs[0].Result = devlane.CIPending
			case "check":
				st.Checks = []devlane.CICheck{{Name: "external", Result: devlane.CIPending}}
			case "moved":
				st.Head = "outside-head"
			}
			f.set(l.PRURL, st)
			if err := store.ReopenForgePR(e.sv.S.DB, l.ID); err != nil {
				t.Fatal(err)
			}
			e.notificationTick()
			before := f.count()
			e.clk.Add(e.sv.cfg.FollowEvery)
			e.notificationTick()
			if f.count() <= before {
				t.Fatal("in-flight CI or a head confirmation waited for the 15-minute sweep")
			}
			if mode == "moved" {
				e.want(l.ID, "parked/follow")
			}
		})
	}
}

func TestNotificationsFullOldPageDoesNotDirtyOwnedPR(t *testing.T) {
	parallelForgeTest(t)
	e, tf, l, _ := newThreadEnv(t)
	r := e.launches(2)
	e.declare(r, worker.Declaration{Kind: worker.Complete, NoChange: true, Note: "Already handled",
		ThreadOutcomes: []store.ThreadOutcome{{Thread: "thread-1", Action: "no_change", Reply: "Already guarded."}}})
	e.tick()
	e.forgeTick()
	row := `{"updated_at":"2026-01-01T00:00:00Z","subject":{"type":"PullRequest","url":"https://api.github.com/repos/o/r/pulls/1"}}`
	body := "[" + strings.Repeat(row+",", 99) + row + "]"
	bin := filepath.Join(t.TempDir(), "gh")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat <<'EOF'\nHTTP/2.0 200 OK\nETag: newer\n\n"+body+"\nEOF\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := &notificationForge{threadForge: tf, gh: &devlane.GH{Bin: bin}}
	e.sv.cfg.Forge = f
	key, _, err := notificationKey(e.sv.S.DB, l)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetMeta(e.sv.S.DB, key, `{"LastModified":"older","Since":"2026-01-02T00:00:00Z"}`); err != nil {
		t.Fatal(err)
	}
	before := f.count()
	e.clk.Add(e.sv.cfg.FollowEvery)
	e.notificationTick()
	if dirty, err := store.Meta(e.sv.S.DB, "pr_dirty:"+l.ID); err != nil || dirty || f.count() != before {
		t.Fatalf("full old page dirtied an owned PR: dirty=%v reads=%d, want %d: %v", dirty, f.count(), before, err)
	}
}

func TestNotificationsSkipUnchangedAndSweep(t *testing.T) {
	e, tf, l, _ := newThreadEnv(t)
	r := e.launches(2)
	e.declare(r, worker.Declaration{Kind: worker.Complete, NoChange: true, Note: "Already handled",
		ThreadOutcomes: []store.ThreadOutcome{{Thread: "thread-1", Action: "no_change", Reply: "Already guarded."}}})
	e.tick()
	f := &notificationForge{threadForge: tf, notifications: devlane.PRNotifications{
		ETag: "cursor-1", Since: "2026-01-01T00:00:00Z",
	}}
	e.sv.cfg.Forge = f
	e.cfg.Forge = f
	key, _, err := notificationKey(e.sv.S.DB, l)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetMeta(e.sv.S.DB, key, `{"LastModified":"legacy-date","Since":"2025-12-31T00:00:00Z"}`); err != nil {
		t.Fatal(err)
	}
	e.notificationTick()
	if first := f.cursors[0]; first.ETag != "" || first.Since != "2025-12-31T00:00:00Z" {
		t.Fatalf("legacy date was reused as an ETag or its since cursor was lost: %+v", first)
	}
	before := f.count()
	e.clk.Add(e.sv.cfg.FollowEvery)
	e.notificationTick()
	if f.count() != before {
		t.Fatal("unchanged feed reread the PR")
	}
	f.nmu.Lock()
	f.notifications = devlane.PRNotifications{ETag: "cursor-2", Since: "2026-01-02T00:00:00Z", URLs: []string{
		"https://github.com/o/r/pull/999", // not enrolled
	}}
	f.nmu.Unlock()
	e.clk.Add(e.sv.cfg.FollowEvery)
	e.notificationTick()
	if f.count() != before {
		t.Fatal("unowned notification caused a PR read")
	}
	f.nmu.Lock()
	f.notifications = devlane.PRNotifications{ETag: "cursor-3", Since: "2026-01-03T00:00:00Z", URLs: []string{l.PRURL}}
	f.nmu.Unlock()
	e.clk.Add(e.sv.cfg.FollowEvery)
	e.notificationTick()
	if f.count() <= before {
		t.Fatal("owned notification was lost")
	}
	e.waitForge()
	before = f.count()
	f.nmu.Lock()
	f.notifications = devlane.PRNotifications{ETag: "cursor-3", Since: "2026-01-03T00:00:00Z"}
	f.nmu.Unlock()
	e.reopen()
	e.clk.Add(e.sv.cfg.FollowEvery)
	e.notificationTick()
	last := f.cursors[len(f.cursors)-1]
	if last.ETag != "cursor-3" || last.Since != "2026-01-03T00:00:00Z" || f.count() != before {
		t.Fatalf("restart lost cursors or caused a full read: %+v, reads=%d want %d", last, f.count(), before)
	}
	e.clk.Add(901)
	e.notificationTick()
	if f.count() <= before {
		t.Fatal("full sweep did not read the PR")
	}
	if len(f.cursors) < 2 || f.cursors[1].ETag != "cursor-1" || f.cursors[1].Since != "2026-01-01T00:00:00Z" {
		t.Fatalf("conditional cursors %v", f.cursors)
	}
	f.nmu.Lock()
	f.err = errors.New("notifications unavailable")
	f.notifications = devlane.PRNotifications{ETag: "unrecorded", Since: "2099-01-01T00:00:00Z"}
	f.nmu.Unlock()
	e.clk.Add(e.sv.cfg.FollowEvery)
	e.notificationTick()
	state, err := readNotificationState(e.sv.S.DB, key)
	if err != nil || state.ETag != "cursor-3" || state.Since != "2026-01-03T00:00:00Z" {
		t.Fatalf("failed read advanced cursors: %+v: %v", state, err)
	}
}
