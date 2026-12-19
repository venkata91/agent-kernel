package copilot

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter/term"
)

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(stripComments(b), &m); err != nil {
		t.Fatalf("%s: %v\n%s", path, err, b)
	}
	return m
}

// A pinned run gets a Copilot home of its own under AK_HOME, with the user's
// login and a few settings copied in and every other skill turned off.
func TestPrepareSkillsHome(t *testing.T) {
	user := t.TempDir()
	t.Setenv("COPILOT_HOME", user)
	os.WriteFile(filepath.Join(user, "config.json"), []byte(`// User settings belong in settings.json.
// This file is managed automatically.
{
  "authTokens": {"https://github.com:ann": "gho_x"},
  "loggedInUsers": [{"host": "https://github.com", "login": "ann"}],
  "lastLoggedInUser": {"host": "https://github.com", "login": "ann"},
  "copilotTokens": {"k": "v"},
  "trustedFolders": ["/home/ann"]
}
`), 0o600)
	os.WriteFile(filepath.Join(user, "settings.json"), []byte(`{"model": "claude-opus-5.5", "experimental": true,
  "enabledPlugins": {"slack@m": true}, "extraKnownMarketplaces": {"m": {}}, "disabledSkills": ["mine"],
  "skillDirectories": ["/home/ann/skills"], "logLevel": "all"}`), 0o644)

	f := &fakeEnv{a: &Adapter{Bin: "/bin/true"}, akBin: "/x/ak", wt: t.TempDir()}
	spec := f.spec(t, 1)
	spec.AKHome = t.TempDir()
	spec.Skills = "/pack/plugins/factory-worker"
	home := filepath.Join(spec.AKHome, "worker-home", "copilot")
	// What the worker's copilot wrote there earlier stays, but not a stale login.
	os.MkdirAll(home, 0o700)
	os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"firstLaunchAt": "then", "authTokens": {"old": "gho_old"}}`), 0o600)
	if err := f.a.Prepare(spec); err != nil {
		t.Fatal(err)
	}
	cfg := readJSON(t, filepath.Join(home, "config.json"))
	if tok, _ := cfg["authTokens"].(map[string]any); len(tok) != 1 || tok["https://github.com:ann"] != "gho_x" ||
		cfg["loggedInUsers"] == nil || cfg["lastLoggedInUser"] == nil || cfg["firstLaunchAt"] != "then" ||
		cfg["copilotTokens"] != nil || cfg["trustedFolders"] != nil {
		t.Fatalf("config.json %v", cfg)
	}
	if fi, _ := os.Stat(filepath.Join(home, "config.json")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("config.json mode %v", fi.Mode())
	}
	set := readJSON(t, filepath.Join(home, "settings.json"))
	if set["model"] != "claude-opus-5.5" || set["experimental"] != true || set["enabledPlugins"] != nil ||
		set["extraKnownMarketplaces"] != nil || set["skillDirectories"] != nil || set["logLevel"] != nil {
		t.Fatalf("settings.json %v", set)
	}
	var disabled, ignored []string
	for _, v := range set["disabledSkills"].([]any) {
		disabled = append(disabled, v.(string))
	}
	for _, v := range set["ignoredSkillsLocations"].([]any) {
		ignored = append(ignored, v.(string))
	}
	if !slices.Equal(disabled, builtinSkills) || !slices.Contains(ignored, ".github/skills") ||
		!slices.Contains(ignored, "~/.agents/skills") {
		t.Fatalf("disabled %v, ignored %v", disabled, ignored)
	}

	script := read(t, spec.RunDir, "launch.sh")
	pipe := strings.Index(script, ". "+term.Shq(filepath.Join(spec.RunDir, term.EnvPipe)))
	export := strings.Index(script, "export COPILOT_HOME="+term.Shq(home)+"\n")
	if pipe < 0 || export < pipe {
		t.Fatalf("COPILOT_HOME isn't set after the login variables:\n%s", script)
	}
	if !strings.Contains(script, " --plugin-dir '/pack/plugins/factory-worker' --plugin-dir "+term.Shq(filepath.Join(spec.RunDir, "plugin"))+" ") {
		t.Fatalf("no pack plugin:\n%s", script)
	}

	// A run without a pin is as before.
	plain := f.spec(t, 1)
	plain.AKHome = t.TempDir()
	if err := f.a.Prepare(plain); err != nil {
		t.Fatal(err)
	}
	if s := read(t, plain.RunDir, "launch.sh"); strings.Contains(s, "export COPILOT_HOME") || strings.Count(s, "--plugin-dir") != 1 {
		t.Fatalf("an unpinned launch changed:\n%s", s)
	}
	if _, err := os.Stat(filepath.Join(plain.AKHome, "worker-home")); !os.IsNotExist(err) {
		t.Fatalf("an unpinned run made a worker home: %v", err)
	}
}

// A pinned worker starts on the worker home with the user's login variables.
func TestSkillsLaunchWithTmux(t *testing.T) {
	f := newFake(t)
	user := t.TempDir()
	t.Setenv("COPILOT_HOME", user)
	os.WriteFile(filepath.Join(user, "settings.json"), []byte(`{"effortLevel":"low"}`), 0o600)
	t.Setenv("COPILOT_GITHUB_TOKEN", "github_pat_x")
	spec := f.spec(t, 1)
	spec.AKHome = t.TempDir()
	spec.Skills = filepath.Join(t.TempDir(), "plugins", "factory-worker")
	spec.ReasoningEffort = "high"
	if why := f.a.Caps().Refuses(spec); why != "" {
		t.Fatal(why)
	}
	if err := f.a.Prepare(spec); err != nil {
		t.Fatal(err)
	}
	h, err := f.a.Launch(spec)
	if err != nil {
		t.Fatal(err)
	}
	defer f.a.Exit(h, 3*time.Second)
	waitFile(t, spec.RunDir, "hooks", "hook copilot userPromptSubmitted "+spec.Token+"\nhook copilot agentStop "+spec.Token+"\n")
	if got := read(t, spec.RunDir, "home"); got != filepath.Join(spec.AKHome, "worker-home", "copilot")+"\n" {
		t.Fatalf("COPILOT_HOME %q", got)
	}
	if got := read(t, spec.RunDir, "login"); !strings.HasPrefix(got, "token=github_pat_x ") {
		t.Fatalf("login env %q", got)
	}
	if got := read(t, spec.RunDir, "args"); !strings.Contains(got, "--reasoning-effort\nhigh\n") {
		t.Fatalf("explicit effort missing alongside copied effortLevel: %q", got)
	}
	if set := readJSON(t, filepath.Join(WorkerHome(spec.AKHome), "settings.json")); set["effortLevel"] != "low" {
		t.Fatalf("lane effort changed the shared home: %v", set)
	}
}

// A worker home that is the user's Copilot home by another path, through a
// symlink to it or in a parent, is refused, and the user's files stay as
// they were.
func TestSkillsHomeAliasRefused(t *testing.T) {
	for _, c := range []string{"link to the worker home", "link in a parent"} {
		t.Run(c, func(t *testing.T) {
			akHome := t.TempDir()
			home := WorkerHome(akHome)
			os.MkdirAll(home, 0o700)
			user := filepath.Join(t.TempDir(), "copilot")
			if c == "link to the worker home" {
				os.Symlink(home, user)
			} else {
				user = home
				link := filepath.Join(t.TempDir(), "ak")
				os.Symlink(akHome, link)
				akHome = link
			}
			settings := []byte(`{"model": "x", "enabledPlugins": {"slack@m": true}}`)
			os.WriteFile(filepath.Join(user, "settings.json"), settings, 0o644)
			os.WriteFile(filepath.Join(user, "config.json"), []byte(`{"authTokens": {"a": "b"}}`), 0o600)
			t.Setenv("COPILOT_HOME", user)
			f := &fakeEnv{a: &Adapter{Bin: "/bin/true"}, akBin: "/x/ak", wt: t.TempDir()}
			spec := f.spec(t, 1)
			spec.AKHome, spec.Skills = akHome, "/pack/plugins/factory-worker"
			if err := f.a.Prepare(spec); err == nil || !strings.Contains(err.Error(), "your own Copilot home") {
				t.Fatalf("prepared: %v", err)
			}
			if b, _ := os.ReadFile(filepath.Join(user, "settings.json")); string(b) != string(settings) {
				t.Fatalf("settings.json changed: %s", b)
			}
		})
	}
}
