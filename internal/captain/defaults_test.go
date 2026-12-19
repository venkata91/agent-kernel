package captain

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/supervisor"
)

func TestRepoChecksValidatesSavedReviewHarness(t *testing.T) {
	c, s, _, _, repo := repoKit(t)
	c.ok("repo_checks", map[string]any{"repo": repo, "review_harness": "agy"}, "review harness: agy")
	for _, field := range []string{"review_model", "review_reasoning_effort"} {
		out, isErr := c.call("repo_checks", map[string]any{"repo": repo, field: "unsupported"})
		if !isErr || !strings.Contains(out, "can't pick") {
			t.Errorf("%s accepted with saved agy review harness: %s", field, out)
		}
	}
	rc, err := devlane.LoadRepoConfig(s.DB, repo)
	if err != nil || rc.ReviewHarness != "agy" || rc.ReviewModel != "" || rc.ReviewReasoningEffort != "" {
		t.Fatalf("refused change altered settings: %+v %v", rc, err)
	}
}

func TestRepoChecksValidatesSavedReviewerSettings(t *testing.T) {
	for _, field := range []string{"review_model", "review_reasoning_effort"} {
		t.Run(field, func(t *testing.T) {
			c, s, _, _, repo := repoKit(t)
			c.ok("repo_checks", map[string]any{"repo": repo, field: "saved"}, "saved.")
			before, err := devlane.LoadRepoConfig(s.DB, repo)
			if err != nil {
				t.Fatal(err)
			}
			out, isErr := c.call("repo_checks", map[string]any{"repo": repo, "review_harness": "agy"})
			if !isErr || !strings.Contains(out, "can't pick") {
				t.Fatalf("agy accepted with saved %s: %s", field, out)
			}
			after, err := devlane.LoadRepoConfig(s.DB, repo)
			if err != nil || after.ReviewHarness != before.ReviewHarness || after.ReviewModel != before.ReviewModel ||
				after.ReviewReasoningEffort != before.ReviewReasoningEffort {
				t.Fatalf("refused change altered settings: %+v %v", after, err)
			}
		})
	}
}

func TestInvalidRepoReviewerDoesNotRegister(t *testing.T) {
	c, s, _, _, repo := repoKit(t)
	for _, field := range []string{"review_model", "review_reasoning_effort"} {
		out, isErr := c.call("repo_checks", map[string]any{"repo": repo, "review_harness": "agy", field: "unsupported"})
		if !isErr || !strings.Contains(out, "can't pick") {
			t.Fatalf("invalid reviewer accepted: %s", out)
		}
		if _, err := store.RepoAt(s.DB, repo); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("refused reviewer registered a repo: %v", err)
		}
	}
}

func TestRepoDefaultsMCPClearAndOmit(t *testing.T) {
	c, s, _, _, repo := repoKit(t)
	c.ok("add_repo", map[string]any{"path": repo, "harness": "copilot", "model": "worker", "reasoning_effort": "high"})
	c.ok("repo_checks", map[string]any{"repo": repo, "review_harness": "claude-code", "review_model": "reviewer",
		"review_reasoning_effort": "max"})
	want, err := devlane.LoadRepoConfig(s.DB, repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		tool, field string
		clear       func(*devlane.RepoConfig)
	}{
		{"add_repo", "harness", func(c *devlane.RepoConfig) { c.Harness = "" }},
		{"add_repo", "model", func(c *devlane.RepoConfig) { c.Model = "" }},
		{"add_repo", "reasoning_effort", func(c *devlane.RepoConfig) { c.ReasoningEffort = "" }},
		{"repo_checks", "review_harness", func(c *devlane.RepoConfig) { c.ReviewHarness = "" }},
		{"repo_checks", "review_model", func(c *devlane.RepoConfig) { c.ReviewModel = "" }},
		{"repo_checks", "review_reasoning_effort", func(c *devlane.RepoConfig) { c.ReviewReasoningEffort = "" }},
	} {
		for _, clear := range []bool{false, true} {
			args := map[string]any{"repo": repo}
			if tt.tool == "add_repo" {
				args = map[string]any{"path": repo}
			}
			if clear {
				args[tt.field] = ""
				tt.clear(&want)
			}
			c.ok(tt.tool, args)
			got, err := devlane.LoadRepoConfig(s.DB, repo)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("%s, clear %v: got %+v, want %+v (%v)", tt.field, clear, got, want, err)
			}
		}
	}
}

func TestRepoDefaultsClearWhenSwitchingToAgy(t *testing.T) {
	for _, role := range []string{"worker", "reviewer"} {
		t.Run(role, func(t *testing.T) {
			c, _, _, _, repo := repoKit(t)
			tool, path, harness, model, effort := "add_repo", "path", "harness", "model", "reasoning_effort"
			if role == "reviewer" {
				tool, path, harness, model, effort = "repo_checks", "repo", "review_harness", "review_model", "review_reasoning_effort"
			}
			c.ok(tool, map[string]any{path: repo, harness: "copilot", model: "saved", effort: "high"})
			if out, isErr := c.call(tool, map[string]any{path: repo, harness: "agy"}); !isErr || !strings.Contains(out, "can't pick") {
				t.Fatalf("agy accepted saved model and effort: %s", out)
			}
			c.ok(tool, map[string]any{path: repo, harness: "agy", model: "", effort: ""},
				"harness: agy, model: harness default, reasoning effort: harness default")
		})
	}
}

func TestLaneChecksMCPClearsReviewerOverrides(t *testing.T) {
	c, s, _, _, repo := repoKit(t)
	if err := store.InsertLane(s.DB, &store.Lane{ID: "lclear", Repo: repo, Pack: "dev", State: "queued"}); err != nil {
		t.Fatal(err)
	}
	c.ok("set_lane_checks", map[string]any{"lane": "lclear", "review_harness": "", "review_model": "",
		"review_reasoning_effort": ""}, "queued")
	events, err := store.ListEvents(s.DB, "pending", "lclear", 1)
	if err != nil || len(events) != 1 {
		t.Fatalf("clear events %+v %v", events, err)
	}
	var fields map[string]any
	if err := json.Unmarshal(events[0].Payload, &fields); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"review_harness_set", "review_model_set", "review_reasoning_effort_set"} {
		if fields[k] != true {
			t.Errorf("%s lost explicit empty value: %s", k, events[0].Payload)
		}
	}
}

func TestHarnessModelMCPFields(t *testing.T) {
	c, s, _, _, repo := repoKit(t)
	c.ok("add_repo", map[string]any{"path": repo, "harness": "copilot", "model": "mai-experimental-internal", "reasoning_effort": "high"},
		"harness: copilot, model: mai-experimental-internal, reasoning effort: high")
	c.ok("repo_checks", map[string]any{"repo": repo, "review": "on", "review_harness": "claude-code", "review_model": "reviewer",
		"review_reasoning_effort": "max"}, "review harness: claude-code, model: reviewer, reasoning effort: max")
	rc, err := devlane.LoadRepoConfig(s.DB, repo)
	if err != nil || rc.Harness != "copilot" || rc.Model != "mai-experimental-internal" ||
		rc.ReviewHarness != "claude-code" || rc.ReviewModel != "reviewer" ||
		rc.ReasoningEffort != "high" || rc.ReviewReasoningEffort != "max" {
		t.Fatalf("repo settings %+v %v", rc, err)
	}

	c.ok("submit_task", map[string]any{"repo": repo, "task": "task", "model": "lane-model",
		"reasoning_effort": "low", "review_harness": "copilot", "review_model": "another-model", "review_reasoning_effort": "medium"}, "queued")
	events, err := store.ListEvents(s.DB, "", "", 10)
	if err != nil || len(events) != 1 {
		t.Fatalf("events %+v %v", events, err)
	}
	var cmd supervisor.Command
	if err := json.Unmarshal(events[0].Payload, &cmd); err != nil {
		t.Fatal(err)
	}
	if cmd.Harness != "copilot" || cmd.Model != "lane-model" || cmd.ReviewHarness != "copilot" || cmd.ReviewModel != "another-model" ||
		cmd.ReasoningEffort != "low" || cmd.ReviewReasoningEffort != "medium" {
		t.Fatalf("submit fields lost: %+v", cmd)
	}
	if err := store.InsertLane(s.DB, &store.Lane{ID: "ltest", Repo: repo, Pack: "dev", State: "queued",
		Harness: "copilot", Model: "mai-experimental-internal", ReasoningEffort: "high"}); err != nil {
		t.Fatal(err)
	}
	c.ok("show_lane", map[string]any{"lane": "ltest"}, "harness: copilot, model: mai-experimental-internal, reasoning effort: high")
	c.ok("list_lanes", nil, "harness: copilot, model: mai-experimental-internal, reasoning effort: high")
	c.ok("set_lane_checks", map[string]any{"lane": "ltest", "review_harness": "copilot", "review_model": "new-reviewer",
		"review_reasoning_effort": "xhigh"}, "queued")
	events, err = store.ListEvents(s.DB, "", "ltest", 10)
	if err != nil || len(events) != 1 {
		t.Fatalf("set checks events %+v %v", events, err)
	}
	if err := json.Unmarshal(events[0].Payload, &cmd); err != nil {
		t.Fatal(err)
	}
	if cmd.ReviewHarness != "copilot" || cmd.ReviewModel != "new-reviewer" || cmd.ReviewReasoningEffort != "xhigh" {
		t.Fatalf("set_lane_checks lost reviewer fields: %+v", cmd)
	}
}

func TestRepoHarnessPreflight(t *testing.T) {
	c, s, home, _, repo := repoKit(t)
	c.ok("add_repo", map[string]any{"path": repo, "harness": "copilot"}, "harness: copilot")
	h := &skillsHarness{harness: harness{ver: "2.1.332", login: loggedIn}, skills: noLogin}
	c = connect(t, &Service{S: s, Home: home, Setup: &Setup{Home: home, Harness: h, Pinned: func() bool { return true }},
		Ensure: func() (int, error) { return 0, nil }})
	out, isErr := c.call("submit_task", map[string]any{"repo": repo, "task": "task"})
	if isErr || h.skillsCalls != 0 {
		t.Fatalf("repo's Copilot lane checked the Claude skills login: %s (%d calls)", out, h.skillsCalls)
	}
}
