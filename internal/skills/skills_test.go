package skills

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	if p != (Pin{Repo: repo, Tag: "good", SHA: sha, Reviewer: ReviewerAbsent}) {
		t.Fatalf("pin %+v, want the tag's commit %s", p, sha)
	}
	if _, err := os.Stat(filepath.Join(PluginDir(home, p), "skills", "implement", "SKILL.md")); err != nil {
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
	if clones, _ := filepath.Glob(filepath.Join(home, "skills", "bare*")); len(clones) != 0 {
		t.Fatalf("the refused tag's clone stayed: %v", clones)
	}
	if _, err := PinTag(s.DB, home, repo, "missing"); err == nil || !strings.Contains(err.Error(), "no tag missing") {
		t.Fatalf("pinned a tag the repo lacks: %v", err)
	}
	if _, err := PinTag(s.DB, home, repo, "../up"); err == nil {
		t.Fatal("pinned a tag that is not a plain name")
	}
}

func TestValidateOptionalReviewer(t *testing.T) {
	url, _ := skillstest.ReviewerRepo(t)
	dir := strings.TrimPrefix(url, "file://")
	if err := validate(dir, "reviewer"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "plugins", "factory-reviewer", "skills", "review", "SKILL.md")
	if err := os.WriteFile(path, []byte("---\nname: review\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := validate(dir, "reviewer"); err == nil || !strings.Contains(err.Error(), "factory-reviewer") {
		t.Fatalf("invalid reviewer accepted: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := validate(dir, "reviewer"); err == nil || !strings.Contains(err.Error(), "factory-reviewer") {
		t.Fatalf("empty reviewer accepted: %v", err)
	}
}

func TestLaneDirLegacyReviewer(t *testing.T) {
	for _, invalid := range []string{"empty", "frontmatter", "read error", "directory access"} {
		t.Run(invalid, func(t *testing.T) {
			home := t.TempDir()
			p := Pin{Tag: "test", SHA: "abcdef"}
			path := filepath.Join(Dir(home, p), "plugins", ReviewerPlugin, "skills", "review", "SKILL.md")
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			switch invalid {
			case "frontmatter":
				if err := os.WriteFile(path, []byte("---\nname: review\n---\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			case "read error":
				if err := os.Mkdir(path, 0o755); err != nil {
					t.Fatal(err)
				}
			case "directory access":
				dir := filepath.Dir(path)
				if err := os.Remove(dir); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("review", dir); err != nil {
					t.Fatal(err)
				}
			}
			for _, mode := range []struct {
				name     string
				presence string
				recorded bool
			}{
				{name: "legacy"},
				{name: "pinned", presence: ReviewerPresent},
				{name: "recorded", recorded: true},
			} {
				t.Run(mode.name, func(t *testing.T) {
					p.Reviewer = mode.presence
					dir, err := LaneDir(home, p, "report", mode.recorded)
					if mode.name == "legacy" && (invalid == "empty" || invalid == "frontmatter") {
						if dir != "" || err != nil {
							t.Fatalf("legacy reviewer: %q, %v", dir, err)
						}
					} else if err == nil {
						t.Fatalf("invalid reviewer accepted: %q", dir)
					}
				})
			}
		})
	}
}

func TestEnsureReclonesAMissingVersion(t *testing.T) {
	repo, _ := skillstest.Repo(t)
	home, s := t.TempDir(), open(t)
	p, err := PinTag(s.DB, home, repo, "good")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(Dir(home, p)); err != nil {
		t.Fatal(err)
	}
	if err := Ensure(context.Background(), home, p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(PluginDir(home, p), "skills", "implement", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	// A clone of another commit isn't the lane's version.
	other := Pin{Repo: repo, Tag: "good", SHA: strings.Repeat("0", 40)}
	if err := Ensure(context.Background(), home, other); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("ensure accepted a different commit: %v", err)
	}
}

// A clone made again for a lane holds the lane's commit or fails: a pin moved
// to another repo whose tag has other skills doesn't load them.
func TestEnsureRefusesAnotherRepoTag(t *testing.T) {
	repo, sha := skillstest.Repo(t)
	home, s := t.TempDir(), open(t)
	p, err := PinTag(s.DB, home, repo, "good")
	if err != nil {
		t.Fatal(err)
	}
	other := otherRepo(t)
	os.RemoveAll(Dir(home, p))
	err = Ensure(context.Background(), home, Pin{Repo: other, Tag: "good", SHA: p.SHA})
	if err == nil || !strings.HasPrefix(err.Error(), "skills good@"+sha[:7]+" unavailable") {
		t.Fatalf("ensure from another repo: %v", err)
	}
	if _, err := os.Stat(Dir(home, p)); !os.IsNotExist(err) {
		t.Fatalf("kept a clone of the other repo: %v", err)
	}
}

func TestUnpin(t *testing.T) {
	repo, _ := skillstest.Repo(t)
	home, s := t.TempDir(), open(t)
	if _, ok, err := Unpin(s.DB); ok || err != nil {
		t.Fatalf("unpinned with no pin: %v %v", ok, err)
	}
	p, err := PinTag(s.DB, home, repo, "good")
	if err != nil {
		t.Fatal(err)
	}
	if old, ok, err := Unpin(s.DB); !ok || err != nil || old != p {
		t.Fatalf("unpin %+v %v %v", old, ok, err)
	}
	if _, ok, _ := Current(s.DB); ok {
		t.Fatal("still pinned")
	}
	if _, err := os.Stat(PluginDir(home, p)); err != nil {
		t.Fatalf("unpin removed the clone lanes still use: %v", err)
	}
}

// A clone with any change in its tree isn't trusted, and isn't replaced.
func TestDirtyCloneRefused(t *testing.T) {
	repo, _ := skillstest.Repo(t)
	home, s := t.TempDir(), open(t)
	p, err := PinTag(s.DB, home, repo, "good")
	if err != nil {
		t.Fatal(err)
	}
	skill := filepath.Join(PluginDir(home, p), "skills", "implement", "SKILL.md")
	orig, _ := os.ReadFile(skill)
	for name, dirty := range map[string]func() func(){
		"modified": func() func() {
			os.WriteFile(skill, []byte("---\nname: implement\ndescription: changed\n---\n"), 0o644)
			return func() { os.WriteFile(skill, orig, 0o644) }
		},
		"untracked": func() func() {
			extra := filepath.Join(PluginDir(home, p), "skills", "extra", "SKILL.md")
			os.MkdirAll(filepath.Dir(extra), 0o755)
			os.WriteFile(extra, []byte("---\nname: extra\ndescription: more\n---\n"), 0o644)
			return func() { os.RemoveAll(filepath.Dir(extra)) }
		},
		"ignored": func() func() {
			exclude := filepath.Join(Dir(home, p), ".git", "info", "exclude")
			os.MkdirAll(filepath.Dir(exclude), 0o755)
			os.WriteFile(exclude, []byte("*.cache\n"), 0o644)
			junk := filepath.Join(Dir(home, p), "x.cache")
			os.WriteFile(junk, []byte("x"), 0o644)
			return func() { os.Remove(junk); os.Remove(exclude) }
		},
	} {
		undo := dirty()
		if missing, err := Check(home, p); missing || err == nil || !strings.Contains(err.Error(), "changes in its tree") {
			t.Fatalf("%s: check %v %v", name, missing, err)
		}
		if err := Ensure(context.Background(), home, p); err == nil || !strings.Contains(err.Error(), "unavailable") {
			t.Fatalf("%s: ensure %v", name, err)
		}
		if _, err := PinTag(s.DB, home, repo, "good"); err == nil {
			t.Fatalf("%s: pinned over a dirty clone", name)
		}
		undo()
	}
	if b, _ := os.ReadFile(skill); string(b) != string(orig) {
		t.Fatalf("the clone was rewritten: %s", b)
	}
	if missing, err := Check(home, p); missing || err != nil {
		t.Fatalf("clean clone: %v %v", missing, err)
	}
	os.RemoveAll(Dir(home, p))
	if missing, err := Check(home, p); !missing || err != nil {
		t.Fatalf("gone clone: %v %v", missing, err)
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

// otherRepo makes a repo whose tag good holds other skills.
func otherRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "plugins", Plugin, "skills", "implement"), 0o755)
	os.WriteFile(filepath.Join(dir, "plugins", Plugin, "skills", "implement", "SKILL.md"),
		[]byte("---\nname: implement\ndescription: something else\n---\n"), 0o644)
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "."}, {"commit", "-qm", "other"},
		{"tag", "-a", "-m", "good", "good"}} {
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return "file://" + dir
}

// Two versions with the same tag, from two repos, each keep a clone of
// their own.
func TestSameTagTwoVersions(t *testing.T) {
	repo, _ := skillstest.Repo(t)
	home, s := t.TempDir(), open(t)
	a, err := PinTag(s.DB, home, repo, "good")
	if err != nil {
		t.Fatal(err)
	}
	b, err := PinTag(s.DB, home, otherRepo(t), "good")
	if err != nil {
		t.Fatalf("pin the same tag from another repo: %v", err)
	}
	for _, p := range []Pin{a, b} {
		if missing, err := Check(home, p); missing || err != nil {
			t.Fatalf("%s: missing %v, %v", p.Version(), missing, err)
		}
	}
}

// A cancelled clone returns even when git left a child holding its output,
// as an ssh or credential helper can, so the supervisor's shutdown doesn't
// wait on it.
func TestEnsureCancelKillsGitChildren(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no sleep")
	}
	bin := t.TempDir()
	script := "#!/bin/sh\n" + sleep + " 60 &\nexec " + sleep + " 60\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	done := make(chan error, 1)
	go func() {
		done <- Ensure(ctx, t.TempDir(), Pin{Repo: "file:///nonexistent", Tag: "good", SHA: strings.Repeat("4", 40)})
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a cancelled clone succeeded")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Ensure still waits on git's child after the cancel")
	}
}

// A repo given as a relative path is saved absolute, since the supervisor
// runs in another dir. A URL is saved as given.
func TestPinRelativeRepoPath(t *testing.T) {
	url, _ := skillstest.Repo(t)
	dir := strings.TrimPrefix(url, "file://")
	t.Chdir(filepath.Dir(dir))
	home := t.TempDir()
	p, err := Fetch(home, "./"+filepath.Base(dir), "good")
	if err != nil {
		t.Fatal(err)
	}
	if p.Repo != dir {
		t.Fatalf("repo saved as %q, want %q", p.Repo, dir)
	}
	if q, err := Fetch(t.TempDir(), url, "good"); err != nil || q.Repo != url {
		t.Fatalf("url saved as %q: %v", q.Repo, err)
	}
}

// A lost clone is made again from the recorded commit, even after its tag
// is gone from the repo.
func TestEnsureAfterTagDeleted(t *testing.T) {
	url, _ := skillstest.Repo(t)
	home, s := t.TempDir(), open(t)
	p, err := PinTag(s.DB, home, url, "good")
	if err != nil {
		t.Fatal(err)
	}
	repo := strings.TrimPrefix(url, "file://")
	for _, args := range [][]string{{"tag", "-d", "good"}, {"commit", "-q", "--allow-empty", "-m", "later"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@t"},
			args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	os.RemoveAll(Dir(home, p))
	if err := Ensure(context.Background(), home, p); err != nil {
		t.Fatal(err)
	}
	if missing, err := Check(home, p); missing || err != nil {
		t.Fatalf("check %v %v", missing, err)
	}
}
