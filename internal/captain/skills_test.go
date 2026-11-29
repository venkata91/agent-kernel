package captain

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

// A client with a strict YAML parser drops a skill whose frontmatter doesn't
// parse, so every SKILL.md must parse as YAML and carry a name and description.
func TestSkillFrontmatterParses(t *testing.T) {
	paths, err := filepath.Glob("../../plugins/*/skills/*/SKILL.md")
	if err != nil || len(paths) == 0 {
		t.Fatalf("no skills found: %v", err)
	}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		rest, ok := bytes.CutPrefix(b, []byte("---\n"))
		fm, _, closed := bytes.Cut(rest, []byte("\n---\n"))
		if !ok || !closed {
			t.Errorf("%s: no --- frontmatter block", p)
			continue
		}
		var meta struct{ Name, Description string }
		if err := yaml.Unmarshal(fm, &meta); err != nil {
			t.Errorf("%s: frontmatter isn't valid YAML: %v", p, err)
			continue
		}
		if meta.Name == "" || meta.Description == "" {
			t.Errorf("%s: frontmatter needs a name and a description, got %+v", p, meta)
		}
	}
}
