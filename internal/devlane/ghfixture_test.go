package devlane

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// replayGH returns a gh that answers from the responses recorded in
// testdata/gh/<scenario> and runs the caller's --jq filter and --json field
// list on them, so a filter typo or a renamed field fails here rather than
// live. It also returns the log of the calls.
func replayGH(t *testing.T, scenario string) (GH, string) {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("jq is required: the replay gh runs the real --jq filters with it")
		}
		t.Skip("no jq")
	}
	replay, err := filepath.Abs("testdata/gh/replay")
	if err != nil {
		t.Fatal(err)
	}
	fx := filepath.Join(filepath.Dir(replay), scenario)
	if _, err := os.Stat(filepath.Join(fx, "routes")); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	bin := filepath.Join(dir, "gh")
	write(t, bin, "#!/bin/sh\nGH_FIXTURE='"+fx+"' GH_FIXTURE_LOG='"+log+"' exec '"+replay+"' \"$@\"\n")
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	return GH{Bin: bin}, log
}

// An open PR from the repo itself, with its CI run in progress, a protected
// base that requires no checks and rulesets that add none.
func TestPRStatusRecordedOwnRepo(t *testing.T) {
	gh, log := replayGH(t, "agent-kernel")
	st, err := gh.PRStatus(t.Context(), t.TempDir(), "https://github.com/venkata91/agent-kernel/pull/211")
	if err != nil {
		t.Fatal(err)
	}
	head := "7d2e0b10e5c7f7d0fdc22aa8a8ee3e2922aa4ee3"
	yes := true
	want := &PRStatus{State: "OPEN", Author: "venkata91", Head: head, Branch: "fm/ak-captain-mode", Base: "main",
		BaseSHA: "abff2826f69b7e75d55e823431321208ab69a86e", Mergeable: &yes,
		Runs: []CIRun{{ID: 47574582459, Attempt: 1, Name: "CI", Event: "pull_request", Branch: "fm/ak-captain-mode",
			Result: CIPending, PRs: []RunPR{{Number: 211, Base: "main"}}}},
		Checks: []CICheck{{Name: "test", AppID: 15368, App: ActionsApp, Result: CIPass},
			{Name: "race", AppID: 15368, App: ActionsApp, Result: CIPending}},
		Required: []RequiredCheck{}, RequiredKnown: true}
	if !reflect.DeepEqual(st, want) {
		t.Fatalf("got  %+v\nwant %+v", st, want)
	}
	if b, _ := os.ReadFile(log); strings.Count(string(b), "\n") != 8 {
		t.Fatalf("gh calls:\n%s", b)
	}
}

func TestPRStatusRecordedMerged(t *testing.T) {
	gh, _ := replayGH(t, "agent-kernel")
	st, err := gh.PRStatus(t.Context(), t.TempDir(), "https://github.com/venkata91/agent-kernel/pull/203")
	if err != nil || st.State != "MERGED" || st.Head != "001d1d1a3408fe4299f8df4357f276500b66bfa5" ||
		st.Branch != "fm/ak-judge-tripwire" || st.Mergeable != nil {
		t.Fatalf("%+v %v", st, err)
	}
}

// Reviews with inline comments (one on a line the PR since moved, read
// across two pages), a review body over the clip, Actions runs that include a startup failure, a check
// run from another app, and required checks from branch protection.
func TestPRStatusRecordedReviews(t *testing.T) {
	gh, _ := replayGH(t, "cli")
	st, err := gh.PRStatus(t.Context(), t.TempDir(), "https://github.com/cli/cli/pull/15248")
	if err != nil {
		t.Fatal(err)
	}
	if st.State != "OPEN" || st.Author != "BagToad" || st.Base != "trunk" || st.Branch != "bagtoad/ma-01-authresolve" {
		t.Fatalf("%+v", st)
	}
	wantReq := []RequiredCheck{{Context: "build (macos-latest)"}, {Context: "build (ubuntu-latest)"}, {Context: "build (windows-latest)"}}
	if !st.RequiredKnown || !reflect.DeepEqual(st.Required, wantReq) {
		t.Fatalf("required %v %+v", st.RequiredKnown, st.Required)
	}
	results := map[string]int{}
	for _, r := range st.Runs {
		if r.Branch != st.Branch || len(r.PRs) != 1 || r.PRs[0] != (RunPR{Number: 15248, Base: "trunk"}) {
			t.Errorf("run %+v", r)
		}
		results[r.Result]++
	}
	if len(st.Runs) != 6 || results[CIFail] != 3 || results[CIPass] != 3 {
		t.Fatalf("runs %v: %+v", results, st.Runs)
	}
	if len(st.Checks) != 11 || st.Checks[0] != (CICheck{Name: "CodeQL", AppID: 57789, App: "github-advanced-security", Result: CIPass}) {
		t.Fatalf("checks %+v", st.Checks)
	}
	if len(st.Reviews) != 4 {
		t.Fatalf("reviews %+v", st.Reviews)
	}
	bot, reply := st.Reviews[0], st.Reviews[1]
	if bot.ID != 6200305966 || bot.Author != "copilot-pull-request-reviewer[bot]" || bot.State != "COMMENTED" ||
		!strings.HasPrefix(bot.Body, "<!-- ccr-overview-v2 -->") || !strings.HasSuffix(bot.Body, "\n...") ||
		len(bot.Body) > maxReviewText+len("\n...") {
		t.Fatalf("review %+v", bot)
	}
	lines := func(cs []PRComment) []int {
		var out []int
		for _, c := range cs {
			if c.Path != "internal/authresolve/resolver.go" || c.Body == "" {
				t.Errorf("comment %+v", c)
			}
			out = append(out, c.Line)
		}
		return out
	}
	// line is null on an outdated comment; original_line stands in.
	if got := lines(bot.Comments); !reflect.DeepEqual(got, []int{534, 486, 620}) {
		t.Fatalf("bot comment lines %v", got)
	}
	if got := lines(reply.Comments); reply.Body != "" || !reflect.DeepEqual(got, []int{486}) {
		t.Fatalf("reply %+v", reply)
	}
	// These two replies' comments are on the second page (comments.2.json).
	if a, b := lines(st.Reviews[2].Comments), lines(st.Reviews[3].Comments); !reflect.DeepEqual(a, []int{534}) || !reflect.DeepEqual(b, []int{620}) {
		t.Fatalf("second page comment lines %v %v", a, b)
	}
}

// Commit statuses come newest first with many per context; each context
// counts once, at its latest state.
func TestPRStatusRecordedStatuses(t *testing.T) {
	gh, _ := replayGH(t, "kubernetes")
	st, err := gh.PRStatus(t.Context(), t.TempDir(), "https://github.com/kubernetes/kubernetes/pull/144698")
	if err != nil {
		t.Fatal(err)
	}
	// Read by hand from statuses.json: 35 statuses over 13 contexts, newest
	// first; each Prow job went pending, pending, success and tide is pending.
	pass := func(n string) CICheck { return CICheck{Name: n, Result: CIPass} }
	want := []CICheck{pass("pull-kubernetes-e2e-gce"), pass("pull-kubernetes-node-e2e-containerd"),
		pass("pull-kubernetes-integration"), pass("pull-kubernetes-e2e-kind"), pass("pull-kubernetes-verify"),
		pass("pull-kubernetes-unit"), pass("pull-kubernetes-conformance-kind-ga-only-parallel"),
		pass("pull-kubernetes-linter-hints"), pass("pull-kubernetes-cmd"), pass("pull-kubernetes-typecheck"),
		pass("pull-kubernetes-dependencies"), {Name: "tide", Result: CIPending}, pass("EasyCLA")}
	if !reflect.DeepEqual(st.Checks, want) {
		t.Fatalf("got  %+v\nwant %+v", st.Checks, want)
	}
	// EasyCLA is required from one app; Prow's contexts from any source.
	var cla RequiredCheck
	for _, r := range st.Required {
		if r.Context == "EasyCLA" {
			cla = r
		}
	}
	if !st.RequiredKnown || len(st.Required) != 11 || cla.AppID != 17893 {
		t.Fatalf("required %+v", st.Required)
	}
}

// A bot's PR with an approval, skipped runs, and required checks that come
// only from two rulesets, each pinned to an app.
func TestPRStatusRecordedRulesets(t *testing.T) {
	gh, _ := replayGH(t, "otel")
	st, err := gh.PRStatus(t.Context(), t.TempDir(), "https://github.com/open-telemetry/opentelemetry-go/pull/9722")
	if err != nil {
		t.Fatal(err)
	}
	if st.Author != "renovate[bot]" || st.Branch != "renovate/golang.orgx" {
		t.Fatalf("%s %s", st.Author, st.Branch)
	}
	want := []RequiredCheck{{Context: "EasyCLA", AppID: 17893}, {Context: "lint", AppID: 15368}, {Context: "test-race", AppID: 15368},
		{Context: "test-coverage", AppID: 15368}, {Context: "test-compatibility", AppID: 15368}}
	if !st.RequiredKnown || !reflect.DeepEqual(st.Required, want) {
		t.Fatalf("required %+v", st.Required)
	}
	count := func(results ...string) map[string]int {
		m := map[string]int{}
		for _, r := range results {
			m[r]++
		}
		return m
	}
	var runs, checks []string
	for _, r := range st.Runs {
		runs = append(runs, r.Result)
	}
	for _, c := range st.Checks {
		checks = append(checks, c.Result)
	}
	if got := count(runs...); !reflect.DeepEqual(got, map[string]int{CIPass: 8, CIOther: 2}) {
		t.Fatalf("runs %v", got)
	}
	// 51 check runs and the EasyCLA commit status.
	if got := count(checks...); !reflect.DeepEqual(got, map[string]int{CIPass: 50, CIOther: 2}) {
		t.Fatalf("checks %v", got)
	}
	var states []string
	for _, r := range st.Reviews {
		states = append(states, r.Author+" "+r.State)
	}
	if len(states) != 4 || states[2] != "pellared APPROVED" {
		t.Fatalf("reviews %v", states)
	}
}

// FindPR's --json fields are ones gh knows, and the recorded gh pr list
// output fills every one of them.
func TestFindPRRecorded(t *testing.T) {
	gh, log := replayGH(t, "agent-kernel")
	pr, err := gh.FindPR(t.Context(), t.TempDir(), "fm/ak-captain-mode")
	if err != nil || pr == nil || *pr != (PR{Number: 211, URL: "https://github.com/venkata91/agent-kernel/pull/211", State: "OPEN",
		HeadRefOid: "7d2e0b10e5c7f7d0fdc22aa8a8ee3e2922aa4ee3"}) {
		t.Fatalf("open: %+v %v", pr, err)
	}
	pr, err = gh.FindPR(t.Context(), t.TempDir(), "fm/ak-judge-tripwire")
	if err != nil || pr == nil || pr.Number != 203 || pr.State != "MERGED" || pr.HeadRefOid != "001d1d1a3408fe4299f8df4357f276500b66bfa5" {
		t.Fatalf("merged: %+v %v", pr, err)
	}
	if pr, err := gh.FindPR(t.Context(), t.TempDir(), "no-such-branch"); err == nil {
		t.Fatalf("unrecorded branch: %+v", pr)
	}
	if b, _ := os.ReadFile(log); !strings.Contains(string(b), "--json number,url,state,headRefOid,isCrossRepository") {
		t.Fatalf("gh calls:\n%s", b)
	}

	// Every PR whose head is trunk in cli/cli comes from a fork.
	gh, _ = replayGH(t, "cli")
	if pr, err := gh.FindPR(t.Context(), t.TempDir(), "trunk"); err != nil || pr != nil {
		t.Fatalf("forks: %+v %v", pr, err)
	}
}

// The replay gh really runs what it's given: a filter that doesn't fit the
// response, a field gh doesn't know, or one the recording lacks all fail.
func TestReplayGHRunsFilters(t *testing.T) {
	gh, _ := replayGH(t, "agent-kernel")
	dir := t.TempDir()
	path := "repos/venkata91/agent-kernel/actions/runs?per_page=100&head_sha=7d2e0b10e5c7f7d0fdc22aa8a8ee3e2922aa4ee3"
	if out, err := gh.run(t.Context(), dir, "api", "--paginate", "--jq", ".workflow_runs[] | .name", path); err != nil || out != "CI" {
		t.Fatalf("%q %v", out, err)
	}
	if out, err := gh.run(t.Context(), dir, "api", "--paginate", "--jq", ".workflow_run[] | .name", path); err == nil {
		t.Fatalf("typo'd filter ran: %q", out)
	}
	if _, err := gh.run(t.Context(), dir, "pr", "list", "--head", "fm/ak-captain-mode", "--state", "all", "--json", "number,headSha"); err == nil ||
		!strings.Contains(err.Error(), `Unknown JSON field: "headSha"`) {
		t.Fatalf("unknown field: %v", err)
	}
	if _, err := gh.run(t.Context(), dir, "pr", "list", "--head", "fm/ak-captain-mode", "--state", "all", "--json", "number,title"); err == nil ||
		!strings.Contains(err.Error(), "fixture lacks field title") {
		t.Fatalf("unrecorded field: %v", err)
	}
}
