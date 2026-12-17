package devlane

import (
	"os"
	"strings"
	"testing"
)

func TestConditionalNotifications(t *testing.T) {
	gh, log := fakeGH(t, map[string]string{
		"notifications?all=true&per_page=100": "HTTP/2.0 200 OK\r\nLast-Modified: newer\r\n\r\n" +
			`[{"subject":{"type":"PullRequest","url":"https://api.github.example/repos/o/r/pulls/12"}},
{"subject":{"type":"Issue","url":"https://api.github.example/repos/o/r/issues/3"}}]`,
	})
	got, err := gh.Notifications(t.Context(), t.TempDir(), "github.example", "older")
	if err != nil || got.LastModified != "newer" || len(got.URLs) != 1 || got.URLs[0] != "https://github.example/o/r/pull/12" {
		t.Fatalf("notifications %+v: %v", got, err)
	}
	calls, err := os.ReadFile(log)
	if err != nil || !strings.Contains(string(calls), "If-Modified-Since: older") {
		t.Fatalf("conditional cursor not sent: %s: %v", calls, err)
	}
	unchanged, err := parseNotifications("HTTP/2.0 304 Not Modified\n\n", "github.example", got.LastModified)
	if err != nil || unchanged.LastModified != "newer" || len(unchanged.URLs) != 0 {
		t.Fatalf("unchanged %+v: %v", unchanged, err)
	}
	full := "HTTP/2.0 200 OK\n\n[" + strings.Repeat(`{"subject":{"type":"Issue"}},`, 99) + `{"subject":{"type":"Issue"}}]`
	if got, err := parseNotifications(full, "github.example", ""); err != nil || !got.Overflow {
		t.Fatalf("a full notification page did not request a fallback sweep: %+v %v", got, err)
	}
}
