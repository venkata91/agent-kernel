package devlane

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
)

func writePRTemplate(t *testing.T, dir, name, text string) {
	t.Helper()
	name = filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestPRTemplateInBrief(t *testing.T) {
	dir := t.TempDir()
	template := "## Why\n\n<!-- Explain why. -->\n\n## Testing Done\n"
	writePRTemplate(t, dir, ".github/pull_request_template.md", template)
	l := &store.Lane{ID: "l1", Worktree: dir, Delivery: DeliverPR}
	brief := Brief(l, 1, nil, nil, "")
	for _, want := range []string{"> ## Why", "> <!-- Explain why. -->", "> ## Testing Done",
		"keep the template's headings and order", "fill every section", "remove all HTML comments"} {
		if !strings.Contains(brief, want) {
			t.Errorf("brief lacks %q", want)
		}
	}

	for _, kind := range []string{lane.KindDev, lane.KindReport} {
		l.Pack, l.Delivery = kind, DeliverLocal
		if strings.Contains(Brief(l, 1, nil, nil, ""), "> ## Why") {
			t.Errorf("%s local brief includes a PR template", kind)
		}
	}
}

func TestPRTemplateDiscovery(t *testing.T) {
	for _, tt := range []struct {
		name  string
		files []string
		want  string
	}{
		{"github lower", []string{".github/pull_request_template.md"}, ".github/pull_request_template.md"},
		{"github upper", []string{".github/PULL_REQUEST_TEMPLATE.md"}, ".github/PULL_REQUEST_TEMPLATE.md"},
		{"root", []string{"PULL_REQUEST_TEMPLATE.md"}, "PULL_REQUEST_TEMPLATE.md"},
		{"docs", []string{"docs/pull_request_template.md"}, "docs/pull_request_template.md"},
		{"mixed case", []string{".GiThUb/PuLl_ReQuEsT_TeMpLaTe.MD"}, ".GiThUb/PuLl_ReQuEsT_TeMpLaTe.MD"},
		{"docs mixed case", []string{"DoCs/PULL_request_TEMPLATE.MD"}, "DoCs/PULL_request_TEMPLATE.MD"},
		{"second directory match", []string{".github/unrelated.md", ".GITHUB/pull_request_template.md"}, ".GITHUB/pull_request_template.md"},
		{"first wins", []string{"docs/pull_request_template.md", "PULL_REQUEST_TEMPLATE.md",
			".github/PULL_REQUEST_TEMPLATE.md", ".github/pull_request_template.md"}, ".github/pull_request_template.md"},
		{"root before docs", []string{"docs/pull_request_template.md", "PULL_REQUEST_TEMPLATE.md"}, "PULL_REQUEST_TEMPLATE.md"},
		{"github is a file", []string{".github", "PULL_REQUEST_TEMPLATE.md"}, "PULL_REQUEST_TEMPLATE.md"},
		{"docs is a file", []string{"docs"}, ""},
		{"absent", nil, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, name := range tt.files {
				writePRTemplate(t, dir, name, name)
			}
			got, err := readPRTemplate(dir)
			if err != nil {
				t.Fatal(err)
			}
			if tt.want == "" {
				if got != nil || strings.Contains(Brief(&store.Lane{Worktree: dir}, 1, nil, nil, ""), "Repository PR template") {
					t.Fatal("repo without a template gained template instructions")
				}
			} else if got == nil || *got != tt.want {
				t.Fatalf("template = %v, want %q", got, tt.want)
			}
		})
	}
}

func TestPRTemplateGate(t *testing.T) {
	dir := t.TempDir()
	writePRTemplate(t, dir, ".github/pull_request_template.md",
		"<!--\n## Comment example\n-->\n\n~~~md\n## Code example\n~~~\n\n## Why\n\n<!-- Fill every section. -->\n\n## Testing Done\n\n## Risks\n")
	for _, tt := range []struct {
		name, body string
		reasons    []string
	}{
		{"missing", "## Why\n\nExplain the fix.\n", []string{"Testing Done", "Risks"}},
		{"reordered", "## Why\n\nFix it.\n\n## Risks\n\nNone.\n\n## Testing Done\n\n- `go test ./...`", []string{"Risks"}},
		{"comment", "## Why\n\n<!-- Fill this. -->\n\n## Testing Done\n\n- `go test ./...`\n\n## Risks\n\nNone.", []string{"HTML comment"}},
		{"inline comment example", "## Why\n\nUse `<!--` as an example.\n\n## Testing Done\n\n- `go test ./...`\n\n## Risks\n\nNone.", nil},
		{"nested code span", "## Why\n\nUse `` `<!--` `` as an example.\n\n## Testing Done\n\n- `go test ./...`\n\n## Risks\n\nNone.", nil},
		{"fenced comment example", "## Why\n\n```html\n<!-- Example -->\n```\n\n## Testing Done\n\n- `go test ./...`\n\n## Risks\n\nNone.", nil},
		{"real comment after code", "## Why\n\nUse `<!--`.\n<!-- Remove this. -->\n\n## Testing Done\n\n- `go test ./...`\n\n## Risks\n\nNone.", []string{"HTML comment"}},
		{"unclosed comment", "## Why\n\n<!-- Forgotten close.\n\n## Testing Done\n\n- `go test ./...`\n\n## Risks\n\nNone.", []string{"unclosed HTML comment"}},
		{"code is not a heading", "## Why\n\n```\n## Testing Done\n## Risks\n```", []string{"Testing Done", "Risks"}},
		{"list code is not a heading", "## Why\n\n- ~~~md\n  ## Testing Done\n  ## Risks\n  ~~~", []string{"Testing Done", "Risks"}},
		{"valid", "## Why\n\nFix it.\n\n## Testing Done\n\n- `go test ./...`\n\n## Risks\n\nNone.", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			title := "Follow the PR template"
			l := &store.Lane{ID: "l1", Worktree: dir, Delivery: DeliverPR, PRTitle: &title, PRBody: &tt.body}
			reject := DescriptionReject(l)
			if len(tt.reasons) == 0 && reject.Feedback != "" {
				t.Fatal(reject.Feedback)
			}
			for _, reason := range tt.reasons {
				if !strings.Contains(reject.Feedback, reason) {
					t.Errorf("rejection %q lacks %q", reject.Feedback, reason)
				}
				if tt.name == "unclosed comment" && strings.Contains(reject.Feedback, "template headings") {
					t.Fatal("an unclosed comment was misreported as missing headings")
				}
			}
		})
	}
}

func TestPRTemplateAbsentGate(t *testing.T) {
	title, body := "Keep existing rules", "No template.\n\n<!-- Existing rules allow comments. -->"
	l := &store.Lane{ID: "l1", Worktree: t.TempDir(), Delivery: DeliverPR, PRTitle: &title, PRBody: &body}
	if reject := DescriptionReject(l); reject.Feedback != "" {
		t.Fatal(reject.Feedback)
	}
}

func TestPRTemplateHeadingPunctuation(t *testing.T) {
	dir := t.TempDir()
	heading := "## Testing; rollout \u2014 plan"
	writePRTemplate(t, dir, "PULL_REQUEST_TEMPLATE.md", "## Why\n\n"+heading+"\n")
	body := "## Why\n\nKeep the required headings.\n\n```sh\necho a; echo b\n```\n\n   " + heading + "  \n\n- `go test ./...`"
	for _, tt := range []struct {
		name, title, body, reason string
	}{
		{"required heading", "Keep template headings", body, ""},
		{"CRLF", "Keep template headings", strings.ReplaceAll(body, "\n", "\r\n"), ""},
		{"prose dash", "Keep template headings", body + "\nChanged \u2014 for reviewers.", "em-dash"},
		{"prose semicolon", "Keep template headings", body + "\nChanged; for reviewers.", "semicolon"},
		{"title dash", "Keep \u2014 headings", body, "pr_title contains an em-dash"},
		{"title semicolon", "Keep; headings", body, "pr_title contains a semicolon"},
		{"other heading", "Keep template headings", body + "\n\n## Other; section", "semicolon"},
		{"code example", "Keep template headings", body + "\n\n```md\n" + heading + "\n```", "em-dash"},
		{"changed heading", "Keep template headings", strings.ReplaceAll(body, heading, "## Testing rollout plan"), "template headings"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := &store.Lane{Worktree: dir, Delivery: DeliverPR, PRTitle: &tt.title, PRBody: &tt.body}
			reject := DescriptionReject(l)
			if tt.reason == "" && reject.Feedback != "" {
				t.Fatal(reject.Feedback)
			}
			if tt.reason != "" && !strings.Contains(reject.Feedback, tt.reason) {
				t.Fatalf("rejection %q lacks %q", reject.Feedback, tt.reason)
			}
		})
	}
}

func TestPRTemplateReadError(t *testing.T) {
	for _, kind := range []string{"directory", "outside symlink", "outside github symlink"} {
		t.Run(kind, func(t *testing.T) {
			var logs bytes.Buffer
			writer := log.Writer()
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(writer) })
			dir := t.TempDir()
			name := filepath.Join(dir, "PULL_REQUEST_TEMPLATE.md")
			if kind == "directory" {
				if err := os.Mkdir(name, 0o755); err != nil {
					t.Fatal(err)
				}
			} else {
				outsideDir := t.TempDir()
				outside := filepath.Join(outsideDir, "pull_request_template.md")
				if err := os.WriteFile(outside, []byte("outside worktree"), 0o644); err != nil {
					t.Fatal(err)
				}
				if kind == "outside github symlink" {
					name, outside = filepath.Join(dir, ".github"), outsideDir
				}
				if err := os.Symlink(outside, name); err != nil {
					t.Fatal(err)
				}
			}
			title, body := "Read the template", "Describe the change."
			l := &store.Lane{Worktree: dir, Delivery: DeliverPR, PRTitle: &title, PRBody: &body}
			if reject := DescriptionReject(l); reject.Feedback != "" {
				t.Fatalf("template infrastructure error rejected the worker's prose: %+v", reject)
			}
			if !strings.Contains(logs.String(), "skipping PR template") {
				t.Fatal("template infrastructure error was not logged")
			}
			brief := Brief(l, 1, nil, nil, "")
			if !strings.Contains(brief, "could not read") || strings.Contains(brief, "outside worktree") ||
				strings.Contains(brief, "Delivery is blocked") {
				t.Fatal("prompt hid the read error, included an outside file or blocked delivery")
			}
			body = "Invalid; prose."
			if reject := DescriptionReject(l); !strings.Contains(reject.Feedback, "semicolon") {
				t.Fatal("template infrastructure error disabled ordinary writing checks")
			}
		})
	}
}
