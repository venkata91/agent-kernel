package devlane

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The PR head comes from origin's refs/pull, which no branch names, and a
// branch already there (a relaunch) is kept as it is.
func TestFetchPR(t *testing.T) {
	f := newFixture(t)
	must(t, f.seed, "checkout", "-qb", "feature")
	head := commit(t, f.seed, "f.txt", "f")
	must(t, f.seed, "push", "-q", "origin", "HEAD:refs/pull/3/head")
	if _, err := FetchPR(context.Background(), f.repo, "ak/p", 4); err == nil {
		t.Fatal("fetched a PR origin doesn't have")
	}
	if got, err := FetchPR(context.Background(), f.repo, "ak/p", 3); err != nil || got != head {
		t.Fatalf("FetchPR: %q %v, want %s", got, err, head)
	}
	commit(t, f.seed, "g.txt", "g")
	must(t, f.seed, "push", "-q", "-f", "origin", "HEAD:refs/pull/3/head")
	if got, err := FetchPR(context.Background(), f.repo, "ak/p", 3); err != nil || got != head {
		t.Fatalf("FetchPR again: %q %v, want %s", got, err, head)
	}
}

// Each part of the pack is read on its own: one gh failure is noted in
// errors.txt and the others are still written, read-only. Every read names
// origin's repo, so gh's own remote choice (upstream before origin) can't
// pick another repo's PR.
func TestWritePRPack(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "gh")
	write(t, bin, `#!/bin/sh
case "$*" in
"pr view 9 -R ghe.example/fork/r --json "*) echo "{\"number\":$3}" ;;
"pr diff 9 -R ghe.example/fork/r") echo "diff --git a/x b/x" ;;
"api --hostname ghe.example "*" repos/fork/r/pulls/9/comments") echo "HTTP 403: rate limit" >&2; exit 1 ;;
*) echo "unexpected: $*" >&2; exit 1 ;;
esac
`)
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "pr")
	if err := (GH{Bin: bin}).WritePRPack(t.Context(), t.TempDir(), "ghe.example/fork/r", 9, out); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(out, name))
		if err != nil {
			t.Fatal(err)
		}
		if fi, _ := os.Stat(filepath.Join(out, name)); fi.Mode().Perm()&0o222 != 0 {
			t.Fatalf("%s is writable: %v", name, fi.Mode())
		}
		return string(b)
	}
	if got := read(PRPackView); got != "{\"number\":9}\n" {
		t.Fatalf("pr.json %q", got)
	}
	if got := read(PRPackDiff); !strings.HasPrefix(got, "diff --git") {
		t.Fatalf("pr.diff %q", got)
	}
	if got := read(PRPackErrors); !strings.Contains(got, PRPackComments) || !strings.Contains(got, "rate limit") {
		t.Fatalf("errors.txt %q", got)
	}
	if _, err := os.Stat(filepath.Join(out, PRPackComments)); err == nil {
		t.Fatal("wrote the comments gh failed to read")
	}
}

// gh logs in to real hosts, so an SSH origin's host alias is read through
// ssh -G (as gh does), and other origins keep their host.
func TestGHRepo(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "ssh")
	write(t, bin, `#!/bin/sh
case "$2" in
github-work) printf 'user git\nhostname github.com\nport 22\n' ;;
*) printf 'hostname %s\n' "$2" ;;
esac
`)
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	old := sshBin
	sshBin = bin
	t.Cleanup(func() { sshBin = old })
	for _, c := range []struct{ url, key, want string }{
		{"git@github-work:o/r.git", "github-work/o/r", "github.com/o/r"},
		{"ssh://git@github-work/o/r.git", "github-work/o/r", "github.com/o/r"},
		{"git@ghe.example:o/r.git", "ghe.example/o/r", "ghe.example/o/r"},
		{"https://github-work/o/r", "github-work/o/r", "github-work/o/r"},
		{"/srv/git/r", "/srv/git/r", "/srv/git/r"},
	} {
		if got := GHRepo(c.url, c.key); got != c.want {
			t.Errorf("GHRepo(%q, %q) = %q, want %q", c.url, c.key, got, c.want)
		}
	}
	sshBin = filepath.Join(t.TempDir(), "missing")
	if got := GHRepo("git@github-work:o/r.git", "github-work/o/r"); got != "github-work/o/r" {
		t.Errorf("with no ssh: %q", got)
	}
}

// A launch refused after the pack was written is retried in the same run
// dir: the pack is written again, and an earlier attempt's errors.txt goes.
func TestWritePRPackAgain(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "gh")
	write(t, bin, `#!/bin/sh
case "$1" in
api) [ -f "$0.ok" ] || { echo "HTTP 502" >&2; exit 1; }; echo '{"body":"nit"}' ;;
*) echo "{}" ;;
esac
`)
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "pr")
	gh := GH{Bin: bin}
	if err := gh.WritePRPack(t.Context(), dir, "github.com/o/r", 9, out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(out, PRPackErrors)); err != nil {
		t.Fatalf("first pack has no errors.txt: %v", err)
	}
	write(t, bin+".ok", "")
	if err := gh.WritePRPack(t.Context(), dir, "github.com/o/r", 9, out); err != nil {
		t.Fatalf("second pack into the same dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, PRPackErrors)); err == nil {
		t.Fatal("kept the first attempt's errors.txt")
	}
	if b, err := os.ReadFile(filepath.Join(out, PRPackComments)); err != nil || !strings.Contains(string(b), "nit") {
		t.Fatalf("comments %q %v", b, err)
	}
}
