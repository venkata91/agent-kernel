package supervisor

import (
	"context"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/devlane"
)

type adoptForge struct {
	*followForge
	pr devlane.ExistingPR
}

func (f *adoptForge) ReadPR(context.Context, string, int) (*devlane.ExistingPR, error) {
	p := f.pr
	return &p, nil
}

func TestAdoptPR(t *testing.T) {
	e, ff := newFollowEnv(t)
	git(t, e.repo, "checkout", "-b", "hand-opened")
	git(t, e.repo, "push", "origin", "hand-opened")
	head := git(t, e.repo, "rev-parse", "HEAD")
	git(t, e.repo, "checkout", "main")
	f := &adoptForge{followForge: ff, pr: devlane.ExistingPR{
		PR:    devlane.PR{Number: 81, URL: "https://github.com/o/r/pull/81", State: "OPEN", HeadRefOid: head},
		Title: "Hand opened", Body: "Keep the accepted behavior.", Branch: "hand-opened", Base: "main",
	}}
	e.sv.cfg.Forge = f
	id, _, err := Adopt(e.sv.S, e.clk.Now(), Command{Repo: e.repo, PR: 81})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	l := e.want(id, "following")
	if l.Branch != "hand-opened" || l.Task != f.pr.Body || l.PRURL != f.pr.URL ||
		git(t, l.Worktree, "branch", "--show-current") != "hand-opened" {
		t.Fatalf("adopted lane: %+v", l)
	}
	if got, err := DeliveredHead(e.sv.S.DB, id); err != nil || got != head {
		t.Fatalf("head %q: %v", got, err)
	}
	f.pr.CrossRepo = true
	_, ev, err := Adopt(e.sv.S, e.clk.Now(), Command{Repo: e.repo, PR: 82})
	if err != nil {
		t.Fatal(err)
	}
	e.tick()
	v, err := e.sv.S.DB.Query(`SELECT result FROM events WHERE id = ?`, ev)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	if !v.Next() {
		t.Fatal("missing refusal")
	}
	var result string
	if err := v.Scan(&result); err != nil || !strings.Contains(result, "fork") {
		t.Fatalf("fork refusal %q: %v", result, err)
	}
}
