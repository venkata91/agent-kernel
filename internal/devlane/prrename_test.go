package devlane

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/store"
)

type renameForge struct {
	*fakeForge
	gh GH
}

func (f renameForge) SamePR(ctx context.Context, dir, old, current string) (string, error) {
	return f.gh.SamePR(ctx, dir, old, current)
}

func TestDeliverRenamedPR(t *testing.T) {
	const old = "https://github.com/old/r/pull/7"
	for _, tt := range []struct {
		name, current, oldID, newID string
		accept                      bool
	}{
		{"renamed owner", "https://github.com/new/r/pull/7", "42", "42", true},
		{"different repo", "https://github.com/new/r/pull/7", "42", "43", false},
		{"different number", "https://github.com/new/r/pull/8", "42", "42", false},
		{"lookup error", "https://github.com/new/r/pull/7", "42", "", false},
		{"non GitHub", "https://gitlab.com/new/r/pull/7", "42", "42", false},
		{"not a web PR", "ssh://github.com/new/r/pull/7", "42", "42", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			wt := f.worktree(t, "rename")
			head := commit(t, wt, "change", "hello")
			s := openStore(t)
			l := &store.Lane{ID: "rename", Pack: "dev", State: "verifying", Repo: f.repo, Worktree: wt,
				Branch: "ak/rename", BaseBranch: "main", Delivery: DeliverPR, PRURL: old}
			if err := store.InsertLane(s.DB, l); err != nil {
				t.Fatal(err)
			}
			if err := store.SaveForgePR(s.DB, &store.ForgePR{LaneID: l.ID, PRURL: old, Status: `{"state":"OPEN"}`}); err != nil {
				t.Fatal(err)
			}
			answers := map[string]string{"repos/old/r": tt.oldID}
			if tt.newID != "" {
				answers["repos/new/r"] = tt.newID
			}
			answers["renamed-account"] = "account-token"
			gh, log := fakeGH(t, answers)
			if err := store.InsertRepo(s.DB, &store.Repo{Name: "repo", Path: f.repo,
				Origin: "https://github.com/old/r.git", Account: "renamed-account"}); err != nil {
				t.Fatal(err)
			}
			UseAccounts(s.DB, gh.Bin)
			t.Cleanup(func() { UseAccounts(nil, "") })
			forge := renameForge{fakeForge: &fakeForge{origin: f.origin, prs: map[string]*PR{
				l.Branch: {Number: 7, URL: tt.current, State: "OPEN", HeadRefOid: head},
			}}, gh: gh}
			d, err := DeliverHead(t.Context(), s, 100, l, forge, "done", head)
			if tt.accept {
				if err != nil || d.PRURL != tt.current {
					t.Fatalf("delivery = %+v, %v", d, err)
				}
				stored, err := store.GetLane(s.DB, l.ID)
				if err != nil || stored.PRURL != tt.current {
					t.Fatalf("lane URL not rewritten: %+v, %v", stored, err)
				}
				polled, err := store.GetForgePR(s.DB, l.ID)
				if err != nil || polled.PRURL != tt.current || polled.Status != `{"state":"OPEN"}` {
					t.Fatalf("poll record not preserved: %+v, %v", polled, err)
				}
				rows, err := store.AuditLog(s.DB, l.ID, 10)
				if err != nil || len(rows) == 0 || !strings.Contains(rows[0].Detail, "PR was renamed from "+old+" to "+tt.current) {
					t.Fatalf("missing rename history: %+v, %v", rows, err)
				}
				calls, _ := os.ReadFile(log)
				if !strings.Contains(string(calls), "auth token --hostname github.com --user renamed-account") {
					t.Fatalf("rename check did not use configured account: %s", calls)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), "a lane with a PR never opens a new one") {
					t.Fatalf("delivery was not refused: %+v, %v", d, err)
				}
				stored, err := store.GetLane(s.DB, l.ID)
				if err != nil || stored.PRURL != old || l.PRURL != old {
					t.Fatalf("refusal changed URL: %+v, %v", stored, err)
				}
			}
			if forge.creates != 0 {
				t.Fatal("delivery opened another PR")
			}
		})
	}
}
