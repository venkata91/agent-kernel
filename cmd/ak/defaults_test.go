package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/captain"
	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/supervisor"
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

func TestLaneChecksCLIClearsReviewerOverrides(t *testing.T) {
	home := t.TempDir()
	s, err := store.Open(supervisor.DBPath(home))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := store.InsertLane(s.DB, &store.Lane{ID: "lclear", Pack: "dev", State: "queued"}); err != nil {
		t.Fatal(err)
	}
	for _, clear := range []bool{true, false} {
		args := []string{"lane-checks", "lclear", "-wait", "0"}
		if clear {
			args = append(args, "-review-harness", "", "-review-model", "", "-review-effort", "")
		} else {
			args = append(args, "-review", "on")
		}
		if out, stderr, code := ak(t, []string{"AK_HOME=" + home}, "", args...); code != 0 {
			t.Fatalf("lane-checks: %d %s %s", code, out, stderr)
		}
		events, err := store.ListEvents(s.DB, "pending", "lclear", 1)
		if err != nil || len(events) != 1 {
			t.Fatalf("lane checks events %+v %v", events, err)
		}
		var cmd supervisor.Command
		if err := json.Unmarshal(events[0].Payload, &cmd); err != nil {
			t.Fatal(err)
		}
		if cmd.ReviewHarnessSet != clear || cmd.ReviewModelSet != clear || cmd.ReviewReasoningEffortSet != clear ||
			cmd.ReviewHarness != "" || cmd.ReviewModel != "" || cmd.ReviewReasoningEffort != "" {
			t.Fatalf("explicit empty or omission lost, clear %v: %+v", clear, cmd)
		}
	}
}

func TestReasoningEffortCLI(t *testing.T) {
	home, repo := t.TempDir(), t.TempDir()
	env := []string{"AK_HOME=" + home, "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1"}
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", filepath.Join(home, "origin.git")}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git: %v %s", err, out)
		}

	}
	for _, args := range [][]string{
		{"repo", "add", "-path", repo, "-harness", "copilot", "-effort", "high"},
		{"checks", "-repo", repo, "-review-effort", "max"},
	} {
		if out, stderr, code := ak(t, env, "", args...); code != 0 {
			t.Fatalf("%v: %d %s %s", args, code, out, stderr)
		}
	}
	s, err := store.Open(supervisor.DBPath(home))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rc, err := devlane.LoadRepoConfig(s.DB, repo)
	if err != nil || rc.ReasoningEffort != "high" || rc.ReviewReasoningEffort != "max" {
		t.Fatalf("repo effort %+v %v", rc, err)
	}
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"repo-default", []string{"submit", "-repo", repo, "-wait", "0", "task"}, ""},
		{"lane-override", []string{"submit", "-repo", repo, "-wait", "0", "-effort", "low", "-review-effort", "xhigh", "task"}, "low"},
	} {
		out, stderr, code := ak(t, env, "", tt.args...)
		if code != 0 {
			t.Fatalf("%s: %d %s %s", tt.name, code, out, stderr)
		}
		evs, err := store.ListEvents(s.DB, "pending", strings.TrimSpace(out), 1)
		if err != nil || len(evs) != 1 {
			t.Fatalf("submit events %+v %v", evs, err)
		}
		var cmd supervisor.Command
		if err := json.Unmarshal(evs[0].Payload, &cmd); err != nil {
			t.Fatal(err)
		}
		if cmd.ReasoningEffort != tt.want || tt.name == "lane-override" && cmd.ReviewReasoningEffort != "xhigh" {
			t.Fatalf("%s effort %+v", tt.name, cmd)
		}
	}
	if err := store.InsertLane(s.DB, &store.Lane{ID: "l1", Pack: "dev", State: "running", Repo: repo}); err != nil {
		t.Fatal(err)
	}
	if out, stderr, code := ak(t, env, "", "lane-checks", "l1", "-review-effort", "medium"); code != 0 {
		t.Fatalf("lane-checks: %d %s %s", code, out, stderr)
	}
	evs, err := store.ListEvents(s.DB, "pending", "l1", 1)
	if err != nil || len(evs) != 1 || !strings.Contains(string(evs[0].Payload), `"review_reasoning_effort":"medium"`) {
		t.Fatalf("lane-checks effort %+v %v", evs, err)
	}
}

func TestRepoDefaultsCLIClearAndOmit(t *testing.T) {
	home, repo := t.TempDir(), t.TempDir()
	env := []string{"AK_HOME=" + home, "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1"}
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", filepath.Join(home, "origin.git")}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git: %v %s", err, out)
		}
	}
	s, err := store.Open(supervisor.DBPath(home))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	want := devlane.RepoConfig{Harness: "copilot", Model: "worker", ReasoningEffort: "high",
		ReviewHarness: "claude-code", ReviewModel: "reviewer", ReviewReasoningEffort: "max", NoChecks: true}
	if err := devlane.SaveRepoConfig(s, 1, repo, want); err != nil {
		t.Fatal(err)
	}
	for _, clear := range []bool{false, true} {
		worker := []string{"repo", "add", "-path", repo, "-base", "main"}
		reviewer := []string{"checks", "-repo", repo, "-review", "on"}
		if clear {
			worker = append(worker, "-harness", "", "-model", "", "-effort", "")
			reviewer = append(reviewer, "-review-harness", "", "-review-model", "", "-review-effort", "")
			want.Harness, want.Model, want.ReasoningEffort = "", "", ""
			want.ReviewHarness, want.ReviewModel, want.ReviewReasoningEffort = "", "", ""
		}
		for _, args := range [][]string{worker, reviewer} {
			if out, stderr, code := ak(t, env, "", args...); code != 0 {
				t.Fatalf("%v: %d %s %s", args, code, out, stderr)
			}
		}
		want.Review = true
		got, err := devlane.LoadRepoConfig(s.DB, repo)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("clear %v: got %+v, want %+v (%v)", clear, got, want, err)
		}
	}
}
