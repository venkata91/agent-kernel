package claude

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/adapter/term"
)

// Claude Code shows an interactive trust dialog for a directory it has not
// seen, and --dangerously-skip-permissions does not skip it in interactive
// mode. The dialog defaults to "exit", so a kernel cannot answer it; trust
// must be on record before launch.
//
// Trust registers only the worktree's own entry (Claude Code's trust check
// walks up from the working directory to it) and never sets the external
// CLAUDE.md import approval, which stays the user's decision.

// ConfigEnv moves Claude Code's config dir and .claude.json.
const ConfigEnv = "CLAUDE_CONFIG_DIR"

// Profile is ~/.claude and ~/.claude.json, or $CLAUDE_CONFIG_DIR, which
// holds both, with .claude.json the trust store.
func (a *Adapter) Profile(env []string) (adapter.Profile, error) {
	p := adapter.Profile{ConfigEnv: ConfigEnv, LoginVars: a.patterns()}
	if dir := adapter.Getenv(env, ConfigEnv); dir != "" {
		if !filepath.IsAbs(dir) {
			return p, fmt.Errorf("%s %q is relative, so the store Claude Code reads is ambiguous", ConfigEnv, dir)
		}
		p.ConfigPaths, p.TrustStore = []string{dir}, filepath.Join(dir, ".claude.json")
		return p, nil
	}
	home := adapter.Getenv(env, "HOME")
	if home == "" {
		return p, fmt.Errorf("neither %s nor HOME is set", ConfigEnv)
	}
	p.TrustStore = filepath.Join(home, ".claude.json")
	p.ConfigPaths = []string{filepath.Join(home, ".claude"), p.TrustStore}
	return p, nil
}

// Trust records hasTrustDialogAccepted for worktree in store, a Profile's
// TrustStore. worktree must be the top of a linked git worktree. Anything
// else (a primary checkout, a subdirectory, a plain directory) is refused, so
// the kernel only ever trusts the directories it created.
func Trust(store, worktree string) error {
	key, err := term.LinkedWorktree(worktree)
	if err != nil {
		return err
	}
	return record(store, key)
}

// TrustRun records trust for a run that holds no worktree, a judge's: its
// cwd must be the work dir the kernel made in its run dir under AK_HOME/runs.
func TrustRun(store string, s adapter.LaunchSpec) error {
	key, err := term.RunWorkDir(s.AKHome, s.RunDir, s.Worktree)
	if err != nil {
		return err
	}
	return record(store, key)
}

func record(store, key string) error {
	// Claude Code may rewrite the store at any moment; EditStore writes only
	// over what it read and confirms the flag survived.
	err := term.EditStore(store, func(orig []byte) ([]byte, error) {
		root, err := term.DecodeObject(orig)
		if err != nil {
			return nil, err
		}
		projects := term.Object{}
		if raw, ok := root.Get("projects"); ok {
			if projects, err = term.DecodeObject(raw); err != nil {
				return nil, fmt.Errorf("projects: %w", err)
			}
		}
		entry := term.Object{}
		if raw, ok := projects.Get(key); ok {
			if e, err := term.DecodeObject(raw); err == nil {
				entry = e
			}
		}
		entry = entry.Set("hasTrustDialogAccepted", json.RawMessage("true"))
		projects = projects.Set(key, entry.Encode())
		return term.Indent(root.Set("projects", projects.Encode()), orig)
	}, func(store string) bool { return trusted(store, key) })
	if err != nil {
		return fmt.Errorf("trust for %s not recorded: %w", key, err)
	}
	return nil
}

func trusted(store, key string) bool {
	data, err := os.ReadFile(store)
	if err != nil {
		return false
	}
	var v struct {
		Projects map[string]struct {
			HasTrustDialogAccepted bool `json:"hasTrustDialogAccepted"`
		} `json:"projects"`
	}
	return json.Unmarshal(data, &v) == nil && v.Projects[key].HasTrustDialogAccepted
}
