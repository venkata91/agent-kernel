package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/captain"
)

func TestDefaultHarnessSetup(t *testing.T) {
	t.Setenv("AK_HARNESS", "copilot")
	t.Setenv("AK_COPILOT", filepath.Join(t.TempDir(), "missing-copilot"))
	s := newSetup(t.TempDir(), "tmux", "/bin/true")
	if s.Harness.Name() != "copilot" {
		t.Fatalf("setup checked %s instead of copilot", s.Harness.Name())
	}
	found := false
	for _, c := range s.Run(false) {
		if c.Name == "copilot" {
			found = c.Status == captain.Fail && strings.Contains(c.Fix, "AK_COPILOT")
		}
	}
	if !found {
		t.Fatal("missing default binary did not fail clearly")
	}
}

func TestSuperviseDefaultHarnessBinary(t *testing.T) {
	t.Setenv("AK_HARNESS", "copilot")
	t.Setenv("AK_COPILOT", filepath.Join(t.TempDir(), "missing-copilot"))
	t.Setenv("PATH", t.TempDir()) // neither Claude nor Copilot is installed
	t.Setenv("AK_CLAUDE", "")
	t.Setenv("AK_AGY", "")
	t.Setenv("AK_HC_ENV", "")
	if err := supervise(nil); err == nil || !strings.Contains(err.Error(), "copilot binary") {
		t.Fatalf("default copilot failure: %v", err)
	}
	t.Setenv("AK_HARNESS", "agy")
	if err := supervise([]string{"-harness", "copilot"}); err == nil || !strings.Contains(err.Error(), "copilot binary") {
		t.Fatalf("-harness did not override AK_HARNESS: %v", err)
	}
}
