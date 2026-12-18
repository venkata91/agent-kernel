package devlane

import (
	"os"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/store"
)

func TestOriginRename(t *testing.T) {
	for _, tt := range []struct {
		name, old, current, oldID, newID string
		want                             bool
	}{
		{"renamed", "https://github.com/old/r.git", "git@github.com:new/r.git", "42", "42", true},
		{"different", "https://github.com/old/r.git", "https://github.com/new/r.git", "42", "43", false},
		{"lookup error", "https://github.com/old/r.git", "https://github.com/new/r.git", "42", "", false},
		{"old lookup error", "https://github.com/old/r.git", "https://github.com/new/r.git", "", "42", false},
		{"invalid id", "https://github.com/old/r.git", "https://github.com/new/r.git", "null", "null", false},
		{"non github", "https://gitlab.com/old/r.git", "https://gitlab.com/new/r.git", "42", "42", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			must(t, f.repo, "remote", "set-url", "origin", tt.current)
			answers := map[string]string{}
			if tt.oldID != "" {
				answers["repos/old/r"] = tt.oldID
			}
			if tt.newID != "" {
				answers["repos/new/r"] = tt.newID
			}
			gh, log := fakeGH(t, answers)
			l := &store.Lane{Repo: f.repo, OriginURL: tt.old, PushURL: tt.old}
			fetch, push, ok := gh.OriginRename(t.Context(), l)
			if ok != tt.want || ok && (fetch != tt.current || push != tt.current) {
				t.Fatalf("rename = %q, %q, %v", fetch, push, ok)
			}
			if l.OriginURL != tt.old || l.PushURL != tt.old {
				t.Fatal("verification mutated lane before persistence")
			}
			calls, _ := os.ReadFile(log)
			if tt.name == "non github" && len(calls) != 0 {
				t.Fatalf("non-GitHub origin queried: %s", calls)
			}
			if tt.want && (!strings.Contains(string(calls), "--jq .id repos/old/r") ||
				!strings.Contains(string(calls), "--jq .id repos/new/r")) {
				t.Fatalf("missing identity lookups: %s", calls)
			}
		})
	}
}
