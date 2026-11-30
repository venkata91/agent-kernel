// Package gitenv names the variables that point git at a repository other
// than the one -C names. A git hook or `git rebase -x` that starts ak sets
// them for its own repository.
package gitenv

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
)

// known is `git rev-parse --local-env-vars` from git 2.56. Other versions
// list more (older ones GIT_INTERNAL_SUPER_PREFIX), so RepoVars adds whatever
// the installed git reports.
var known = []string{"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_CONFIG", "GIT_CONFIG_PARAMETERS",
	"GIT_CONFIG_COUNT", "GIT_OBJECT_DIRECTORY", "GIT_DIR", "GIT_WORK_TREE", "GIT_IMPLICIT_WORK_TREE", "GIT_GRAFT_FILE",
	"GIT_INDEX_FILE", "GIT_NO_REPLACE_OBJECTS", "GIT_REPLACE_REF_BASE", "GIT_PREFIX", "GIT_SHALLOW_FILE",
	"GIT_COMMON_DIR"}

// RepoVars is the known list plus the installed git's own.
var RepoVars = sync.OnceValue(load)

func load() []string {
	vars := slices.Clone(known)
	cmd := exec.Command("git", "rev-parse", "--local-env-vars")
	cmd.Env = Without(os.Environ(), known)
	out, err := cmd.Output()
	if err != nil {
		return vars
	}
	for _, v := range strings.Fields(string(out)) {
		if strings.HasPrefix(v, "GIT_") && !slices.Contains(vars, v) {
			vars = append(vars, v)
		}
	}
	return vars
}

// Without returns environ minus the variables named in vars.
func Without(environ, vars []string) []string {
	var out []string
	for _, kv := range environ {
		if k, _, _ := strings.Cut(kv, "="); !slices.Contains(vars, k) {
			out = append(out, kv)
		}
	}
	return out
}

// MergeTreeWriteTree reports whether the installed git has
// `merge-tree --write-tree` (git 2.38), which squash-merge detection needs.
var MergeTreeWriteTree = sync.OnceValue(func() bool { return atLeast(2, 38) })

// NoLazyFetch reports whether the installed git honours GIT_NO_LAZY_FETCH
// (git 2.45).
var NoLazyFetch = sync.OnceValue(func() bool { return atLeast(2, 45) })

// HooksOffByName reports whether hooks defined in config can only be turned
// off one name at a time: git 2.54 runs them, and hook.<event>.enabled came
// in 2.55. An unreadable version counts.
func HooksOffByName() bool {
	major, minor := version()
	return major == 0 || major == 2 && minor == 54
}

func atLeast(wantMajor, wantMinor int) bool {
	major, minor := version()
	return major > wantMajor || major == wantMajor && minor >= wantMinor
}

// version is the installed git's major and minor version, or 0, 0 when
// `git version` can't be read.
var version = sync.OnceValues(func() (int, int) {
	out, err := exec.Command("git", "version").Output()
	if err != nil {
		return 0, 0
	}
	var major, minor int
	if _, err := fmt.Sscanf(string(out), "git version %d.%d", &major, &minor); err != nil {
		return 0, 0
	}
	return major, minor
})
