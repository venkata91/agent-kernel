package devlane

import (
	"os"
	"strings"
	"testing"
)

func TestReviewThreadPagesAndEditedCommentTokens(t *testing.T) {
	gh, log := fakeGH(t, map[string]string{
		`.data.repository.pullRequest.reviewThreads`: `{"nodes":[{"id":"thread-1","path":"a.go","line":3,"isResolved":false,
"comments":{"pageInfo":{"hasNextPage":false},"nodes":[{"id":"c1","body":"missing guard","updatedAt":"2026-01-01","author":{"login":"reviewer"}}]}}]}
{"nodes":[{"id":"thread-2","isResolved":true,"comments":{"nodes":[]}}]}`,
	})
	threads, err := gh.ReviewThreads(t.Context(), t.TempDir(), "https://github.example/o/r/pull/12")
	if err != nil || len(threads) != 2 || threads[0].Comments[0].Author != "reviewer" || !threads[1].Resolved {
		t.Fatalf("threads %+v: %v", threads, err)
	}
	before := threads[0].Token()
	threads[0].Comments[0].UpdatedAt = "2026-01-02"
	if threads[0].Token() == before {
		t.Fatal("edited comment retained its old event token")
	}
	b, err := os.ReadFile(log)
	if err != nil || !strings.Contains(string(b), "--hostname github.example graphql --paginate") {
		t.Fatalf("wrong host or missing pagination: %s: %v", b, err)
	}
}

func TestReviewThreadsRefusesIncompleteConversation(t *testing.T) {
	gh, _ := fakeGH(t, map[string]string{
		`.data.repository.pullRequest.reviewThreads`: `{"nodes":[{"id":"thread-1",
"comments":{"pageInfo":{"hasNextPage":true},"nodes":[]}}]}`,
	})
	if _, err := gh.ReviewThreads(t.Context(), t.TempDir(), "https://github.com/o/r/pull/1"); err == nil {
		t.Fatal("accepted incomplete thread evidence")
	}
}

func TestReviewThreadReadsOnlyTheOwnedConversation(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		ok   bool
	}{
		{"owned", `{"id":"thread-1","path":"a.go","line":3,"pullRequest":{"number":12,"repository":{"nameWithOwner":"o/r"}},
"comments":{"nodes":[{"id":"c1","body":"missing guard","author":{"login":"reviewer"}}]}}`, true},
		{"missing", `null`, false},
		{"foreign PR", `{"id":"thread-1","pullRequest":{"number":13,"repository":{"nameWithOwner":"o/r"}}}`, false},
		{"foreign repo", `{"id":"thread-1","pullRequest":{"number":12,"repository":{"nameWithOwner":"o/other"}}}`, false},
		{"incomplete", `{"id":"thread-1","pullRequest":{"number":12,"repository":{"nameWithOwner":"o/r"}},
"comments":{"pageInfo":{"hasNextPage":true}}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gh, log := fakeGH(t, map[string]string{".data.node": tc.body})
			thread, err := gh.ReviewThread(t.Context(), t.TempDir(), "https://github.example/o/r/pull/12", "thread-1")
			if (err == nil) != tc.ok {
				t.Fatalf("owned complete conversation=%v: %+v: %v", tc.ok, thread, err)
			}
			if tc.ok && (thread.ID != "thread-1" || len(thread.Comments) != 1 || thread.Comments[0].Author != "reviewer") {
				t.Fatalf("incomplete conversation: %+v", thread)
			}
			b, err := os.ReadFile(log)
			if err != nil || !strings.Contains(string(b), "node(id:$thread)") ||
				strings.Contains(string(b), "reviewThreads(") || !strings.Contains(string(b), "--hostname github.example") {
				t.Fatalf("read was not targeted at this host's thread: %s: %v", b, err)
			}
		})
	}
}

func TestFindThreadsIncludesAccountOwnerComments(t *testing.T) {
	st := &PRStatus{Threads: []PRThread{
		{ID: "owner-comment", Comments: []ThreadComment{{ID: "c1", Author: "owner", Body: "Please add this guard."}}},
		{ID: "kernel-reply", Comments: []ThreadComment{{ID: "c2", Author: "owner",
			Body: FollowReply("l123456", 1, "Fixed.", "", nil)}}},
	}}
	got := FindThreads(st, FollowSeen{}, "owner", 30, 1000, 0)
	if len(got) != 1 || got[0].ID != "owner-comment" {
		t.Fatalf("ordinary account-owner comment lost or kernel reply repeated: %+v", got)
	}
}

func TestThreadMutationsRequireConfirmedOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		ok   bool
	}{
		{"posted", `{"data":{"addPullRequestReviewThreadReply":{"comment":{"id":"reply-1"}}}}`, true},
		{"resolved", `{"data":{"resolveReviewThread":{"thread":{"id":"thread-1","isResolved":true}}}}`, true},
		{"not resolved", `{"data":{"resolveReviewThread":{"thread":{"id":"thread-1","isResolved":false}}}}`, false},
		{"missing outcome", `{"data":{}}`, false},
		{"forge error", `{"data":null,"errors":[{"message":"denied"}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gh, _ := fakeGH(t, map[string]string{"thread=thread-1": tc.body, "body=reply": tc.body})
			var err error
			if tc.name == "posted" {
				err = gh.ReplyThread(t.Context(), t.TempDir(), "https://github.example/o/r/pull/12", "thread-1", "reply")
			} else {
				err = gh.ResolveThread(t.Context(), t.TempDir(), "https://github.example/o/r/pull/12", "thread-1")
			}
			if (err == nil) != tc.ok {
				t.Fatalf("confirmed=%v: %v", tc.ok, err)
			}
		})
	}
}
