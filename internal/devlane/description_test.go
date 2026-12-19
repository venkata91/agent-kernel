package devlane

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/store"
)

func TestGHLargeUnicodePRBody(t *testing.T) {
	for _, mode := range []string{"create", "edit"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			bin, err := filepath.Abs("../../demo/fake-gh")
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			t.Setenv("FAKE_GH_DIR", dir)
			gh := GH{Bin: bin}
			wt := f.worktree(t, "unicode")
			commit(t, wt, "change.txt", "change")
			must(t, wt, "push", "-q", "origin", "HEAD:ak/unicode")
			title, body := "Describe the change", strings.Repeat("\u754c", 50000)+"\n\n"
			l := &store.Lane{Delivery: DeliverPR, Worktree: wt, PRTitle: &title, PRBody: &body}
			if reject := DescriptionReject(l); reject.Feedback != "" {
				t.Fatal(reject.Feedback)
			}
			if mode == "create" {
				if _, err := gh.CreatePR(t.Context(), wt, "main", "ak/unicode", title, body); err != nil {
					t.Fatal(err)
				}
			} else {
				pr, err := gh.CreatePR(t.Context(), wt, "main", "ak/unicode", "Initial title", "Initial description.")
				if err != nil {
					t.Fatal(err)
				}
				if err := gh.EditPR(t.Context(), wt, pr.URL, title, body); err != nil {
					t.Fatal(err)
				}
			}
			pr, err := gh.FindPR(t.Context(), wt, "ak/unicode")
			if err != nil || pr == nil || pr.Title != title || pr.Body != body {
				t.Fatalf("large Unicode body did not round-trip: %v", err)
			}
			calls, err := os.ReadFile(filepath.Join(dir, "calls.log"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(calls), "--body-file -") || strings.Contains(string(calls), "\u754c") {
				t.Fatal("PR body was not sent outside the command arguments")
			}
		})
	}
}

func TestPRDescriptionGate(t *testing.T) {
	for _, tt := range []struct {
		name, title, body, reason string
	}{
		{"valid", "Let workers write PR descriptions", "Write for reviewers.\n\n## Testing Done\n\n- `go test ./...`", ""},
		{"dash", "Write PR descriptions", "Changed \u2014 for reviewers.", "em-dash"},
		{"title dash", "Write \u2014 descriptions", "Changed.", "em-dash"},
		{"title semicolon", "Write; descriptions", "Changed.", "semicolon"},
		{"semicolon", "Write descriptions", "Changed; for reviewers.", "semicolon"},
		{"inline", "Write descriptions", "Ran `echo a; echo b`.", ""},
		{"fenced", "Write descriptions", "Ran:\n```sh\necho a; echo b\n```\n", ""},
		{"tilde fence", "Write descriptions", "Ran:\n~~~sh\necho a; echo b\n~~~\n", ""},
		{"list fence", "Write descriptions", "- ~~~sh\n  echo a; echo b\n  ~~~", ""},
		{"ordered list fence", "Write descriptions", "1. ```sh\n   echo a; echo b\n   ```", ""},
		{"nested list fence", "Write descriptions", "- Commands\n  - ~~~sh\n    echo a; echo b\n    ~~~", ""},
		{"list paragraph fence", "Write descriptions", "- Commands\n\n    ~~~sh\n    echo a; echo b\n    ~~~", ""},
		{"lazy list continuation", "Write descriptions", "- Commands\ncontinued\n    ~~~sh\n    echo a; echo b\n    ~~~", ""},
		{"nested quote fence", "Write descriptions", "> > ~~~sh\n> > echo a; echo b\n> > ~~~", ""},
		{"quoted list fence", "Write descriptions", "> - ~~~sh\n>   echo a; echo b\n>   ~~~", ""},
		{"list quote fence", "Write descriptions", "- > ~~~sh\n  > echo a; echo b\n  > ~~~", ""},
		{"list tab fence", "Write descriptions", "-\t~~~sh\n\techo a; echo b\n\t~~~", ""},
		{"fence content is not a list", "Write descriptions", "- ~~~sh\n  - ~~~\n  echo a; echo b\n  ~~~", ""},
		{"closed list fence", "Write descriptions", "- ~~~sh\n  echo a; echo b\n  ~~~\n\nChanged; prose.", "semicolon"},
		{"list fence ends with container", "Write descriptions", "- ~~~sh\n  echo a; echo b\nChanged; prose.", "semicolon"},
		{"quote fence ends with container", "Write descriptions", "> ~~~sh\n> echo a; echo b\nChanged; prose.", "semicolon"},
		{"prose is not a fence", "Write descriptions", "- Prose ~~~\n  Changed; prose.", "semicolon"},
		{"ordered prose is not a list", "Write descriptions", "Prose\n2. ~~~sh\n   Changed; prose.\n   ~~~", "semicolon"},
		{"nested backticks", "Write descriptions", "Use ``echo `a`; echo b``.", ""},
		{"unclosed inline", "Write descriptions", "An unmatched ` is prose; reject it.", "semicolon"},
		{"escaped inline", "Write descriptions", "Escaped \\` is prose; not code \\`.", "semicolon"},
		{"paragraphs", "Write descriptions", "Unmatched ` opener\n\nProse; then `.", "semicolon"},
		{"code boundary", "Write descriptions", "`opener\n```\ncode\n```\nProse; then `.", "semicolon"},
		{"empty title", " \n", "Changed.", "title"},
		{"empty body", "Write descriptions", " \n", "body"},
		{"oversize", "Write descriptions", strings.Repeat("x", 65537), "65536"},
		{"footer counts", "Write descriptions", strings.Repeat("x", 65536), "65536"},
		{"unicode characters", "Write descriptions", strings.Repeat("\u00e9", 40000), ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := &store.Lane{ID: "l1", Delivery: DeliverPR, PRTitle: &tt.title, PRBody: &tt.body}
			rej := DescriptionReject(l)
			if tt.reason == "" && rej.Feedback != "" {
				t.Fatal(rej.Feedback)
			}
			if tt.reason != "" && !strings.Contains(rej.Feedback, tt.reason) {
				t.Fatalf("got %q, want %q", rej.Feedback, tt.reason)
			}
		})
	}
}

func TestPRBodyUsesWorkerProse(t *testing.T) {
	body := "Workers write the description for reviewers.\n\n## Testing Done\n\n- `go test ./...`\n"
	l := &store.Lane{ID: "l1", Task: "internal task"}
	if got, want := prBody(l, body), body+"\n\nOpened by agent-kernel for lane l1."; got != want {
		t.Fatalf("body = %q, want %q", got, want)
	}
	if got := prBody(l, strings.Repeat("x", 70000)); len([]rune(got)) > 65536 ||
		!strings.HasSuffix(got, "Opened by agent-kernel for lane l1.") {
		t.Fatalf("clipped body length %d", len([]rune(got)))
	}
}

func TestPREditRetryFindsLandedEdit(t *testing.T) {
	f := newFixture(t)
	s := openStore(t)
	forge := &fakeForge{origin: f.origin, prs: map[string]*PR{}}
	wt := f.worktree(t, "edit")
	l := f.newLane(t, s, "edit", wt)
	commit(t, wt, "first.txt", "first")
	d, err := Deliver(t.Context(), s, 1, l, forge, "")
	if err != nil || d.PRURL == "" {
		t.Fatalf("initial delivery: %+v %v", d, err)
	}
	l.PRURL = d.PRURL
	title, body := "Update the description", "Describe the fix for reviewers."
	l.PRTitle, l.PRBody = &title, &body
	head := commit(t, wt, "fix.txt", "fix")
	forge.crashEdit = true
	if _, err := Deliver(t.Context(), s, 2, l, forge, "internal status"); err == nil {
		t.Fatal("expected the edit's interrupted result")
	}
	if forge.editHead != head {
		t.Fatal("description edit ran before the push landed")
	}
	d, err = Deliver(t.Context(), s, 3, l, forge, "internal status")
	if err != nil || d.Head != head || forge.edits != 1 {
		t.Fatalf("retry: %+v %v, edits=%d", d, err, forge.edits)
	}
}
