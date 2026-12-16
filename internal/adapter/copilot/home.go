package copilot

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/venkata91/agent-kernel/internal/adapter/term"
)

// WorkerHome is the COPILOT_HOME of a run that loads a skills pack. It is
// shared by those runs, so a resume finds its session, and holds no skill,
// plugin or MCP server of the user's.
func WorkerHome(akHome string) string { return filepath.Join(akHome, "worker-home", "copilot") }

// loginKeys are the config.json keys that hold a stored login. Copilot
// 1.0.126-4 signs in with these three alone, and keeps a keychain login's
// token outside the file.
var loginKeys = []string{"authTokens", "loggedInUsers", "lastLoggedInUser"}

// settingKeys are the user's settings a pinned worker keeps: how it picks
// its model and reaches the network. Plugins, marketplaces, hooks, MCP
// servers and skill dirs stay out.
var settingKeys = []string{"model", "modelProviderId", "effortLevel", "contextTier", "experimental", "proxyUrl",
	"proxyKerberosServicePrincipal", "allowedUrls", "deniedUrls", "includeCoAuthoredBy", "storeTokenPlaintext"}

// builtinSkills are the skills Copilot 1.0.126-4 ships. No setting turns
// built-in skills off as a group, so they are named.
var builtinSkills = []string{"customize-cloud-agent", "github-pr-media", "pr-stack"}

// ignoredSkills are the skill dirs a worker doesn't read: the worktree's and
// the user's personal ones, which a separate COPILOT_HOME already hides.
var ignoredSkills = []string{".github/skills", ".agents/skills", ".claude/skills", "~/.agents/skills"}

// seedHome copies the user's login and settingKeys from the supervisor's
// COPILOT_HOME into dir. Keys the worker's copilot wrote to config.json stay.
func (a *Adapter) seedHome(dir string) error {
	user, login, set, err := a.userSeed()
	if err != nil {
		return err
	}
	if same, err := term.SameDir(user, dir); err != nil {
		return err
	} else if same {
		return fmt.Errorf("COPILOT_HOME %s and the kernel's worker home %s are the same dir: "+
			"set COPILOT_HOME to your own Copilot home", user, dir)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	cfg, err := readConfig(filepath.Join(dir, "config.json"))
	if err != nil {
		return err
	}
	for _, k := range loginKeys {
		if v, ok := login[k]; ok {
			cfg[k] = v
		} else {
			delete(cfg, k)
		}
	}
	if err := writeJSON(filepath.Join(dir, "config.json"), cfg); err != nil {
		return err
	}
	return writeJSON(filepath.Join(dir, "settings.json"), set)
}

// userSeed reads what seedHome copies from the supervisor's COPILOT_HOME
// (user): its loginKeys, and the settings.json a seeded home gets.
func (a *Adapter) userSeed() (user string, login, set map[string]any, err error) {
	p, err := a.Profile(os.Environ())
	if err != nil {
		return "", nil, nil, err
	}
	user = p.ConfigPaths[0]
	src, err := readConfig(filepath.Join(user, "config.json"))
	if err != nil {
		return "", nil, nil, err
	}
	login = map[string]any{}
	for _, k := range loginKeys {
		if v, ok := src[k]; ok {
			login[k] = v
		}
	}
	userSet, err := readConfig(filepath.Join(user, "settings.json"))
	if err != nil {
		return "", nil, nil, err
	}
	set = map[string]any{"disabledSkills": builtinSkills, "ignoredSkillsLocations": ignoredSkills}
	for _, k := range settingKeys {
		if v, ok := userSet[k]; ok {
			set[k] = v
		}
	}
	return user, login, set, nil
}

// readConfig reads a Copilot JSON file, which may open with // comment lines.
// A missing file is empty.
func readConfig(path string) (map[string]any, error) {
	m := map[string]any{}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return m, nil
	} else if err != nil {
		return nil, err
	}
	if b = stripComments(b); len(bytes.TrimSpace(b)) == 0 {
		return m, nil
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return m, nil
}

// stripComments drops whole lines that start with //.
func stripComments(b []byte) []byte {
	var out [][]byte
	for _, line := range bytes.Split(b, []byte("\n")) {
		if !bytes.HasPrefix(bytes.TrimSpace(line), []byte("//")) {
			out = append(out, line)
		}
	}
	return bytes.Join(out, []byte("\n"))
}

// writeJSON replaces path whole, owner-only: config.json holds tokens.
func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".ak-tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
