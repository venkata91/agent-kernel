package devlane

import (
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/store"
)

func TestJudgeConfigValidate(t *testing.T) {
	ok := map[string][]string{"review_done": {"rule", "cheap", "strong"}, "worker_stuck": {"cheap"},
		"worker_question": {"rule", "strong"}}
	for class, tiers := range ok {
		j := JudgeConfig{Classes: map[string]JudgeClass{class: {Tiers: tiers}}}
		if err := j.Validate(); err != nil {
			t.Errorf("%s %v: %v", class, tiers, err)
		}
	}
	bad := []map[string]JudgeClass{
		{"merge_ready": {Tiers: []string{"rule"}}},
		{"review_done": {}},
		{"review_done": {Tiers: []string{"cheap", "rule"}}},
		{"review_done": {Tiers: []string{"cheap", "cheap"}}},
		{"review_done": {Tiers: []string{"medium"}}},
	}
	for _, c := range bad {
		if err := (&JudgeConfig{Classes: c}).Validate(); err == nil {
			t.Errorf("%+v validated", c)
		}
	}
	if err := (&JudgeConfig{}).Validate(); err != nil {
		t.Errorf("empty block: %v", err)
	}
}

func TestJudgeConfigModels(t *testing.T) {
	j := &JudgeConfig{Models: JudgeModels{Strong: "block-strong"}, Classes: map[string]JudgeClass{
		"review_done":  {Tiers: []string{"rule", "cheap", "strong"}, Models: JudgeModels{Cheap: "class-cheap"}},
		"worker_stuck": {Tiers: []string{"cheap"}},
	}}
	for _, c := range []struct{ class, tier, harness, want string }{
		{"review_done", TierCheap, "", "class-cheap"},
		{"review_done", TierStrong, "", "block-strong"},
		{"worker_stuck", TierCheap, "", DefaultCheapModel},
		{"worker_stuck", TierCheap, "claude-code", DefaultCheapModel},
		{"worker_question", TierStrong, "", "block-strong"},
		{"review_done", TierRule, "", ""},
		// Copilot names the default models its own way; a configured model
		// still wins.
		{"worker_stuck", TierCheap, "copilot", "claude-haiku-5.5"},
		{"worker_question", TierStrong, "copilot", "block-strong"},
		{"review_done", TierCheap, "copilot", "class-cheap"},
		{"review_done", TierRule, "copilot", ""},
	} {
		if got := j.Model(c.class, c.tier, c.harness); got != c.want {
			t.Errorf("%s %s on %q: %q, want %q", c.class, c.tier, c.harness, got, c.want)
		}
	}
	if got := (&JudgeConfig{}).Model("review_done", TierStrong, "copilot"); got != "claude-opus-5.5" {
		t.Errorf("copilot strong default %q", got)
	}
	if got := j.Tiers("worker_question"); len(got) != 1 || got[0] != TierRule {
		t.Errorf("unlisted class tiers %v", got)
	}
	if !j.Severities() || (&JudgeConfig{Classes: map[string]JudgeClass{"worker_stuck": {}}}).Severities() ||
		(*JudgeConfig)(nil).Severities() {
		t.Error("severities only with a review_done class")
	}
}

func TestChangeDiff(t *testing.T) {
	f := newFixture(t)
	wt := f.worktree(t, "d")
	head := commit(t, wt, "a.txt", strings.Repeat("line\n", 50))
	stat, diff, cut, err := ChangeDiff(f.repo, "main", head, 1<<20)
	if err != nil || cut != 0 || !strings.Contains(stat, "a.txt") || !strings.Contains(diff, "+line") {
		t.Fatalf("stat %q diff %q cut %d, %v", stat, diff, cut, err)
	}
	full := len(diff)
	_, short, cut, err := ChangeDiff(f.repo, "main", head, 200)
	if err != nil || cut != full || len(short) > 200 || !strings.HasSuffix(short, "+line") {
		t.Fatalf("cut diff %q (%d), cut %d of %d, %v", short, len(short), cut, full, err)
	}
	if _, _, _, err := ChangeDiff(f.repo, "main", "no-such-ref", 100); err == nil {
		t.Fatal("bad head read")
	}
}

// A review lane with severities asks for a severity per finding and says
// what happens without a blocking one; a judge lane's brief is its task.
func TestBriefSeveritiesAndJudge(t *testing.T) {
	l := &store.Lane{ID: "l1-r1", Pack: "review", Task: "Fix the cache", Repo: "/r", Worktree: "/w", BaseBranch: "main"}
	plain := Brief(l, 1, nil, nil, "")
	l.Severities = true
	sev := Brief(l, 1, nil, nil, "")
	for _, want := range []string{"blocking", "should_fix", "nit", "Only blocking findings go back"} {
		if !strings.Contains(sev, want) || strings.Contains(plain, want) {
			t.Errorf("%q: severities brief has it %v, plain %v", want, strings.Contains(sev, want), strings.Contains(plain, want))
		}
	}
	if !strings.Contains(plain, "only if you would block") || strings.Contains(sev, "only if you would block") {
		t.Error("only the plain brief limits findings to blocking ones")
	}
	if strings.Contains(sev, "\u2014") {
		t.Error("em dash in the brief")
	}
	j := &store.Lane{ID: "l1-j1", Pack: "judge", Task: "the whole prompt"}
	if b := Brief(j, 1, []store.Decision{{Question: "q?"}}, nil, "mem"); b != "the whole prompt" {
		t.Errorf("judge brief %q", b)
	}
}
