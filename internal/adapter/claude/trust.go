package claude

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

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

// StorePath is the Claude Code config file holding per-project trust.
func StorePath() (string, error) {
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir != "" && !filepath.IsAbs(dir) {
		return "", fmt.Errorf("CLAUDE_CONFIG_DIR %q is relative, so the store Claude Code reads is ambiguous", dir)
	}
	if dir == "" {
		dir = os.Getenv("HOME")
	}
	if dir == "" {
		return "", errors.New("neither CLAUDE_CONFIG_DIR nor HOME is set")
	}
	return filepath.Join(dir, ".claude.json"), nil
}

// Trust records hasTrustDialogAccepted for worktree, which must be the top of
// a linked git worktree. Anything else (a primary checkout, a subdirectory, a
// plain directory) is refused, so the kernel only ever trusts the directories
// it created.
func Trust(worktree string) error {
	key, err := term.LinkedWorktree(worktree)
	if err != nil {
		return err
	}
	store, err := StorePath()
	if err != nil {
		return err
	}
	// Claude Code may rewrite the store at any moment; EditStore writes only
	// over what it read and confirms the flag survived.
	err = term.EditStore(store, func(orig []byte) ([]byte, error) {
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
