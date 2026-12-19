package supervisor

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/memory"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/worker"
)

func auditDetail(rows []store.AuditRow, action string) string {
	for _, r := range rows {
		if r.Action == action {
			return r.Detail
		}
	}
	return ""
}

// A worker's learning reaches the next worker on the same repo only once the
// user confirms it, and notes a worker relied on count as reinforced.
func TestMemoryAcrossLanes(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	u, err := memory.Add(e.sv.S.DB, e.clk.Now(), memory.Note{Scope: memory.User, Text: "Commit subjects in the imperative."})
	if err != nil {
		t.Fatal(err)
	}
	id := e.submit("Add hello.txt")
	e.tick()
	r := e.launches(1)
	if !strings.Contains(r.Spec.Prompt, "### From the user") || !strings.Contains(r.Spec.Prompt, "- #1 Commit subjects") ||
		strings.Contains(r.Spec.Prompt, "About this repo") || !strings.Contains(r.Spec.Prompt, "as memory_used") {
		t.Fatalf("first brief:\n%s", r.Spec.Prompt)
	}

	if _, err := worker.Propose(e.sv.S, e.clk.Now(), r.Spec.Token,
		worker.Learning{Note: "Run ./gen.sh before ./test.sh.", Corrects: 99}); err != nil {
		t.Fatal(err)
	}
	e.tick()
	key, err := memory.RepoKey(e.repo)
	if err != nil || key != strings.TrimSuffix(e.origin, ".git") {
		t.Fatalf("key %q %v", key, err)
	}
	ms, _ := store.ListMemory(e.sv.S.DB, store.MemoryFilter{Scope: memory.Repo, Repo: key})
	if len(ms) != 1 || ms[0].Status != memory.Unreviewed || ms[0].LaneID != id || ms[0].Source != memory.FromWorker ||
		ms[0].Corrects != 0 {
		t.Fatalf("notes %+v", ms)
	}
	note := ms[0]
	audit, _ := store.AuditLog(e.sv.S.DB, id, 100)
	if d := auditDetail(audit, "memory_noted"); d != "#2" {
		t.Fatalf("memory_noted %q", d)
	}

	e.clk.Add(3 * 86400)
	e.commit(r, "hello.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete, Note: "added", MemoryUsed: []int64{u.Note.ID, 42}})
	e.tick()
	e.want(id, "done")
	if m, _ := store.GetMemory(e.sv.S.DB, u.Note.ID); m.Reinforced != 1 || m.ReinforcedAt != e.clk.Now() {
		t.Fatalf("user note %+v", m)
	}
	audit, _ = store.AuditLog(e.sv.S.DB, id, 100)
	if d := auditDetail(audit, "memory_used"); d != "#1; ignored #42: not in its brief" {
		t.Fatalf("memory_used %q", d)
	}

	id2 := e.submit("Add bye.txt")
	e.tick()
	r2 := e.launches(2)
	p := r2.Spec.Prompt
	if strings.Contains(p, "Unreviewed") || strings.Contains(p, "About this repo") || strings.Contains(p, "gen.sh") {
		t.Fatalf("second brief:\n%s", p)
	}
	audit, _ = store.AuditLog(e.sv.S.DB, id2, 100)
	if d := auditDetail(audit, "launch"); !strings.HasSuffix(d, ", memory #1") {
		t.Fatalf("launch detail %q", d)
	}

	// Naming an unreviewed note doesn't count, but the audit says so.
	e.commit(r2, "bye.txt")
	e.declare(r2, worker.Declaration{Kind: worker.Complete, Note: "added", MemoryUsed: []int64{note.ID}})
	e.tick()
	e.want(id2, "done")
	audit, _ = store.AuditLog(e.sv.S.DB, id2, 100)
	if d := auditDetail(audit, "memory_used"); d != "ignored #2: not in its brief" {
		t.Fatalf("memory_used %q", d)
	}

	// The user confirms it; the next brief lists it as the repo's.
	if _, err := memory.Confirm(e.sv.S.DB, e.clk.Now(), []int64{note.ID}, ""); err != nil {
		t.Fatal(err)
	}
	e.submit("Add again.txt")
	e.tick()
	if p := e.launches(3).Spec.Prompt; !strings.Contains(p, "### About this repo ("+key+")\n\n- #2 Run ./gen.sh") ||
		strings.Contains(p, "Unreviewed") {
		t.Fatalf("third brief:\n%s", p)
	}
}

// A note sent alongside complete is kept, though complete ends the run first.
func TestRememberWithComplete(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	id := e.submit("Add hello.txt")
	e.tick()
	r := e.launches(1)
	e.commit(r, "hello.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete, Note: "added"})
	if _, err := worker.Propose(e.sv.S, e.clk.Now(), r.Spec.Token, worker.Learning{Note: "Run ./gen.sh first."}); err != nil {
		t.Fatal(err)
	}
	e.tick()
	e.want(id, "done")
	ms, _ := store.ListMemory(e.sv.S.DB, store.MemoryFilter{LaneID: id})
	if len(ms) != 1 || ms[0].Status != memory.Unreviewed || ms[0].Text != "Run ./gen.sh first." {
		t.Fatalf("notes %+v", ms)
	}
}

// Notes age out at launch, before the brief is written.
func TestMemoryCuratedAtLaunch(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	key, _ := memory.RepoKey(e.repo)
	memory.Add(e.sv.S.DB, e.clk.Now(), memory.Note{Scope: memory.Repo, Repo: key, Text: "CI is red.", Until: "PR 9 lands"})
	e.clk.Add(memory.PerishableDays * 86400)
	e.submit("x")
	e.tick()
	if p := e.launches(1).Spec.Prompt; strings.Contains(p, "## Memory") {
		t.Fatalf("expired note in brief:\n%s", p)
	}
	if m, _ := store.GetMemory(e.sv.S.DB, 1); m.Status != memory.Archived {
		t.Fatalf("%+v", m)
	}
}

// A worker's note that pushes the repo over budget says what it archived,
// and a refused one leaves nothing behind.
func TestRememberBudget(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	key, _ := memory.RepoKey(e.repo)
	big := func(c string) string { return strings.Repeat(c, 900) }
	for _, c := range []string{"a", "b"} {
		if _, err := memory.Add(e.sv.S.DB, e.clk.Now(), memory.Note{Scope: memory.Repo, Repo: key, Text: big(c),
			Source: memory.FromWorker}); err != nil {
			t.Fatal(err)
		}
	}
	id := e.submit("x")
	e.tick()
	r := e.launches(1)
	remember := func(text string) string {
		t.Helper()
		if _, err := worker.Propose(e.sv.S, e.clk.Now(), r.Spec.Token, worker.Learning{Note: text}); err != nil {
			t.Fatal(err)
		}
		e.tick()
		audit, _ := store.AuditLog(e.sv.S.DB, id, 100)
		return audit[0].Action + " " + audit[0].Detail
	}
	if got := remember(big("c")); !strings.HasPrefix(got, "memory_noted archived #1 over budget, #3") {
		t.Fatalf("audit %q", got)
	}

	// Pinned unreviewed notes alone over their budget (only reachable by hand)
	// refuse the worker's note, and its insert and archives roll back.
	for _, c := range []string{"p", "q", "r"} {
		m := store.Memory{Scope: memory.Repo, Repo: key, Text: big(c), Norm: big(c), Tier: memory.Pinned,
			Status: memory.Unreviewed, Source: memory.FromWorker, LaneID: "l0", CreatedAt: 1, ReinforcedAt: 1}
		if err := store.InsertMemory(e.sv.S.DB, &m); err != nil {
			t.Fatal(err)
		}
	}
	before, _ := store.ListMemory(e.sv.S.DB, store.MemoryFilter{})
	if got := remember(big("d")); !strings.HasPrefix(got, "memory_refused memory for "+key+" is full") {
		t.Fatalf("audit %q", got)
	}
	after, _ := store.ListMemory(e.sv.S.DB, store.MemoryFilter{})
	if len(after) != len(before) {
		t.Fatalf("a refused note left %d notes, want %d", len(after), len(before))
	}
	for i := range after {
		if after[i].Status != before[i].Status {
			t.Fatalf("#%d went from %s to %s", after[i].ID, before[i].Status, after[i].Status)
		}
	}
}

// A worker saving the text of a note the user rejected is told so at once.
// If the user rejects it after the worker sent it, the supervisor refuses it
// and the lane's audit says so.
func TestRememberRejectedNote(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	key, _ := memory.RepoKey(e.repo)
	add := func(text string) int64 {
		t.Helper()
		w, err := memory.Add(e.sv.S.DB, e.clk.Now(), memory.Note{Scope: memory.Repo, Repo: key, Text: text,
			Source: memory.FromWorker})
		if err != nil {
			t.Fatal(err)
		}
		return w.Note.ID
	}
	reject := func(id int64) {
		t.Helper()
		if _, err := memory.Forget(e.sv.S.DB, e.clk.Now(), []int64{id}, "wrong"); err != nil {
			t.Fatal(err)
		}
	}
	reject(add("Lint is slow."))
	id := e.submit("x")
	e.tick()
	r := e.launches(1)
	if _, err := worker.Propose(e.sv.S, e.clk.Now(), r.Spec.Token, worker.Learning{Note: "lint is slow"}); err == nil ||
		!strings.Contains(err.Error(), "the user dropped this note as #1 (rejected by the user: wrong)") {
		t.Fatalf("propose: %v", err)
	}

	w := add("Tests need Docker.")
	if _, err := worker.Propose(e.sv.S, e.clk.Now(), r.Spec.Token, worker.Learning{Note: "Tests need Docker."}); err != nil {
		t.Fatal(err)
	}
	reject(w)
	e.tick()
	audit, _ := store.AuditLog(e.sv.S.DB, id, 100)
	if got := audit[0].Action + " " + audit[0].Detail; !strings.HasPrefix(got,
		"memory_refused the user dropped this note as #2 (rejected by the user: wrong)") {
		t.Fatalf("audit %q", got)
	}
	if live, _ := store.ListMemory(e.sv.S.DB, store.MemoryFilter{Statuses: []string{memory.Unreviewed}}); len(live) != 0 {
		t.Fatalf("restated note saved: %+v", live)
	}
}

// A reviewer's brief has no memory section, so its launch loads no notes.
func TestReviewGetsNoMemory(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	if _, err := memory.Add(e.sv.S.DB, e.clk.Now(), memory.Note{Scope: memory.User, Text: "Commit subjects in the imperative."}); err != nil {
		t.Fatal(err)
	}
	id := e.submitReviewed("add a greeting")
	e.tick()
	r := e.launches(1)
	if !strings.Contains(r.Spec.Prompt, "## Memory") {
		t.Fatalf("worker brief:\n%s", r.Spec.Prompt)
	}
	rv, rr := e.finish(id, r, "a.txt")
	if p := rr.Spec.Prompt; strings.Contains(p, "## Memory") || strings.Contains(p, "imperative") {
		t.Fatalf("review brief:\n%s", rr.Spec.Prompt)
	}
	audit, _ := store.AuditLog(e.sv.S.DB, rv.ID, 100)
	if d := auditDetail(audit, "launch"); d == "" || strings.Contains(d, "memory") {
		t.Fatalf("review launch detail %q", d)
	}
}

// Notes left out of a brief for size are named in the launch audit, and not
// listed as notes the worker got.
func TestLaunchAuditNamesDroppedNotes(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	// Pinned notes kept over the budget, as the user may.
	for i := 0; i < 20; i++ {
		text := strings.Repeat(string(rune('a'+i)), 900)
		if err := store.InsertMemory(e.sv.S.DB, &store.Memory{Scope: memory.User, Text: text, Norm: memory.Normalize(text),
			Tier: memory.Pinned, Status: memory.Active, Source: memory.FromUser}); err != nil {
			t.Fatal(err)
		}
	}
	id := e.submit("Add hello.txt")
	e.tick()
	e.launches(1)
	audit, _ := store.AuditLog(e.sv.S.DB, id, 100)
	d := auditDetail(audit, "launch")
	shown, dropped, ok := strings.Cut(d, " notes did not fit in the brief: ")
	if !ok || !strings.Contains(shown, ", memory #1 #2 ") || strings.Contains(shown, "#20") || !strings.HasSuffix(dropped, " #20") {
		t.Fatalf("launch detail %q", d)
	}
	// A note the brief dropped doesn't count as used.
	r := e.launches(1)
	e.clk.Add(86400)
	e.commit(r, "hello.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete, Note: "added", MemoryUsed: []int64{1, 20}})
	e.tick()
	e.want(id, "done")
	if m, _ := store.GetMemory(e.sv.S.DB, 20); m.Reinforced != 0 {
		t.Fatalf("dropped note reinforced: %+v", m)
	}
	audit, _ = store.AuditLog(e.sv.S.DB, id, 100)
	if d := auditDetail(audit, "memory_used"); d != "#1; ignored #20: not in its brief" {
		t.Fatalf("memory_used %q", d)
	}
}

// memory_used counts only notes the run's brief showed.
func TestMemoryUsedOnlyFromBrief(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	key, _ := memory.RepoKey(e.repo)
	shown, err := memory.Add(e.sv.S.DB, e.clk.Now(), memory.Note{Scope: memory.Repo, Repo: key, Text: "Run ./gen.sh first."})
	if err != nil {
		t.Fatal(err)
	}
	id := e.submit("Add hello.txt")
	e.tick()
	r := e.launches(1)
	// A live note on this repo that the brief never showed.
	later, err := memory.Add(e.sv.S.DB, e.clk.Now(), memory.Note{Scope: memory.Repo, Repo: key, Text: "CI is slow."})
	if err != nil {
		t.Fatal(err)
	}
	e.clk.Add(86400)
	e.commit(r, "hello.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete, Note: "added",
		MemoryUsed: []int64{shown.Note.ID, later.Note.ID}})
	e.tick()
	e.want(id, "done")
	if m, _ := store.GetMemory(e.sv.S.DB, shown.Note.ID); m.Reinforced != 1 || m.ReinforcedAt != e.clk.Now() {
		t.Fatalf("note in the brief %+v", m)
	}
	if m, _ := store.GetMemory(e.sv.S.DB, later.Note.ID); m.Reinforced != 0 || m.ReinforcedAt == e.clk.Now() {
		t.Fatalf("note not in the brief %+v", m)
	}
	audit, _ := store.AuditLog(e.sv.S.DB, id, 100)
	if d := auditDetail(audit, "memory_used"); d != "#1; ignored #2: not in its brief" {
		t.Fatalf("memory_used %q", d)
	}
}

// A worker that repoints origin from its worktree (which shares the repo's
// config) moves neither its notes nor its delivery: the lane keeps origin as
// it was at submit, and stops for the user once it sees the change.
func TestOriginPinnedAtSubmit(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, func(c *Config) { c.MaxAttempts = 2 })
	id := e.submit("Add hello.txt")
	e.tick()
	r := e.launches(1)
	other := filepath.Join(e.tmp, "other.git")
	git(t, e.tmp, "init", "-q", "--bare", "-b", "main", other)
	git(t, e.repo, "push", "-q", other, "HEAD:main")
	git(t, r.Spec.Worktree, "remote", "set-url", "origin", other)

	if _, err := worker.Propose(e.sv.S, e.clk.Now(), r.Spec.Token, worker.Learning{Note: "Run ./gen.sh first."}); err != nil {
		t.Fatal(err)
	}
	e.tick()
	ms, _ := store.ListMemory(e.sv.S.DB, store.MemoryFilter{Scope: memory.Repo})
	if len(ms) != 1 || ms[0].Repo != strings.TrimSuffix(e.origin, ".git") {
		t.Fatalf("notes %+v", ms)
	}

	// Delivery goes dead, not the lane, and nothing reaches the new origin.
	e.commit(r, "hello.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete, Note: "added"})
	e.tick()
	e.clk.Add(10)
	e.tick()
	e.want(id, "verifying")
	dead, _ := store.ListEvents(e.sv.S.DB, "dead", id, 10)
	if len(dead) != 1 || dead[0].Type != "kernel.deliver" || !strings.Contains(dead[0].LastError, other) ||
		!strings.HasSuffix(dead[0].LastError, "then redrive the delivery") {
		t.Fatalf("dead %+v", dead)
	}
	branch := "refs/heads/ak/" + id
	if out, err := exec.Command("git", "-C", other, "rev-parse", "-q", "--verify", branch).Output(); err == nil {
		t.Fatalf("pushed to the new origin: %s", out)
	}
	if e.fg.creates != 0 {
		t.Fatal("opened a PR")
	}
	// Restoring origin and redriving delivers without a new run.
	git(t, e.repo, "remote", "set-url", "origin", e.origin)
	if res := e.send(CmdRedrive, "", Command{Event: dead[0].ID}); !strings.Contains(res, "requeued") {
		t.Fatalf("redrive: %q", res)
	}
	e.want(id, "done")

	git(t, e.repo, "remote", "set-url", "origin", other)
	if res := e.send(CmdCleanup, id, Command{}); !strings.Contains(res, "changed after the lane was submitted") ||
		!strings.Contains(res, "then clean it up again") {
		t.Fatalf("cleanup: %s", res)
	}

	// A lane isn't relaunched while origin is moved.
	git(t, e.repo, "remote", "set-url", "origin", e.origin)
	id2 := e.submit("Add bye.txt")
	e.tick()
	r2 := e.launches(2)
	git(t, r2.Spec.Worktree, "remote", "set-url", "origin", other)
	e.declare(r2, worker.Declaration{Kind: worker.Fail, Note: "stop"})
	e.tick()
	e.want(id2, "failed")
	e.send(CmdRetry, id2, Command{})
	e.tick()
	if l := e.want(id2, "failed"); !strings.Contains(l.OutcomeReason, "changed after the lane was submitted") ||
		!strings.HasSuffix(l.OutcomeReason, "then retry the lane") {
		t.Fatalf("launch: %q", l.OutcomeReason)
	}
	e.launches(2)
	git(t, e.repo, "remote", "set-url", "origin", e.origin)
	e.send(CmdRetry, id2, Command{})
	e.tick()
	e.want(id2, "running")
}

// Git resolves a relative origin URL against the directory it runs in, so the
// landed check fetches the lane's recorded URL rather than origin by name.
func TestCleanupRelativeOrigin(t *testing.T) {
	parallelForgeTest(t)
	e := newEnv(t, hooked, nil)
	git(t, e.repo, "remote", "set-url", "origin", "../origin.git")
	id := e.submit("Add hello.txt")
	e.tick()
	r := e.launches(1)
	e.commit(r, "hello.txt")
	e.declare(r, worker.Declaration{Kind: worker.Complete, Note: "added"})
	e.tick()
	e.want(id, "done")
	if res := e.send(CmdCleanup, id, Command{}); res != "worktree removed; lane closed" {
		t.Fatalf("cleanup: %s", res)
	}
}
