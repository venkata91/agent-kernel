package claude

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/session"
	"github.com/venkata91/agent-kernel/internal/testenv"
)

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return m
}

// A pinned run gets a config dir of its own under AK_HOME, which keeps the
// user's skills, plugins and settings out of the worker.
func TestSkillsLaunch(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	_, wt := scratch(t)
	user := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", user)
	t.Setenv("ANTHROPIC_API_KEY", "sk-key")
	os.WriteFile(filepath.Join(user, ".claude.json"), []byte(`{"hasCompletedOnboarding": true,
  "lastOnboardingVersion": "2.1.348", "customApiKeyResponses": {"approved": ["sk-key"]},
  "oauthAccount": {"emailAddress": "ann@x"}, "mcpServers": {"slack": {}}, "projects": {"/home/ann": {}}}`), 0o600)
	os.WriteFile(filepath.Join(user, "settings.json"), []byte(`{"model": "opus", "enabledPlugins": {"slack@m": true},
  "hooks": {"Stop": []}, "env": {"FOO": "1"}}`), 0o600)
	bin := filepath.Join(t.TempDir(), "claude")
	os.WriteFile(bin, []byte(fakeClaude), 0o755)
	tm := session.Tmux{Socket: fmt.Sprintf("ak-claude-skills-%d", os.Getpid())}
	testenv.CleanupTmux(t, tm.Socket)
	a := &Adapter{Backend: tm, Bin: bin}
	if !a.Caps().LoadSkills {
		t.Fatal("no LoadSkills")
	}
	akHome, runDir := t.TempDir(), filepath.Join(t.TempDir(), "run")
	home := WorkerHome(akHome)
	os.MkdirAll(home, 0o700)
	// What the worker's Claude Code wrote there stays.
	os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"numStartups": 3}`), 0o600)
	spec := adapter.LaunchSpec{LaneID: "l1", Incarnation: 1, Token: fmt.Sprintf("tok'%d-%s", os.Getpid(), t.Name()), Worktree: wt, RunDir: runDir,
		SessionName: "ak-l1-1", Prompt: "Do it.", HarnessSessionID: "sid-1", AKBin: "/x/ak", AKHome: akHome,
		Skills: "/pack/plugins/factory-worker"}
	if err := a.Prepare(spec); err != nil {
		t.Fatal(err)
	}
	cfg := readJSON(t, filepath.Join(home, ".claude.json"))
	if cfg["hasCompletedOnboarding"] != true || cfg["lastOnboardingVersion"] != "2.1.348" || cfg["numStartups"] != 3.0 ||
		cfg["customApiKeyResponses"] == nil || cfg["oauthAccount"] != nil || cfg["mcpServers"] != nil {
		t.Fatalf(".claude.json %v", cfg)
	}
	if !trusted(filepath.Join(home, ".claude.json"), wt) || trusted(filepath.Join(user, ".claude.json"), wt) {
		t.Fatal("trust isn't in the worker home alone")
	}
	set := readJSON(t, filepath.Join(home, "settings.json"))
	if set["model"] != "opus" || set["disableBundledSkills"] != true || set["skipDangerousModePermissionPrompt"] != true ||
		set["hooks"] != nil || set["env"] != nil {
		t.Fatalf("settings.json %v", set)
	}
	if p, _ := set["enabledPlugins"].(map[string]any); len(p) != 1 || p["cc-plugin-plugin-authoring@builtin"] != false {
		t.Fatalf("plugins %v", set["enabledPlugins"])
	}

	h, err := a.Launch(spec)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Exit(h, 3*time.Second)
	for i := 0; i < 100; i++ {
		if b, _ := os.ReadFile(filepath.Join(runDir, "login")); len(b) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	args, _ := os.ReadFile(filepath.Join(runDir, "args"))
	want := strings.Join([]string{"--setting-sources", "user", "--plugin-dir", spec.Skills,
		"--mcp-config", filepath.Join(runDir, "mcp.json"), "--strict-mcp-config", "--session-id", "sid-1",
		"--dangerously-skip-permissions", "--settings", filepath.Join(runDir, "settings.json"), spec.Prompt}, "\n") + "\n"
	if string(args) != want {
		t.Fatalf("args:\n%s\nwant:\n%s", args, want)
	}
	if got, _ := os.ReadFile(filepath.Join(runDir, "config")); string(got) != home+"\n" {
		t.Fatalf("CLAUDE_CONFIG_DIR %q", got)
	}
	if login, _ := os.ReadFile(filepath.Join(runDir, "login")); !strings.HasPrefix(string(login), "key=sk-key ") {
		t.Fatalf("login env %q", login)
	}

	// A run without a pin is as before.
	plain := spec
	plain.Skills, plain.RunDir = "", filepath.Join(t.TempDir(), "run")
	if err := a.Prepare(plain); err != nil {
		t.Fatal(err)
	}
	if s, _ := os.ReadFile(filepath.Join(plain.RunDir, "launch.sh")); strings.Contains(string(s), "export CLAUDE_CONFIG_DIR") ||
		strings.Contains(string(s), "--plugin-dir") || strings.Contains(string(s), "--setting-sources") {
		t.Fatalf("an unpinned launch changed:\n%s", s)
	}
	if !trusted(filepath.Join(user, ".claude.json"), wt) {
		t.Fatal("an unpinned run isn't trusted in the user's store")
	}
}

// Only a login a fresh config dir can see reaches a pinned worker: one held
// in variables. A stored /login lives in the user's own config dir.
func TestCheckSkillsLogin(t *testing.T) {
	user := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", user)
	os.WriteFile(filepath.Join(user, ".credentials.json"), []byte(`{}`), 0o600)
	bin := filepath.Join(t.TempDir(), "claude")
	os.WriteFile(bin, []byte(`#!/bin/sh
[ "$1 $2 $3" = "auth status --json" ] || exit 9
if [ -f "$CLAUDE_CONFIG_DIR/.credentials.json" ] || [ -n "$ANTHROPIC_AUTH_TOKEN" ]; then
  echo '{"loggedIn": true, "authMethod": "claude.ai"}'; exit 0
fi
echo '{"loggedIn": false, "authMethod": "none"}'; exit 1
`), 0o755)
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	os.Unsetenv("ANTHROPIC_AUTH_TOKEN")
	a := &Adapter{Bin: bin}
	if l := a.CheckLogin(); l.State != adapter.LoginOK {
		t.Fatalf("user login %+v", l)
	}
	l := a.CheckSkillsLogin()
	if l.State != adapter.LoginMissing || !strings.Contains(l.Detail, "skills pack") ||
		!strings.Contains(l.Detail, "claude setup-token") || !strings.Contains(l.Detail, "ak skills unpin") {
		t.Fatalf("skills login %+v", l)
	}
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "tok")
	if l := a.CheckSkillsLogin(); l.State != adapter.LoginOK {
		t.Fatalf("variable login %+v", l)
	}
}

// A worker home that is the user's config dir by another path, through a
// symlink to it or in a parent, is refused, and the user's files stay as
// they were.
func TestSkillsHomeAliasRefused(t *testing.T) {
	for _, c := range []string{"link to the worker home", "link in a parent"} {
		t.Run(c, func(t *testing.T) {
			_, wt := scratch(t)
			akHome := t.TempDir()
			home := WorkerHome(akHome)
			os.MkdirAll(home, 0o700)
			user := filepath.Join(t.TempDir(), "claude")
			if c == "link to the worker home" {
				os.Symlink(home, user)
			} else {
				user = home
				link := filepath.Join(t.TempDir(), "ak")
				os.Symlink(akHome, link)
				akHome = link
			}
			settings := []byte(`{"model": "opus", "hooks": {"Stop": []}}`)
			os.WriteFile(filepath.Join(user, "settings.json"), settings, 0o600)
			t.Setenv("CLAUDE_CONFIG_DIR", user)
			t.Setenv("ANTHROPIC_API_KEY", "sk-key")
			a := &Adapter{Bin: "/bin/true"}
			spec := adapter.LaunchSpec{LaneID: "l1", Incarnation: 1, Token: "tok", Worktree: wt,
				RunDir: filepath.Join(t.TempDir(), "run"), SessionName: "ak-l1-1", Prompt: "Do it.",
				HarnessSessionID: "sid-1", AKBin: "/x/ak", AKHome: akHome, Skills: "/pack/plugins/factory-worker"}
			if err := a.Prepare(spec); err == nil || !strings.Contains(err.Error(), "your own Claude Code config dir") {
				t.Fatalf("prepared: %v", err)
			}
			if b, _ := os.ReadFile(filepath.Join(user, "settings.json")); string(b) != string(settings) {
				t.Fatalf("settings.json changed: %s", b)
			}
		})
	}
}
