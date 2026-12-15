package devlane

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParsePRURL(t *testing.T) {
	host, repo, n, err := ParsePRURL("https://github.example/o/r/pull/12")
	if err != nil || host != "github.example" || repo != "o/r" || n != 12 {
		t.Fatalf("%q %q %d %v", host, repo, n, err)
	}
	for _, bad := range []string{"", "https://github.com/o/r", "https://github.com/o/r/issues/1", "https://github.com/o/r/pull/x",
		"https://github.com/o/r/pull/0", "/o/r/pull/1"} {
		if _, _, _, err := ParsePRURL(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

// fakeGH writes a gh that answers each API path with what its --jq filter
// would print, and logs its arguments.
func fakeGH(t *testing.T, answers map[string]string) (GH, string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	var b strings.Builder
	b.WriteString("#!/bin/sh\necho \"$*\" >> " + log + "\nfor a; do p=$a; done\ncase \"$p\" in\n")
	for path, out := range answers {
		b.WriteString("'" + path + "') cat <<'EOF'\n" + out + "\nEOF\n;;\n")
	}
	b.WriteString("*) echo \"gh: Not Found (HTTP 404)\" >&2; exit 1;;\nesac\n")
	bin := filepath.Join(dir, "gh")
	write(t, bin, b.String())
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	return GH{Bin: bin}, log
}

func TestPRStatus(t *testing.T) {
	r := "repos/o/r"
	gh, log := fakeGH(t, map[string]string{
		r + "/pulls/3": `{"state":"open","merged":false,"author":"me","head":"abc","branch":"ak/l1","base":"main",` +
			`"base_sha":"b1","mergeable":true}`,
		r + "/actions/runs?per_page=100&head_sha=abc": `{"id":7,"run_attempt":2,"name":"ci","event":"push",` +
			`"head_branch":"ak/l1","status":"completed","conclusion":"failure"}
{"id":8,"run_attempt":1,"name":"lint","event":"pull_request","head_branch":"ak/l1","status":"in_progress","conclusion":null,` +
			`"prs":[{"number":3,"base":"main"}]}`,
		r + "/commits/abc/check-runs?per_page=100": `{"name":"build","status":"completed","conclusion":"success","app_id":15368,` +
			`"app":"github-actions"}
{"name":"ext","status":"completed","conclusion":"skipped","app_id":9,"app":"other"}`,
		r + "/commits/abc/statuses?per_page=100": `{"context":"deploy","state":"failure"}
{"context":"deploy","state":"success"}`,
		r + "/branches/main":                    `{"protected":true,"listed":true,"checks":[{"context":"build","app_id":15368}],"contexts":["build"]}`,
		r + "/rules/branches/main?per_page=100": `{"context":"deploy","app_id":null}`,
		r + "/pulls/3/reviews?per_page=100": `{"id":42,"author":"rev","state":"CHANGES_REQUESTED","commit_id":"abc",` +
			`"body":"  fix it  "}
{"id":43,"author":"bot","state":"COMMENTED","commit_id":"abc","body":""}`,
		r + "/pulls/3/comments?per_page=100": `{"id":5,"review":42,"path":"a.go","line":3,"body":"here"}
{"id":6,"review":99,"path":"b.go","line":1,"body":"orphan"}`,
		r + "/issues/3/comments?per_page=100": `{"id":9,"author":"rev","body":" and the docs "}`,
	})
	st, err := gh.PRStatus(t.Context(), t.TempDir(), "https://github.example/o/r/pull/3")
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	want := &PRStatus{State: "OPEN", Author: "me", Head: "abc", Branch: "ak/l1", Base: "main", BaseSHA: "b1", Mergeable: &yes,
		Runs: []CIRun{{ID: 7, Attempt: 2, Name: "ci", Event: "push", Branch: "ak/l1", Result: CIFail},
			{ID: 8, Attempt: 1, Name: "lint", Event: "pull_request", Branch: "ak/l1", Result: CIPending,
				PRs: []RunPR{{Number: 3, Base: "main"}}}},
		Checks: []CICheck{{Name: "build", AppID: 15368, App: ActionsApp, Result: CIPass},
			{Name: "ext", AppID: 9, App: "other", Result: CIOther}, {Name: "deploy", Result: CIFail}},
		Required:      []RequiredCheck{{Context: "build", AppID: 15368}, {Context: "deploy"}},
		RequiredKnown: true,
		Reviews: []PRReview{{ID: 42, Author: "rev", State: "CHANGES_REQUESTED", CommitID: "abc", Body: "fix it",
			Comments: []PRComment{{ID: 5, Path: "a.go", Line: 3, Body: "here"}}},
			{ID: 43, Author: "bot", State: "COMMENTED", CommitID: "abc"}},
		Comments: []PRNote{{ID: 9, Author: "rev", Body: "and the docs"}}}
	if !reflect.DeepEqual(st, want) {
		t.Fatalf("got  %+v\nwant %+v", st, want)
	}
	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), "api --hostname github.example --paginate --jq") {
		t.Fatalf("gh calls:\n%s", b)
	}
}

func TestPRStatusMerged(t *testing.T) {
	gh, log := fakeGH(t, map[string]string{
		"repos/o/r/pulls/3":                        `{"state":"closed","merged":true,"head":"abc","branch":"ak/l1","base":"main","mergeable":null}`,
		"repos/o/r/issues/3/comments?per_page=100": `{"id":9,"author":"ak","body":"done\n\n<!-- agent-kernel reply lane=l1 round=1 -->"}`,
	})
	st, err := gh.PRStatus(t.Context(), t.TempDir(), "https://github.com/o/r/pull/3")
	if err != nil || st.State != "MERGED" || st.Mergeable != nil || !Replied(st, "l1", 1, "ak") {
		t.Fatalf("%+v %v", st, err)
	}
	// A merged PR needs no more reads than its comments, which say what
	// the kernel replied.
	if b, _ := os.ReadFile(log); strings.Count(string(b), "\n") != 2 {
		t.Fatalf("gh calls:\n%s", b)
	}
}

// A long thread keeps every comment, and a long reply its tag, past the
// clips on what's kept of a read.
func TestPRStatusKeepsAllComments(t *testing.T) {
	r := "repos/o/r"
	var inline, notes []string
	for i := range 35 {
		inline = append(inline, fmt.Sprintf(`{"id":%d,"review":42,"path":"a.go","line":%d,"body":"n%d"}`, 100+i, i, i))
		notes = append(notes, fmt.Sprintf(`{"id":%d,"author":"rev","body":"c%d"}`, 200+i, i))
	}
	reply := FollowReply("l1", 1, strings.Repeat("long answer. ", 400), "", nil)
	b, _ := json.Marshal(map[string]any{"id": 300, "author": "ak", "body": reply})
	notes = append(notes, string(b))
	gh, _ := fakeGH(t, map[string]string{
		r + "/pulls/3": `{"state":"open","merged":false,"head":"abc","branch":"ak/l1","base":"main","mergeable":true}`,
		r + "/actions/runs?per_page=100&head_sha=abc": ``,
		r + "/commits/abc/check-runs?per_page=100":    ``,
		r + "/commits/abc/statuses?per_page=100":      ``,
		r + "/branches/main":                          `{"protected":false,"listed":false,"checks":[],"contexts":[]}`,
		r + "/rules/branches/main?per_page=100":       ``,
		r + "/pulls/3/reviews?per_page=100":           `{"id":42,"author":"rev","state":"COMMENTED","commit_id":"abc","body":""}`,
		r + "/pulls/3/comments?per_page=100":          strings.Join(inline, "\n"),
		r + "/issues/3/comments?per_page=100":         strings.Join(notes, "\n"),
	})
	st, err := gh.PRStatus(t.Context(), t.TempDir(), "https://github.com/o/r/pull/3")
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Reviews[0].Comments) != 35 || len(st.Comments) != 36 || st.Comments[0].ID != 200 {
		t.Fatalf("%d inline, %d comments", len(st.Reviews[0].Comments), len(st.Comments))
	}
	last := st.Comments[35]
	if len(last.Body) >= len(reply) || !Replied(st, "l1", 1, "ak") || !last.Ours("ak") {
		t.Fatalf("reply %d bytes of %d: %+v", len(last.Body), len(reply), last.Reply)
	}
	kept := st.Bounded()
	if len(kept.Reviews[0].Comments) != maxComments || len(kept.Comments) != maxComments ||
		kept.Comments[maxComments-1].ID != 300 || len(st.Reviews[0].Comments) != 35 {
		t.Fatalf("kept %d inline, %d comments", len(kept.Reviews[0].Comments), len(kept.Comments))
	}
}

// A protected base this token can't see the checks of, or a ruleset read
// that fails, leaves the required checks unknown rather than empty.
func TestPRStatusRequiredUnknown(t *testing.T) {
	r := "repos/o/r"
	answers := map[string]string{
		r + "/pulls/3": `{"state":"open","merged":false,"head":"abc","branch":"ak/l1","base":"main","mergeable":null}`,
		r + "/actions/runs?per_page=100&head_sha=abc": ``,
		r + "/commits/abc/check-runs?per_page=100":    ``,
		r + "/commits/abc/statuses?per_page=100":      ``,
		r + "/branches/main":                          `{"protected":true,"listed":false,"checks":[],"contexts":[]}`,
		r + "/rules/branches/main?per_page=100":       ``,
		r + "/pulls/3/reviews?per_page=100":           ``,
		r + "/pulls/3/comments?per_page=100":          ``,
		r + "/issues/3/comments?per_page=100":         ``,
	}
	gh, _ := fakeGH(t, answers)
	st, err := gh.PRStatus(t.Context(), t.TempDir(), "https://github.com/o/r/pull/3")
	if err != nil || st.RequiredKnown {
		t.Fatalf("%+v %v", st, err)
	}
	answers[r+"/branches/main"] = `{"protected":false,"listed":false,"checks":[],"contexts":[]}`
	delete(answers, r+"/rules/branches/main?per_page=100")
	gh, _ = fakeGH(t, answers)
	if st, err := gh.PRStatus(t.Context(), t.TempDir(), "https://github.com/o/r/pull/3"); err != nil || st.RequiredKnown {
		t.Fatalf("%+v %v", st, err)
	}
}

// A base branch can hold # or %, which the API path must escape.
func TestPRStatusEscapesBase(t *testing.T) {
	r := "repos/o/r"
	gh, _ := fakeGH(t, map[string]string{
		r + "/pulls/3": `{"state":"open","merged":false,"head":"abc","branch":"ak/l1","base":"rel/#2","mergeable":null}`,
		r + "/actions/runs?per_page=100&head_sha=abc": ``,
		r + "/commits/abc/check-runs?per_page=100":    ``,
		r + "/commits/abc/statuses?per_page=100":      ``,
		r + "/branches/rel/%232":                      `{"protected":false,"listed":false,"checks":[],"contexts":[]}`,
		r + "/rules/branches/rel/%232?per_page=100":   ``,
		r + "/pulls/3/reviews?per_page=100":           ``,
		r + "/pulls/3/comments?per_page=100":          ``,
		r + "/issues/3/comments?per_page=100":         ``,
	})
	st, err := gh.PRStatus(t.Context(), t.TempDir(), "https://github.com/o/r/pull/3")
	if err != nil || !st.RequiredKnown {
		t.Fatalf("%+v %v", st, err)
	}
}

func TestPRStatusRateLimited(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "gh")
	write(t, bin, "#!/bin/sh\necho 'gh: API rate limit exceeded for user ID 1. (HTTP 403)' >&2\nexit 1\n")
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := GH{Bin: bin}.PRStatus(t.Context(), dir, "https://github.com/o/r/pull/3")
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("err %v", err)
	}
}
