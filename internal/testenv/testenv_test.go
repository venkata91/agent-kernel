package testenv

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestScrubGit(t *testing.T) {
	for k, v := range map[string]string{
		"GIT_DIR": "/nonexistent", "GIT_WORK_TREE": "/nonexistent", "GIT_INDEX_FILE": "/nonexistent",
		"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "core.hooksPath", "GIT_CONFIG_VALUE_0": "/nonexistent",
		"GIT_CONFIG_PARAMETERS": "'user.name'='injected'", "GIT_AUTHOR_NAME": "kept",
	} {
		t.Setenv(k, v)
	}
	ScrubGit()
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if k == "GIT_DIR" || k == "GIT_WORK_TREE" || k == "GIT_INDEX_FILE" || strings.HasPrefix(k, "GIT_CONFIG_") {
			t.Errorf("%s still set", kv)
		}
	}
	if os.Getenv("GIT_AUTHOR_NAME") != "kept" {
		t.Error("GIT_AUTHOR_NAME was unset; only repo and config vars should go")
	}
	if _, err := exec.LookPath("git"); err != nil {
		return
	}
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	out, _ := exec.Command("git", "-C", dir, "config", "--get", "core.hooksPath").Output()
	if s := strings.TrimSpace(string(out)); s != "" {
		t.Errorf("core.hooksPath = %q after scrub", s)
	}
}
