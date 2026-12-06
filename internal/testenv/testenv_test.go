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
		"GIT_CONFIG_PARAMETERS": "'user.name'='injected'",
		"GIT_AUTHOR_NAME":       "kept", "GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1",
	} {
		t.Setenv(k, v)
	}
	ScrubGit()
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch {
		case k == "GIT_DIR", k == "GIT_WORK_TREE", k == "GIT_INDEX_FILE",
			k == "GIT_CONFIG_COUNT", k == "GIT_CONFIG_PARAMETERS",
			strings.HasPrefix(k, "GIT_CONFIG_KEY_"), strings.HasPrefix(k, "GIT_CONFIG_VALUE_"):
			t.Errorf("%s still set", kv)
		}
	}
	for k, v := range map[string]string{"GIT_AUTHOR_NAME": "kept", "GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1"} {
		if os.Getenv(k) != v {
			t.Errorf("%s was changed; only repo and injected config vars should go", k)
		}
	}
	if _, err := exec.LookPath("git"); err != nil {
		return
	}
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	out, _ := exec.Command("git", "-C", dir, "config", "--local", "--get", "core.hooksPath").Output()
	if s := strings.TrimSpace(string(out)); s != "" {
		t.Errorf("core.hooksPath = %q after scrub", s)
	}
}
