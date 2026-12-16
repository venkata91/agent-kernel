package supervisor

import (
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

// A worker's ruling is saved on its lane, redacted, even when the complete
// sent after it is consumed first.
func TestRulingSaved(t *testing.T) {
	e := newEnv(t, hooked, nil)
	id := e.submit("Add hello.txt")
	e.tick()
	r := e.launches(1)
	e.commit(r, "hello.txt")
	secret := "ghp_" + strings.Repeat("a", 36)
	e.declare(r, worker.Declaration{Kind: worker.Complete, Note: "added"})
	if _, err := worker.Rule(e.sv.S, e.clk.Now(), r.Spec.Token,
		worker.Ruling{What: "kept the v1 API", Why: "the token " + secret + " says so", Cost: "a port"}); err != nil {
		t.Fatal(err)
	}
	e.tick()
	e.want(id, "done")
	rs, err := store.LaneRulings(e.sv.S.DB, id)
	if err != nil || len(rs) != 1 || rs[0].What != "kept the v1 API" || rs[0].Cost != "a port" || rs[0].RunID == 0 {
		t.Fatalf("rulings %+v %v", rs, err)
	}
	if strings.Contains(rs[0].Why, secret) || !strings.Contains(rs[0].Why, "[redacted]") {
		t.Fatalf("not redacted: %q", rs[0].Why)
	}
	as, _ := store.AuditLog(e.sv.S.DB, id, 50)
	var found bool
	for _, a := range as {
		if a.Action == "ruling" {
			found = true
			if a.Detail != "#1" {
				t.Fatalf("audit detail %q", a.Detail)
			}
		}
	}
	if !found {
		t.Fatalf("no ruling audit in %+v", as)
	}
}
