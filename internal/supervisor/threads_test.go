package supervisor

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

type threadForge struct {
	*followForge
	threads  []devlane.PRThread
	resolved []string
	order    []string
	remote   string
}

func (f *threadForge) ReviewThreads(context.Context, string, string) ([]devlane.PRThread, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]devlane.PRThread(nil), f.threads...), nil
}

func (f *threadForge) ReplyThread(ctx context.Context, dir, url, thread, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.postErr != nil {
		return f.postErr
	}
	f.order = append(f.order, "reply")
	f.posted = append(f.posted, body)
	for i := range f.threads {
		if f.threads[i].ID == thread {
			f.threads[i].Comments = append(f.threads[i].Comments, devlane.ThreadComment{
				ID: "kernel-reply", Author: "kernel-bot", Body: body})
		}
	}
	return nil
}

func (f *threadForge) ResolveThread(ctx context.Context, dir, url, thread string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.order = append(f.order, "resolve")
	f.resolved = append(f.resolved, thread)
	for i := range f.threads {
		if f.threads[i].ID == thread {
			f.threads[i].Resolved = true
		}
	}
	return nil
}

func newThreadEnv(t *testing.T) (*env, *threadForge, *store.Lane, string) {
	e, ff := newFollowEnv(t)
	l, head, _ := e.following(ff)
	l.PRURL = "https://github.com/o/r/pull/1"
	ff.forge.mu.Lock()
	ff.forge.prs[l.Branch].URL = l.PRURL
	ff.forge.mu.Unlock()
	if err := store.SaveLane(e.sv.S.DB, l, e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	ff.set(l.PRURL, green(l, head))
	f := &threadForge{followForge: ff}
	e.sv.cfg.Forge = f
	f.threads = []devlane.PRThread{{ID: "thread-1", Path: "hello.txt", Line: 1,
		Comments: []devlane.ThreadComment{{ID: "comment-1", Author: "reviewer", Body: "fix it"}}}}
	e.clk.Add(e.sv.cfg.FollowEvery)
	e.forgeTick()
	return e, f, l, head
}

func TestThreadFixPushThenReply(t *testing.T) {
	e, f, l, _ := newThreadEnv(t)
	r := e.launches(2)
	if !strings.Contains(r.Spec.Prompt, "thread-1") {
		t.Fatal("thread missing from brief")
	}
	e.hook(r, adapter.HookBusy)
	e.commit(r, "fixed.txt")
	head := git(t, l.Worktree, "rev-parse", "HEAD")
	f.set(l.PRURL, green(l, head))
	e.sv.beforePush = func(context.Context, string) {
		if len(f.posts()) != 0 {
			t.Error("replied before push")
		}
	}
	e.declare(r, worker.Declaration{Kind: worker.Complete, Note: "Fixed it", ThreadOutcomes: []store.ThreadOutcome{
		{Thread: "thread-1", Action: "fix", Reply: "Fixed the missing guard."},
	}})
	e.tick()
	e.want(l.ID, "following")
	e.tick()
	posts := f.posts()
	if len(posts) != 1 || !strings.Contains(posts[0], head) || len(f.resolved) != 1 {
		evs, _ := store.ListEvents(e.sv.S.DB, "", l.ID, 30)
		t.Fatalf("posts %q resolved %v events %+v", posts, f.resolved, evs)
	}
	if got := git(t, e.origin, "rev-parse", l.Branch); got != head {
		t.Fatalf("reply preceded pushed head: %s", got)
	}
	e.clk.Add(e.sv.cfg.FollowEvery)
	e.forgeTick()
	e.launches(2)
}

func TestThreadPostFailureIsDeadEvent(t *testing.T) {
	e, f, l, _ := newThreadEnv(t)
	r := e.launches(2)
	f.postErr = errors.New("posting unavailable")
	e.hook(r, adapter.HookBusy)
	e.declare(r, worker.Declaration{Kind: worker.Complete, NoChange: true, Note: "Already handled",
		ThreadOutcomes: []store.ThreadOutcome{{Thread: "thread-1", Action: "no_change", Reply: "The guard is already present."}}})
	e.tick()
	e.want(l.ID, "following")
	for range 10 {
		e.clk.Add(1000)
		e.tick()
	}

	var id int64
	if err := e.sv.S.DB.QueryRow(`SELECT id FROM events WHERE type = 'kernel.thread_reply' AND status = 'dead'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	f.postErr = nil
	if _, err := Send(e.sv.S, e.clk.Now(), CmdRedrive, "", Command{Event: id}); err != nil {
		t.Fatal(err)
	}
	e.tick()
	if len(f.posts()) != 1 || len(f.resolved) != 1 {
		t.Fatalf("redrive: posts %q resolved %v", f.posts(), f.resolved)
	}
}

func TestThreadDecisionPostsNothing(t *testing.T) {
	e, f, l, _ := newThreadEnv(t)
	r := e.launches(2)
	e.hook(r, adapter.HookBusy)
	e.declare(r, worker.Declaration{Kind: worker.NeedsDecision, Question: "Expand the API?",
		Options: []string{"Keep scope", "Expand"}, Recommendation: "Keep scope",
		ThreadOutcomes: []store.ThreadOutcome{{Thread: "thread-1", Action: "decision", Question: "Expand the API?",
			Options: []string{"Keep scope", "Expand"}, Recommendation: "Keep scope"}}})
	e.tick()
	e.want(l.ID, "parked/decision")
	if len(f.posts()) != 0 || len(f.resolved) != 0 {
		t.Fatal("a decision posted to the forge")
	}
	if got := e.send(CmdAnswer, l.ID, Command{Answer: "Keep scope"}); strings.Contains(got, "rejected") {
		t.Fatal(got)
	}
	r = e.launches(3)
	e.hook(r, adapter.HookBusy)
	e.declare(r, worker.Declaration{Kind: worker.Complete, NoChange: true, Note: "Kept scope",
		ThreadOutcomes: []store.ThreadOutcome{{Thread: "thread-1", Action: "no_change", Reply: "Keeping the agreed API scope."}}})
	e.tick()
	e.want(l.ID, "following")
	if len(f.posts()) != 1 || len(f.resolved) != 1 {
		t.Fatal("captain answer did not finish the held thread")
	}
}

func TestThreadReplyModes(t *testing.T) {
	for _, mode := range []string{"ask", "off"} {
		t.Run(mode, func(t *testing.T) {
			e, f, l, _ := newThreadEnv(t)
			e.repoChecks(devlane.RepoConfig{PRReplies: mode})
			r := e.launches(2)
			e.hook(r, adapter.HookBusy)
			e.declare(r, worker.Declaration{Kind: worker.Complete, NoChange: true, Note: "Already handled",
				ThreadOutcomes: []store.ThreadOutcome{{Thread: "thread-1", Action: "no_change", Reply: "Already guarded."}}})
			e.tick()
			e.want(l.ID, "following")
			if len(f.posts()) != 0 || len(f.resolved) != 0 {
				t.Fatal("posted without permission")
			}
			if mode == "ask" {
				if got := attnKinds(e, l.ID); !strings.Contains(got, "pr_replies") {
					t.Fatalf("no approval attention: %s", got)
				}
				e.send(CmdApproveReplies, l.ID, Command{})
				e.tick()
				if len(f.posts()) != 1 || len(f.resolved) != 1 {
					t.Fatal("approved reply was not posted and resolved")
				}
				e.send(CmdApproveReplies, l.ID, Command{})
				if len(f.posts()) != 1 {
					t.Fatal("approval duplicated reply")
				}
			}
		})
	}
}
