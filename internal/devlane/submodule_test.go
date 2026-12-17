package devlane

import (
	"context"
	"os"
	"os/exec"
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
	must(t, sub, "commit", "-q", "--allow-empty", "-m", "unpushed")
	// The gitlink's commit is past origin/main, so a recursing push pushes sub.
	must(t, sub, "update-ref", "refs/remotes/origin/main", "HEAD~1")
	must(t, sub, "config", "branch.main.remote", "origin")
	must(t, sub, "config", "branch.main.merge", "refs/heads/main")
	for _, h := range []string{"pre-push", "post-index-change", "reference-transaction", "post-checkout"} {
		os.MkdirAll(filepath.Join(wt, ".husky", "_"), 0o755)
		os.Rename(script("hook-"+h), filepath.Join(wt, ".husky", "_", h))
	}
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
	os.MkdirAll(filepath.Join(sub, ".git", "info"), 0o755)
	write(t, filepath.Join(sub, ".git", "info", "attributes"), "* filter=evil\n")
	os.MkdirAll(filepath.Join(sub, ".git", "hooks"), 0o755)
	os.Rename(script("post-index-change"), filepath.Join(sub, ".git", "hooks", "post-index-change"))
	write(t, filepath.Join(sub, "f.txt"), "y\n") // a stat change, so status reads the file
	// The worktree shares your checkout's config, which a worker can write too.
	// Husky's relative core.hooksPath there finds hooks the worker committed.
	must(t, wt, "config", "core.fsmonitor", script("fsmonitor-common"))
	must(t, wt, "config", "core.hooksPath", ".husky/_")
	// git 2.54 and later also run hooks defined in config. Older git ignores
	// them. On 2.54 they are turned off by name, and a name can hold "=".
	for _, name := range []string{"planted", "x=y.z"} {
		must(t, wt, "config", "hook."+name+".command", script("config-hook-"+name))
		for _, e := range []string{"pre-push", "post-index-change", "reference-transaction", "post-checkout"} {
			must(t, wt, "config", "--add", "hook."+name+".event", e)
		}
	}
	// The lane's commit reaches origin's main, so the next fetch sees the
	// gitlink change. A fast-forward stands in for a squash merge here:
	// fetchRecurseSubmodules = true recurses on any fetch.
	must(t, f.origin, "update-ref", "refs/heads/main", head)
	// The user's own config can make push recurse into submodules, and can
	// define a hook, whose command could run a script the worker committed.
	global := filepath.Join(f.tmp, "gitconfig")
	write(t, global, "[submodule]\n\trecurse = true\n[hook \"lint\"]\n\tcommand = "+script("user-hook")+
		"\n\tevent = pre-push\n")
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	// A stat change, so status rewrites the index.
	write(t, filepath.Join(wt, ".gitmodules"), "[submodule \"sub\"]\n\tpath = sub\n\turl = ./sub\n"+
		"\tignore = none\n\tfetchRecurseSubmodules = true\n")

	if d, err := Dirty(f.wt(wt)); err != nil || d != "" {
		t.Errorf("dirty %q %v", d, err)
	}
	if _, err := Changes(f.wt(wt), "main"); err != nil {
		t.Error(err)
	}
	if _, _, err := Precheck(t.Context(), &store.Lane{Repo: f.repo, Worktree: wt, BaseBranch: "main", Branch: "ak/p"}); err != nil {
		t.Error(err)
	}
	if l, err := CheckLanded(t.Context(), f.wt(wt), "origin", "main", "ak/p", DeliverPR, &fakeForge{origin: f.origin}); err != nil || !l.Landed {
		t.Errorf("landed %+v %v", l, err)
	}
	// An untracked file makes ResetTo reset and clean.
	write(t, filepath.Join(wt, "stray.txt"), "x\n")
	if _, err := ResetTo(f.wt(wt), head); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(wt, "stray.txt")); !os.IsNotExist(err) {
		t.Errorf("ResetTo kept stray.txt: %v", err)
	}
	// A URL has no remote-tracking refs, so every commit is new to it.
	if err := push(t.Context(), f.wt(wt), f.origin, "ak/url", head, ""); err != nil {
		t.Error(err)
	}

	// A new worktree checks out origin's main, which has the committed hooks.
	if err := CreateWorktree(context.Background(), f.repo, filepath.Join(f.tmp, "wt-q"), "ak/q", "main"); err != nil {
		t.Error(err)
	}

	// A submodule HEAD moved past the recorded gitlink is a commit delivery
	// wouldn't ship, so it is dirty. git reads its refs and runs nothing there.
	moved := strings.TrimSpace(must(t, sub, "commit-tree", "HEAD^{tree}", "-p", "HEAD", "-m", "moved"))
	must(t, sub, "update-ref", "HEAD", moved)
	if d, err := Dirty(f.wt(wt)); err != nil || strings.TrimSpace(d) != "M sub" {
		t.Errorf("dirty after moving sub's HEAD: %q %v", d, err)
	}
	if _, reject, err := Precheck(t.Context(), &store.Lane{Repo: f.repo, Worktree: wt, BaseBranch: "main", Branch: "ak/p"}); err != nil ||
		!strings.Contains(reject.Feedback, "M sub") {
		t.Errorf("precheck after moving sub's HEAD: %+v %v", reject, err)
	}
	if b, _ := os.ReadFile(ran); len(b) > 0 {
		t.Errorf("planted config ran: %s", strings.Fields(string(b)))
	}
}

// On git 2.54 each hook defined in config is turned off by name, from your
// config and the shared one, including a name with "=" in it. A filter's
// overrides go in the same count.
func TestHooksOffByName(t *testing.T) {
	old := hooksOffByName
	hooksOffByName = func() bool { return true }
	t.Cleanup(func() { hooksOffByName = old })
	f := newFixture(t)
	wt := f.worktree(t, "h")
	ran := filepath.Join(f.tmp, "ran")
	hook := filepath.Join(f.tmp, "hook")
	write(t, hook, "#!/bin/sh\necho ran >> '"+ran+"'\n")
	os.Chmod(hook, 0o755)
	for _, name := range []string{"planted", "x=y.z"} {
		must(t, wt, "config", "hook."+name+".command", hook)
		must(t, wt, "config", "hook."+name+".event", "post-index-change")
	}
	global := filepath.Join(f.tmp, "gitconfig")
	write(t, global, "[hook \"Lint\"]\n\tcommand = "+hook+"\n\tevent = post-index-change\n")
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	must(t, wt, "config", "filter.nb.clean", "nbstripout")

	pairs, _ := configOff(t.Context(), wt)
	off := configEnv(pairs)
	for _, want := range []string{"hook.planted.enabled", "hook.x=y.z.enabled", "hook.Lint.enabled", "filter.nb.clean",
		"GIT_CONFIG_COUNT=7"} {
		if !strings.Contains(strings.Join(off, "\n"), want) {
			t.Errorf("%s missing from %q", want, off)
		}
	}
	// Without the event switches, the names alone keep git add from running
	// the hooks.
	add := func(content string, vars ...string) int {
		write(t, filepath.Join(wt, "f.txt"), content)
		cmd := exec.Command("git", "-C", wt, "add", "f.txt")
		cmd.Env = env(vars...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		b, _ := os.ReadFile(ran)
		os.Remove(ran)
		return strings.Count(string(b), "ran")
	}
	if add("x\n") != 3 {
		t.Skip("this git doesn't run hooks defined in config")
	}
	if n := add("y\n", off...); n > 0 {
		t.Errorf("hooks ran %d times", n)
	}
}
