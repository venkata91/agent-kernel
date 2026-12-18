package supervisor

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

func TestBasePRNoticeIgnoresInactiveOwners(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	for i, state := range []lane.State{lane.Following, lane.Running, lane.Closed, lane.Cancelled, lane.Failed} {
		t.Run(string(state), func(t *testing.T) {
			url := fmt.Sprintf("https://github.com/o/r/pull/%d", i+100)
			owner := &store.Lane{ID: "owner-" + string(state), Pack: lane.KindDev, Repo: e.repo,
				State: string(state), PRURL: url, Follow: devlane.FollowOn, FollowRound: "review"}
			if err := store.InsertLane(e.sv.S.DB, owner); err != nil {
				t.Fatal(err)
			}
			stacked := &store.Lane{Repo: e.repo, FollowSeen: (devlane.FollowSeen{BasePRURL: url}).Encode()}
			notice, err := basePRNotice(e.sv.S.DB, stacked)
			if err != nil {
				t.Fatal(err)
			}
			inactive := state == lane.Closed || state == lane.Cancelled || state == lane.Failed
			if strings.Contains(notice, "adopt_pr") != inactive {
				t.Fatalf("owner %s: %q", state, notice)
			}
		})
	}
}

type blockedBaseForge struct {
	devlane.Forge
	started chan struct{}
	release chan struct{}
}

func (f *blockedBaseForge) FindPR(ctx context.Context, _, _ string) (*devlane.PR, error) {
	close(f.started)
	select {
	case <-f.release:
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestBasePRLookupDoesNotBlockAnotherLane(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	first, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "Needs no change", Repo: e.repo, Delivery: devlane.DeliverLocal})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	r := e.launches(1)
	e.hook(r, adapter.HookBusy)
	f := &blockedBaseForge{Forge: e.sv.cfg.Forge, started: make(chan struct{}), release: make(chan struct{})}
	e.sv.cfg.Forge = f
	if _, _, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "Stacked change", Repo: e.repo}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	ended := false
	defer func() {
		close(f.release)
		if !ended {
			<-done
		}
	}()
	go func() { done <- e.sv.Tick() }()
	select {
	case <-f.started:
	case <-time.After(10 * time.Second):
		t.Fatal("lookup did not start")
	}
	select {
	case err := <-done:
		ended = true
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("base PR lookup blocked the supervisor tick")
	}
	e.declare(r, worker.Declaration{Kind: worker.Complete, NoChange: true, Note: "No change needed"})
	e.tickOnce()
	e.want(first, "done")
}

func TestStackedBaseIsShownButNotEnrolled(t *testing.T) {
	parallelForgeTest(t)
	e, ff := newFollowEnv(t)
	ff.forge.prs["main"] = &devlane.PR{Number: 80, URL: "https://github.com/o/r/pull/80", State: "OPEN"}
	id, ev, err := Submit(e.sv.S, e.clk.Now(), "", Command{Task: "Stacked change", Repo: e.repo})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	event, err := store.GetEvent(e.sv.S.DB, ev)
	if err != nil || !strings.Contains(event.Result, "pull/80") || !strings.Contains(event.Result, "adopt_pr") {
		t.Fatalf("submit did not disclose base PR: %+v %v", event, err)
	}
	l := e.lane(id)
	step, apply := e.sv.prEnded(l, "MERGED", "")
	if step.Kind == "" {
		t.Fatal("no merge step")
	}
	if err := e.sv.S.Tx(apply); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(l.OutcomeReason, "not followed") || !strings.Contains(l.OutcomeReason, "adopt_pr") {
		t.Fatalf("merge omitted explicit adoption: %s", l.OutcomeReason)
	}
	if ls, _ := store.ListLanes(e.sv.S.DB, ""); len(ls) != 1 {
		t.Fatal("base PR was automatically enrolled")
	}
}
