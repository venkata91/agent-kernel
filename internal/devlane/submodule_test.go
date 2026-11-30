package devlane

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/store"
)

// A worker can commit a gitlink to a repo it made inside its worktree, with
// config that runs code, or set core.fsmonitor in the config its worktree
// shares. The kernel's git calls on the worktree must run none of it (#100).
func TestPlantedSubmoduleRunsNothing(t *testing.T) {
	for _, k := range []string{"GIT_SSH_COMMAND", "GIT_SSH"} {
		t.Setenv(k, "") // registers the restore
		os.Unsetenv(k)  // so the planted core.sshCommand is what a fetch would run
	}
	f := newFixture(t)
	wt := f.worktree(t, "p")
	ran := filepath.Join(f.tmp, "ran")
	script := func(name string) string {
		p := filepath.Join(f.tmp, name)
		write(t, p, "#!/bin/sh\necho "+name+" >> '"+ran+"'\nexit 1\n")
		os.Chmod(p, 0o755)
		return p
	}

	sub := filepath.Join(wt, "sub")
	must(t, f.tmp, "init", "-q", "-b", "main", sub)
	write(t, filepath.Join(sub, "f.txt"), "x\n")
	must(t, sub, "add", ".")
	must(t, sub, "commit", "-qm", "sub")
	// "ignore = none" overrides -c diff.ignoreSubmodules, which is why Dirty
	// passes --ignore-submodules. The -c fetch setting holds against
	// fetchRecurseSubmodules.
	write(t, filepath.Join(wt, ".gitmodules"), "[submodule \"sub\"]\n\tpath = sub\n\turl = ./sub\n"+
		"\tignore = none\n\tfetchRecurseSubmodules = true\n")
	must(t, wt, "add", ".")
	must(t, wt, "commit", "-qm", "plant")
	head := must(t, wt, "rev-parse", "HEAD")
	must(t, wt, "push", "-q", "origin", "HEAD:refs/heads/ak/p")

	must(t, sub, "config", "core.fsmonitor", script("fsmonitor"))
	must(t, sub, "config", "filter.evil.clean", script("filter"))
	must(t, sub, "config", "core.sshCommand", script("ssh"))
	must(t, sub, "remote", "add", "origin", "ssh://example.invalid/x")
	write(t, filepath.Join(sub, ".git", "info", "attributes"), "* filter=evil\n")
	os.MkdirAll(filepath.Join(sub, ".git", "hooks"), 0o755)
	os.Rename(script("post-index-change"), filepath.Join(sub, ".git", "hooks", "post-index-change"))
	write(t, filepath.Join(sub, "f.txt"), "y\n") // a stat change, so status reads the file
	// The worktree shares your checkout's config, which a worker can write too.
	must(t, wt, "config", "core.fsmonitor", script("fsmonitor-common"))
	// The lane's commit reaches origin's main, so the next fetch sees the
	// gitlink change.
	must(t, f.origin, "update-ref", "refs/heads/main", head)

	if d, err := Dirty(wt); err != nil || d != "" {
		t.Errorf("dirty %q %v", d, err)
	}
	if _, err := Changes(wt, "main"); err != nil {
		t.Error(err)
	}
	if _, _, err := Precheck(t.Context(), &store.Lane{Worktree: wt, BaseBranch: "main", Branch: "ak/p"}); err != nil {
		t.Error(err)
	}
	if l, err := CheckLanded(t.Context(), wt, "origin", "main", "ak/p", DeliverPR, &fakeForge{origin: f.origin}); err != nil || !l.Landed {
		t.Errorf("landed %+v %v", l, err)
	}
	if _, err := ResetTo(wt, head); err != nil {
		t.Error(err)
	}
	if b, _ := os.ReadFile(ran); len(b) > 0 {
		t.Errorf("planted config ran: %s", strings.Fields(string(b)))
	}
}
