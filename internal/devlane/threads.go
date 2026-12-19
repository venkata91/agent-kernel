package devlane

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/venkata91/agent-kernel/internal/store"
)

type ThreadComment struct {
	ID        string `json:"id"`
	Author    string `json:"author"`
	Body      string `json:"body"`
	UpdatedAt string `json:"updated_at,omitempty"`
	ReplyTag  string `json:"reply_tag,omitempty"`
}

type PRThread struct {
	ID       string          `json:"id"`
	Path     string          `json:"path"`
	Line     int             `json:"line"`
	Resolved bool            `json:"resolved"`
	Comments []ThreadComment `json:"comments"`
}

func (t PRThread) Token() string {
	var b strings.Builder
	for _, c := range t.Comments {
		fmt.Fprintf(&b, "%s:%s\n", c.ID, c.UpdatedAt)
	}
	return fmt.Sprintf("%s:%x", t.ID, sha256.Sum256([]byte(b.String())))
}

type PRThreadForge interface {
	ReviewThreads(context.Context, string, string) ([]PRThread, error)
	ReviewThread(ctx context.Context, dir, prURL, threadID string) (PRThread, error)
	ReplyThread(ctx context.Context, dir, prURL, threadID, body string) error
	ResolveThread(ctx context.Context, dir, prURL, threadID string) error
}

type reviewThreadData struct {
	ID         string
	Path       string
	Line       int
	IsResolved bool
	Comments   struct {
		PageInfo struct{ HasNextPage bool }
		Nodes    []struct {
			ID        string
			Body      string
			UpdatedAt string
			Author    struct{ Login string }
		}
	}
	PullRequest struct {
		Number     int
		Repository struct{ NameWithOwner string }
	}
}

func (x reviewThreadData) thread() (PRThread, error) {
	if x.ID == "" || x.Comments.PageInfo.HasNextPage {
		return PRThread{}, fmt.Errorf("thread %s is missing or has more than 100 comments. Its read is incomplete", x.ID)
	}
	t := PRThread{ID: x.ID, Path: x.Path, Line: x.Line, Resolved: x.IsResolved}
	for _, c := range x.Comments.Nodes {
		t.Comments = append(t.Comments, ThreadComment{ID: c.ID, Author: c.Author.Login,
			Body: clipText(c.Body, maxCommentText), UpdatedAt: c.UpdatedAt, ReplyTag: replyOf(c.Body)})
	}
	return t, nil
}

func (t PRThread) WithoutReplies(login string) PRThread {
	t.Comments = slices.DeleteFunc(slices.Clone(t.Comments), func(c ThreadComment) bool { return c.Ours(login) })
	return t
}

func FindThreads(st *PRStatus, seen FollowSeen, login string, limit int, now, age int64) []PRThread {
	var out []PRThread
	for _, t := range st.Threads {
		t = t.WithoutReplies(login)
		if t.Resolved || len(t.Comments) == 0 {
			continue
		}
		if slices.Contains(seen.Threads, t.Token()) && (age <= 0 || seen.Raised[t.Token()] == 0 || now-seen.Raised[t.Token()] < age) {
			continue
		}
		out = append(out, t)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

// Each page must be complete. A thread with over 100 replies refuses the
// read rather than acknowledging a truncated conversation.
func (g GH) ReviewThreads(ctx context.Context, dir, prURL string) ([]PRThread, error) {
	host, repo, n, err := ParsePRURL(prURL)
	if err != nil {
		return nil, err
	}
	owner, name, _ := strings.Cut(repo, "/")
	const query = `query($owner:String!,$repo:String!,$number:Int!,$endCursor:String){
repository(owner:$owner,name:$repo){pullRequest(number:$number){reviewThreads(first:100,after:$endCursor){
pageInfo{hasNextPage endCursor}
nodes{id path line isResolved comments(first:100){pageInfo{hasNextPage}
nodes{id body updatedAt author{login}}}}}}}}`
	out, err := g.run(ctx, dir, "api", "--hostname", host, "graphql", "--paginate",
		"-f", "query="+query, "-f", "owner="+owner, "-f", "repo="+name, "-F", "number="+strconv.Itoa(n),
		"--jq", `.data.repository.pullRequest.reviewThreads`)
	if err != nil {
		return nil, err
	}
	vals, err := jsonValues(out)
	if err != nil {
		return nil, err
	}
	if len(vals) == 0 {
		return nil, fmt.Errorf("review thread read returned no pages")
	}
	var threads []PRThread
	for _, v := range vals {
		var page struct {
			Nodes []reviewThreadData
		}
		if string(v) == "null" {
			return nil, fmt.Errorf("review thread read returned no PR")
		}
		if err := json.Unmarshal(v, &page); err != nil {
			return nil, err
		}
		for _, x := range page.Nodes {
			t, err := x.thread()
			if err != nil {
				return nil, err
			}
			threads = append(threads, t)
		}
	}
	return threads, nil
}

func (g GH) ReviewThread(ctx context.Context, dir, prURL, threadID string) (PRThread, error) {
	host, repo, n, err := ParsePRURL(prURL)
	if err != nil {
		return PRThread{}, err
	}
	const query = `query($thread:ID!){node(id:$thread){... on PullRequestReviewThread{
id path line isResolved pullRequest{number repository{nameWithOwner}}
comments(first:100){pageInfo{hasNextPage} nodes{id body updatedAt author{login}}}}}}`
	out, err := g.run(ctx, dir, "api", "--hostname", host, "graphql", "-f", "query="+query,
		"-f", "thread="+threadID, "--jq", ".data.node")
	if err != nil {
		return PRThread{}, err
	}
	var x reviewThreadData
	if err := json.Unmarshal([]byte(out), &x); err != nil {
		return PRThread{}, err
	}
	if x.ID != threadID || x.PullRequest.Number != n || !strings.EqualFold(x.PullRequest.Repository.NameWithOwner, repo) {
		return PRThread{}, fmt.Errorf("thread %s is absent from PR %s", threadID, prURL)
	}
	return x.thread()
}

func (c ThreadComment) IsReply(body, login string) bool {
	return login != "" && c.Author == login && replyOf(body) != "" &&
		(c.ReplyTag == replyOf(body) || replyOf(c.Body) == replyOf(body))
}

func (c ThreadComment) Ours(login string) bool {
	return login != "" && c.Author == login && (c.ReplyTag != "" || replyOf(c.Body) != "")
}

func (g GH) threadMutation(ctx context.Context, dir, prURL, action, query string, args ...string) error {
	host, _, _, err := ParsePRURL(prURL)
	if err != nil {
		return err
	}
	out, err := g.run(ctx, dir, append([]string{"api", "--hostname", host, "graphql", "-f", "query=" + query}, args...)...)
	if err != nil {
		return err
	}
	var result struct {
		Data map[string]struct {
			Comment struct{ ID string }
			Thread  struct {
				ID         string
				IsResolved bool
			}
		} `json:"data"`
		Errors []json.RawMessage `json:"errors"`
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		return err
	}
	node := result.Data[action]
	confirmed := node.Comment.ID != ""
	if action == "resolveReviewThread" {
		confirmed = node.Thread.ID != "" && node.Thread.IsResolved
	}
	if len(result.Errors) > 0 || !confirmed {
		return fmt.Errorf("GitHub did not confirm the review thread mutation: %s", out)
	}
	return nil
}

func (g GH) ReplyThread(ctx context.Context, dir, prURL, threadID, body string) error {
	return g.threadMutation(ctx, dir, prURL, "addPullRequestReviewThreadReply",
		`mutation($thread:ID!,$body:String!){addPullRequestReviewThreadReply(input:{pullRequestReviewThreadId:$thread,body:$body}){comment{id}}}`,
		"-f", "thread="+threadID, "-f", "body="+body)
}

func (g GH) ResolveThread(ctx context.Context, dir, prURL, threadID string) error {
	return g.threadMutation(ctx, dir, prURL, "resolveReviewThread",
		`mutation($thread:ID!){resolveReviewThread(input:{threadId:$thread}){thread{id isResolved}}}`,
		"-f", "thread="+threadID)
}

// VerifyPushed permits a retained head beneath a later recorded kernel push.
func VerifyPushed(ctx context.Context, s *store.Store, l *store.Lane, head string) error {
	fetch, _ := remotes(l)
	w := LaneWorktree(l)
	got, err := remoteSHA(ctx, w, fetch, l.Branch)
	if err != nil {
		return err
	}
	if head != "" && got == head {
		return nil
	}
	if head == "" || got == "" {
		return fmt.Errorf("PR branch is at %s, not the verified pushed head %s. No reply posted", got, head)
	}
	ours, err := kernelPushed(s, l.ID, "push", got)
	if err != nil {
		return err
	}
	if !ours {
		return fmt.Errorf("PR branch is at %s, not a recorded kernel push. No reply posted", got)
	}
	if _, err := w.gitCtx(ctx, "merge-base", "--is-ancestor", head, got); err != nil {
		return fmt.Errorf("PR branch at %s does not retain verified pushed head %s: %w", got, head, err)
	}
	return nil
}
