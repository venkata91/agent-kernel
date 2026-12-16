package skills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/skills/skillstest"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/testenv"
)

func TestMain(m *testing.M) {
	testenv.ScrubGit()
	os.Exit(m.Run())
}

func open(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "ak.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestPinClonesTheTagAndSavesIt(t *testing.T) {
	repo, sha := skillstest.Repo(t)
	home, s := t.TempDir(), open(t)
	p, err := PinTag(s.DB, home, repo, "good")
	if err != nil {
		t.Fatal(err)
	}
	if p != (Pin{Repo: repo, Tag: "good", SHA: sha}) {
		t.Fatalf("pin %+v, want the tag's commit %s", p, sha)
	}
	if _, err := os.Stat(filepath.Join(PluginDir(home, "good"), "skills", "implement", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	got, ok, err := Current(s.DB)
	if err != nil || !ok || got != p {
		t.Fatalf("current %+v %v %v", got, ok, err)
	}
}

func TestPinRefusesATagWithoutTheWorkerPack(t *testing.T) {
	repo, _ := skillstest.Repo(t)
	home, s := t.TempDir(), open(t)
	first, err := PinTag(s.DB, home, repo, "good")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PinTag(s.DB, home, repo, "bare"); err == nil || !strings.Contains(err.Error(), "plugins/factory-worker/skills") {
		t.Fatalf("pinned a tag with no pack: %v", err)
	}
	if got, _, _ := Current(s.DB); got != first {
		t.Fatalf("pin changed to %+v", got)
	}
	if _, err := os.Stat(Dir(home, "bare")); !os.IsNotExist(err) {
		t.Fatalf("the refused tag's clone stayed: %v", err)
	}
	if _, err := PinTag(s.DB, home, repo, "missing"); err == nil || !strings.Contains(err.Error(), "no tag missing") {
		t.Fatalf("pinned a tag the repo lacks: %v", err)
	}
	if _, err := PinTag(s.DB, home, repo, "../up"); err == nil {
		t.Fatal("pinned a tag that is not a plain name")
	}
}

func TestEnsureReclonesAMissingVersion(t *testing.T) {
	repo, _ := skillstest.Repo(t)
	home, s := t.TempDir(), open(t)
	p, err := PinTag(s.DB, home, repo, "good")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(Dir(home, "good")); err != nil {
		t.Fatal(err)
	}
	if err := Ensure(home, p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(PluginDir(home, "good"), "skills", "implement", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	// A clone of another commit isn't the lane's version.
	other := Pin{Repo: repo, Tag: "good", SHA: strings.Repeat("0", 40)}
	if err := Ensure(home, other); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("ensure accepted a different commit: %v", err)
	}
}

func TestVersionText(t *testing.T) {
	p := Pin{Tag: "v0.1.0", SHA: "0123456789abcdef0123456789abcdef01234567"}
	if p.Version() != "v0.1.0@0123456789abcdef0123456789abcdef01234567" {
		t.Fatal(p.Version())
	}
	if got := Short(p.Version()); got != "v0.1.0@0123456" {
		t.Fatal(got)
	}
	if got := Short(""); got != "none" {
		t.Fatal(got)
	}
	tag, sha, ok := ParseVersion(p.Version())
	if !ok || tag != p.Tag || sha != p.SHA {
		t.Fatal(tag, sha, ok)
	}
}
