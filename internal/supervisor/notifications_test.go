package supervisor

import (
	"context"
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
	cursors       []string
}

func (f *notificationForge) Notifications(_ context.Context, _, _, since string) (devlane.PRNotifications, error) {
	f.nmu.Lock()
	defer f.nmu.Unlock()
	f.cursors = append(f.cursors, since)
	return f.notifications, nil
}

func (e *env) notificationTick() {
	e.t.Helper()
	e.tick()
	for _, j := range e.sv.notificationJobs {
		<-j.done
	}
	e.forgeTick()
}

func TestNotificationsSkipUnchangedAndSweep(t *testing.T) {
	e, tf, l, _ := newThreadEnv(t)
	r := e.launches(2)
	e.declare(r, worker.Declaration{Kind: worker.Complete, NoChange: true, Note: "Already handled",
		ThreadOutcomes: []store.ThreadOutcome{{Thread: "thread-1", Action: "no_change", Reply: "Already guarded."}}})
	e.tick()
	f := &notificationForge{threadForge: tf, notifications: devlane.PRNotifications{LastModified: "cursor-1"}}
	e.sv.cfg.Forge = f
	e.notificationTick()
	before := f.count()
	e.clk.Add(e.sv.cfg.FollowEvery)
	e.notificationTick()
	if f.count() != before {
		t.Fatal("unchanged feed reread the PR")
	}
	f.nmu.Lock()
	f.notifications = devlane.PRNotifications{LastModified: "cursor-2", URLs: []string{
		"https://github.com/o/r/pull/999", // not enrolled
	}}
	f.nmu.Unlock()
	e.clk.Add(e.sv.cfg.FollowEvery)
	e.notificationTick()
	if f.count() != before {
		t.Fatal("unowned notification caused a PR read")
	}
	f.nmu.Lock()
	f.notifications = devlane.PRNotifications{LastModified: "cursor-3", URLs: []string{l.PRURL}}
	f.nmu.Unlock()
	e.clk.Add(e.sv.cfg.FollowEvery)
	e.notificationTick()
	if f.count() <= before {
		t.Fatal("owned notification was lost")
	}
	e.waitForge()
	before = f.count()
	f.nmu.Lock()
	f.notifications = devlane.PRNotifications{LastModified: "cursor-3"}
	f.nmu.Unlock()
	e.clk.Add(901)
	e.notificationTick()
	if f.count() <= before {
		t.Fatal("full sweep did not read the PR")
	}
	if len(f.cursors) < 2 || f.cursors[1] != "cursor-1" {
		t.Fatalf("conditional cursors %v", f.cursors)
	}
}
