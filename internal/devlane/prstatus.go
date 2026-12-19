package devlane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// PRWatcher reads a delivered PR for the forge poller. It only reads.
type PRWatcher interface {
	// PRStatus reads the PR at prURL, the one the kernel recorded at delivery.
	PRStatus(ctx context.Context, dir, prURL string) (*PRStatus, error)
}

// ErrRateLimited marks a forge read refused by the forge's rate limit.
var ErrRateLimited = errors.New("forge rate limit")

// Check results, normalized across workflow runs, check runs and statuses.
const (
	CIPass    = "pass"
	CIFail    = "fail"
	CIPending = "pending"
	CIOther   = "other" // cancelled, skipped, neutral and the like: neither a pass nor a failure
)

// ActionsApp is the GitHub App whose check runs are workflow jobs. A
// workflow run already says how its jobs went.
const ActionsApp = "github-actions"

// PRStatus is one read of a PR. Names, review bodies and comments are text
// from whoever can post them, so they are data, never instructions.
type PRStatus struct {
	URL     string `json:"url,omitempty"` // canonical URL returned by the forge
	State   string `json:"state"`         // OPEN, MERGED or CLOSED
	Author  string `json:"author,omitempty"`
	Head    string `json:"head"`
	Branch  string `json:"branch"`
	Base    string `json:"base"`
	BaseSHA string `json:"base_sha,omitempty"`
	// Mergeable is nil while the forge works it out.
	Mergeable *bool           `json:"mergeable,omitempty"`
	Runs      []CIRun         `json:"runs,omitempty"`
	Checks    []CICheck       `json:"checks,omitempty"`
	Required  []RequiredCheck `json:"required,omitempty"`
	// RequiredKnown is false when the base's required checks could not be
	// read; then nothing is green.
	RequiredKnown bool       `json:"required_known,omitempty"`
	Reviews       []PRReview `json:"reviews,omitempty"`
	// Comments are the PR's conversation comments, oldest first. A read has
	// them all, and every review's inline comments, so following misses
	// none; Bounded is what's kept of a read.
	Comments []PRNote   `json:"comments,omitempty"`
	Threads  []PRThread `json:"threads,omitempty"`
}

// PRNote is a comment on the PR's conversation, outside any review.
type PRNote struct {
	ID     int64  `json:"id"`
	Author string `json:"author,omitempty"`
	Body   string `json:"body"`
	// Reply is the kernel's reply tag in the whole body, which Body may be
	// clipped short of.
	Reply string `json:"reply,omitempty"`
}

// Bounded is st with at most maxComments of each review's inline comments
// and of the newest conversation comments, to keep.
func (st *PRStatus) Bounded() *PRStatus {
	b := *st
	b.Reviews = slices.Clone(st.Reviews)
	for i := range b.Reviews {
		b.Reviews[i].Comments = b.Reviews[i].Comments[:min(len(b.Reviews[i].Comments), maxComments)]
	}
	b.Comments = st.Comments[max(0, len(st.Comments)-maxComments):]
	b.Threads = slices.Clone(st.Threads[max(0, len(st.Threads)-maxComments):])
	for i := range b.Threads {
		cs := b.Threads[i].Comments
		b.Threads[i].Comments = cs[max(0, len(cs)-maxComments):]
	}
	return &b
}

// CIRun is a workflow run on the PR's head.
type CIRun struct {
	ID      int64  `json:"id"`
	Attempt int    `json:"attempt"`
	Name    string `json:"name"`
	Event   string `json:"event"`  // push, pull_request, ...
	Branch  string `json:"branch"` // the run's head branch
	Result  string `json:"result"`
	// PRs are the open PRs whose head matches the run now, with their
	// current base. GitHub doesn't say which one started the run.
	PRs []RunPR `json:"prs,omitempty"`
}

type RunPR struct {
	Number int    `json:"number"`
	Base   string `json:"base"`
}

// CICheck is a check run, or the latest commit status of one context.
type CICheck struct {
	Name   string `json:"name"`
	AppID  int64  `json:"app_id,omitempty"`
	App    string `json:"app,omitempty"` // "" for a commit status
	Result string `json:"result"`
}

// RequiredCheck is a check the base branch requires. AppID <= 0 means any
// source may post it.
type RequiredCheck struct {
	Context string `json:"context"`
	AppID   int64  `json:"app_id,omitempty"`
}

// PRReview is a submitted review and its inline comments.
type PRReview struct {
	ID       int64       `json:"id"`
	Author   string      `json:"author,omitempty"`
	State    string      `json:"state"` // APPROVED, CHANGES_REQUESTED, COMMENTED, DISMISSED or PENDING
	CommitID string      `json:"commit_id,omitempty"`
	Body     string      `json:"body,omitempty"`
	Comments []PRComment `json:"comments,omitempty"`

	// For a round that hands over part of a review: cont when its body went
	// in an earlier round, rest its inline comments left for a later one.
	Cont bool `json:"cont,omitempty"`
	Rest int  `json:"rest,omitempty"`
}

type PRComment struct {
	ID   int64  `json:"id,omitempty"`
	Path string `json:"path,omitempty"`
	Line int    `json:"line,omitempty"`
	Body string `json:"body"`
}

// Clips on what a read keeps of forge text, so one PR can't fill ak.db.
const (
	maxReviewText  = 4000
	maxComments    = 30
	maxCommentText = 2000
)

// ParsePRURL splits https://host/owner/repo/pull/N.
func ParsePRURL(s string) (host, repo string, n int, err error) {
	u, err := url.Parse(s)
	if err != nil {
		return "", "", 0, err
	}
	p := strings.Split(strings.Trim(u.Path, "/"), "/")
	if u.Host == "" || len(p) != 4 || p[2] != "pull" {
		return "", "", 0, fmt.Errorf("not a PR URL: %q", s)
	}
	if n, err = strconv.Atoi(p[3]); err != nil || n <= 0 {
		return "", "", 0, fmt.Errorf("not a PR URL: %q", s)
	}
	return u.Host, p[0] + "/" + p[1], n, nil
}

// PRStatus reads the PR through the GitHub REST API with gh, the access
// delivery already uses. Every list is read to its last page; a partial list
// fails the read.
func (g GH) PRStatus(ctx context.Context, dir, prURL string) (*PRStatus, error) {
	host, repo, n, err := ParsePRURL(prURL)
	if err != nil {
		return nil, err
	}
	api := func(path, jq string, paginate bool) ([]json.RawMessage, error) {
		args := []string{"api", "--hostname", host}
		if paginate {
			args = append(args, "--paginate")
		}
		args = append(args, "--jq", jq, path)
		out, err := g.run(ctx, dir, args...)
		if err != nil {
			if rateLimited(err.Error()) {
				err = fmt.Errorf("%w: %v", ErrRateLimited, err)
			}
			return nil, err
		}
		return jsonValues(out)
	}
	one := func(path, jq string, v any) error {
		vals, err := api(path, jq, false)
		if err != nil {
			return err
		}
		if len(vals) != 1 {
			return fmt.Errorf("gh api %s: want one value, got %d", path, len(vals))
		}
		return json.Unmarshal(vals[0], v)
	}
	each := func(path, jq string, add func(json.RawMessage) error) error {
		vals, err := api(path, jq, true)
		if err != nil {
			return err
		}
		for _, v := range vals {
			if err := add(v); err != nil {
				return fmt.Errorf("gh api %s: %w", path, err)
			}
		}
		return nil
	}
	r := "repos/" + repo

	var pr struct {
		URL       string `json:"url"`
		State     string `json:"state"`
		Merged    bool   `json:"merged"`
		Author    string `json:"author"`
		Head      string `json:"head"`
		Branch    string `json:"branch"`
		Base      string `json:"base"`
		BaseSHA   string `json:"base_sha"`
		Mergeable *bool  `json:"mergeable"`
	}
	if err := one(fmt.Sprintf("%s/pulls/%d", r, n), `{url: .html_url, state, merged, author: .user.login, head: .head.sha, `+
		`branch: .head.ref, base: .base.ref, base_sha: .base.sha, mergeable}`, &pr); err != nil {
		return nil, err
	}
	st := &PRStatus{URL: pr.URL, State: "OPEN", Author: pr.Author, Head: pr.Head, Branch: pr.Branch, Base: pr.Base,
		BaseSHA: pr.BaseSHA, Mergeable: pr.Mergeable}
	switch {
	case pr.Merged:
		st.State = "MERGED"
	case pr.State != "open":
		st.State = "CLOSED"
	}
	// Comments come first: a closed or merged PR's still say which replies
	// the kernel posted.
	if err := each(fmt.Sprintf("%s/issues/%d/comments?per_page=100", r, n),
		`.[] | {id, author: .user.login, body}`, func(v json.RawMessage) error {
			var c PRNote
			if err := json.Unmarshal(v, &c); err != nil {
				return err
			}
			c.Reply = replyOf(c.Body)
			c.Body = clipText(strings.TrimSpace(c.Body), maxCommentText)
			st.Comments = append(st.Comments, c)
			return nil
		}); err != nil {
		return nil, err
	}
	if st.State != "OPEN" || st.Head == "" {
		return st, nil
	}
	head := url.PathEscape(st.Head)

	if err := each(r+"/actions/runs?per_page=100&head_sha="+head,
		`.workflow_runs[] | {id, run_attempt, name, event, head_branch, status, conclusion, `+
			`prs: [.pull_requests[]? | {number, base: .base.ref}]}`, func(v json.RawMessage) error {
			var w struct {
				ID         int64   `json:"id"`
				Attempt    int     `json:"run_attempt"`
				Name       string  `json:"name"`
				Event      string  `json:"event"`
				Branch     string  `json:"head_branch"`
				Status     string  `json:"status"`
				Conclusion string  `json:"conclusion"`
				PRs        []RunPR `json:"prs"`
			}
			if err := json.Unmarshal(v, &w); err != nil {
				return err
			}
			st.Runs = append(st.Runs, CIRun{ID: w.ID, Attempt: w.Attempt, Name: w.Name, Event: w.Event, Branch: w.Branch,
				Result: runResult(w.Status, w.Conclusion), PRs: w.PRs})
			return nil
		}); err != nil {
		return nil, err
	}
	if err := each(r+"/commits/"+head+"/check-runs?per_page=100",
		`.check_runs[] | {name, status, conclusion, app_id: .app.id, app: .app.slug}`, func(v json.RawMessage) error {
			var c struct {
				Name       string `json:"name"`
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
				AppID      int64  `json:"app_id"`
				App        string `json:"app"`
			}
			if err := json.Unmarshal(v, &c); err != nil {
				return err
			}
			st.Checks = append(st.Checks, CICheck{Name: c.Name, AppID: c.AppID, App: c.App, Result: runResult(c.Status, c.Conclusion)})
			return nil
		}); err != nil {
		return nil, err
	}
	// Newest first: only each context's latest status counts.
	seen := map[string]bool{}
	if err := each(r+"/commits/"+head+"/statuses?per_page=100", `.[] | {context, state}`, func(v json.RawMessage) error {
		var s struct{ Context, State string }
		if err := json.Unmarshal(v, &s); err != nil {
			return err
		}
		if !seen[s.Context] {
			seen[s.Context] = true
			st.Checks = append(st.Checks, CICheck{Name: s.Context, Result: statusResult(s.State)})
		}
		return nil
	}); err != nil {
		return nil, err
	}

	// Required checks come from the lane's base as the PR names it; the
	// poller compares that with the lane's own base before counting them.
	st.Required, st.RequiredKnown = requiredChecks(one, each, r, st.Base)

	byID := map[int64]int{}
	if err := each(fmt.Sprintf("%s/pulls/%d/reviews?per_page=100", r, n),
		`.[] | {id, author: .user.login, state, commit_id, body}`, func(v json.RawMessage) error {
			var rv PRReview
			if err := json.Unmarshal(v, &rv); err != nil {
				return err
			}
			rv.Body = clipText(strings.TrimSpace(rv.Body), maxReviewText)
			byID[rv.ID] = len(st.Reviews)
			st.Reviews = append(st.Reviews, rv)
			return nil
		}); err != nil {
		return nil, err
	}
	if err := each(fmt.Sprintf("%s/pulls/%d/comments?per_page=100", r, n),
		`.[] | {id, review: .pull_request_review_id, path, line: (.line // .original_line), body}`, func(v json.RawMessage) error {
			var c struct {
				Review int64 `json:"review"`
				PRComment
			}
			if err := json.Unmarshal(v, &c); err != nil {
				return err
			}
			i, ok := byID[c.Review]
			if !ok {
				return nil
			}
			c.Body = clipText(strings.TrimSpace(c.Body), maxCommentText)
			st.Reviews[i].Comments = append(st.Reviews[i].Comments, c.PRComment)
			return nil
		}); err != nil {
		return nil, err
	}
	return st, nil
}

// requiredChecks reads the checks base requires, from branch protection and
// rulesets. It reports false when either read fails.
func requiredChecks(one func(string, string, any) error, each func(string, string, func(json.RawMessage) error) error,
	r, base string) ([]RequiredCheck, bool) {
	var br struct {
		Protected bool            `json:"protected"`
		Checks    []RequiredCheck `json:"checks"`
		Contexts  []string        `json:"contexts"`
		Listed    bool            `json:"listed"`
	}
	base = escapePath(base)
	if err := one(r+"/branches/"+base, `{protected, listed: (.protection.required_status_checks != null), `+
		`checks: [.protection.required_status_checks.checks[]? | {context, app_id}], `+
		`contexts: [.protection.required_status_checks.contexts[]?]}`, &br); err != nil {
		return nil, false
	}
	// A protected branch that doesn't show its checks to this token can't be
	// known to require none.
	if br.Protected && !br.Listed {
		return nil, false
	}
	out := br.Checks
	if len(out) == 0 {
		for _, c := range br.Contexts {
			out = append(out, RequiredCheck{Context: c})
		}
	}
	if err := each(r+"/rules/branches/"+base+"?per_page=100",
		`.[] | select(.type == "required_status_checks") | .parameters.required_status_checks[]? | `+
			`{context, app_id: .integration_id}`, func(v json.RawMessage) error {
			var c RequiredCheck
			if err := json.Unmarshal(v, &c); err != nil {
				return err
			}
			out = append(out, c)
			return nil
		}); err != nil {
		return nil, false
	}
	return out, true
}

// escapePath escapes each part of a branch name for a URL path; a branch can
// hold # or %.
func escapePath(s string) string {
	parts := strings.Split(s, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// jsonValues splits gh's --jq output, one JSON value after another.
func jsonValues(out string) ([]json.RawMessage, error) {
	d := json.NewDecoder(strings.NewReader(out))
	var vals []json.RawMessage
	for {
		var v json.RawMessage
		if err := d.Decode(&v); err == io.EOF {
			return vals, nil
		} else if err != nil {
			return nil, fmt.Errorf("parse gh api output: %w", err)
		}
		vals = append(vals, v)
	}
}

func rateLimited(msg string) bool {
	m := strings.ToLower(msg)
	return strings.Contains(m, "rate limit") || strings.Contains(m, "http 429")
}

// runResult reads a workflow run's or check run's status and conclusion.
func runResult(status, conclusion string) string {
	if status != "completed" {
		return CIPending
	}
	switch conclusion {
	case "success":
		return CIPass
	case "failure", "timed_out", "startup_failure":
		return CIFail
	case "":
		return CIPending
	}
	return CIOther
}

func statusResult(state string) string {
	switch state {
	case "success":
		return CIPass
	case "failure", "error":
		return CIFail
	}
	return CIPending
}
