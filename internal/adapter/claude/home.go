package claude

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/adapter/term"
)

// WorkerHome is the CLAUDE_CONFIG_DIR of a run that loads a skills pack. It
// is shared by those runs, so a resume finds its session, and holds no
// skill, plugin, hook, MCP server or CLAUDE.md of the user's.
func WorkerHome(akHome string) string { return filepath.Join(akHome, "worker-home", "claude") }

// onboardKeys are the .claude.json keys an interactive Claude Code 2.1.348 to
// 2.1.351 needs to start without its first-run screens. customApiKeyResponses holds
// the answer to "use this API key?" for an ANTHROPIC_API_KEY.
var onboardKeys = []string{"lastOnboardingVersion", "customApiKeyResponses"}

// workerSettings is the worker home's settings.json. Bundled skills and the
// one built-in plugin with a skill are off, so the pack's skills are the
// only ones the worker sees. The user's model setting is copied in.
func workerSettings(user string) ([]byte, error) {
	set := map[string]any{"skipDangerousModePermissionPrompt": true, "disableBundledSkills": true,
		"enabledPlugins": map[string]bool{"cc-plugin-plugin-authoring@builtin": false}}
	b, err := os.ReadFile(filepath.Join(user, "settings.json"))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	var u struct {
		Model json.RawMessage `json:"model"`
	}
	if len(bytes.TrimSpace(b)) > 0 {
		if err := json.Unmarshal(b, &u); err != nil {
			return nil, fmt.Errorf("%s: %w", filepath.Join(user, "settings.json"), err)
		}
	}
	if len(u.Model) > 0 {
		set["model"] = u.Model
	}
	out, err := json.MarshalIndent(set, "", "  ")
	return append(out, '\n'), err
}

// seedHome readies dir as a worker's config dir: settings.json written
// whole, and the onboarding keys copied from the user's .claude.json into
// dir's, keeping what the worker's Claude Code wrote there.
func (a *Adapter) seedHome(dir string) error {
	p, err := a.Profile(os.Environ())
	if err != nil {
		return err
	}
	if same, err := term.SameDir(p.ConfigPaths[0], dir); err != nil {
		return err
	} else if same {
		return fmt.Errorf("%[1]s %[2]s and the kernel's worker home %[3]s are the same dir: "+
			"set %[1]s to your own Claude Code config dir", ConfigEnv, p.ConfigPaths[0], dir)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	set, err := workerSettings(p.ConfigPaths[0])
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "settings.json.ak-tmp")
	if err := os.WriteFile(tmp, set, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, "settings.json")); err != nil {
		return err
	}
	b, err := os.ReadFile(p.TrustStore)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	user, err := term.DecodeObject(b)
	if err != nil {
		return fmt.Errorf("%s: %w", p.TrustStore, err)
	}
	store := filepath.Join(dir, ".claude.json")
	return term.EditStore(store, func(orig []byte) ([]byte, error) {
		root, err := term.DecodeObject(orig)
		if err != nil {
			return nil, err
		}
		root = root.Set("hasCompletedOnboarding", json.RawMessage("true"))
		for _, k := range onboardKeys {
			if v, ok := user.Get(k); ok {
				root = root.Set(k, v)
			}
		}
		return term.Indent(root, orig)
	}, func(store string) bool {
		b, err := os.ReadFile(store)
		var v struct{ HasCompletedOnboarding bool }
		return err == nil && json.Unmarshal(b, &v) == nil && v.HasCompletedOnboarding
	})
}

// CheckSkillsLogin is CheckLogin for a worker that loads a skills pack, which
// runs in a config dir of its own. A login stored by /login stays in the
// user's config dir or keychain, so only one held in variables reaches it.
func (a *Adapter) CheckSkillsLogin() adapter.Login {
	dir, err := os.MkdirTemp("", "ak-skills-login-")
	if err != nil {
		return adapter.Login{State: adapter.LoginUnknown, Detail: err.Error()}
	}
	defer os.RemoveAll(dir)
	if err := a.seedHome(dir); err != nil {
		return adapter.Login{State: adapter.LoginUnknown, Detail: "skills pack config dir: " + err.Error()}
	}
	l := a.checkLogin(append(a.authEnv(), ConfigEnv+"="+dir))
	if l.State == adapter.LoginMissing {
		l.Detail = "a lane with the skills pack runs Claude Code in a config dir of its own, which a stored /login doesn't reach: " +
			l.Detail + ". Give workers a login in variables (CLAUDE_CODE_OAUTH_TOKEN from `claude setup-token`, say), " +
			"or unpin the pack with `ak skills unpin` so new lanes launch as before"
	}
	return l
}
