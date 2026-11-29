package gitenv

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

// The list is a union: what git reports is added, and the known names stay
// even when git reports fewer.
func TestLoadUnion(t *testing.T) {
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\n"+
		"[ \"$2\" = --local-env-vars ] && { echo GIT_DIR; echo GIT_INTERNAL_SUPER_PREFIX; exit; }\n"+
		"exec "+real+" \"$@\"\n"), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	got := load()
	for _, v := range append(slices.Clone(known), "GIT_INTERNAL_SUPER_PREFIX") {
		if !slices.Contains(got, v) {
			t.Errorf("%s missing from %v", v, got)
		}
	}
	if len(got) != len(known)+1 {
		t.Errorf("duplicates in %v", got)
	}

	t.Setenv("PATH", t.TempDir())
	if got := load(); !slices.Equal(got, known) {
		t.Errorf("without git: %v", got)
	}
}
