package devlane

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConditionalNotifications(t *testing.T) {
	gh, log := fakeGH(t, map[string]string{
		"notifications?all=true&per_page=100&since=2026-01-02T00%3A00%3A00Z": "HTTP/2.0 200 OK\r\neTaG: W/\"newer\"\r\n\r\n" +
			`[{"updated_at":"2026-01-02T00:00:00Z","subject":{"type":"PullRequest","url":"https://api.github.example/repos/o/r/pulls/12"}},
{"updated_at":"2026-01-01T00:00:00Z","subject":{"type":"PullRequest","url":"https://api.github.example/repos/o/r/pulls/11"}},
{"updated_at":"2026-01-03T00:00:00Z","subject":{"type":"Issue","url":"https://api.github.example/repos/o/r/issues/3"}}]`,
	})
	got, err := gh.Notifications(t.Context(), t.TempDir(), "github.example", "older", "2026-01-02T00:00:00Z")
	if err != nil || got.ETag != `W/"newer"` || got.Since != "2026-01-03T00:00:00Z" || len(got.URLs) != 1 || got.URLs[0] != "https://github.example/o/r/pull/12" {
		t.Fatalf("notifications %+v: %v", got, err)
	}
	calls, err := os.ReadFile(log)
	if err != nil || !strings.Contains(string(calls), "If-None-Match: older") || strings.Contains(string(calls), "If-Modified-Since") {
		t.Fatalf("conditional cursor not sent: %s: %v", calls, err)
	}
	unchanged, err := parseNotifications("HTTP/2.0 304 Not Modified\n\n", "github.example", got.ETag, got.Since)
	if err != nil || unchanged.ETag != `W/"newer"` || unchanged.Since != got.Since || len(unchanged.URLs) != 0 {
		t.Fatalf("unchanged %+v: %v", unchanged, err)
	}
}

func TestNotificationsHTTPExitStatus(t *testing.T) {
	for _, status := range []string{"304 Not Modified", "403 Forbidden", "200 OK"} {
		t.Run(status, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "gh")
			script := "#!/bin/sh\ncat <<'EOF'\nHTTP/2.0 " + status + "\n\n[]\nEOF\necho 'gh: HTTP error' >&2\nexit 1\n"
			if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			got, err := (GH{Bin: bin}).Notifications(t.Context(), t.TempDir(), "github.example", "older", "2026-01-02T00:00:00Z")
			if status != "304 Not Modified" {
				if err == nil {
					t.Fatal("command error was ignored")
				}
			} else if err != nil || got.ETag != "older" || got.Since != "2026-01-02T00:00:00Z" || len(got.URLs) != 0 || got.Overflow {
				t.Fatalf("304 failed or changed cursors: %+v: %v", got, err)
			}
		})
	}
}

func TestNotificationsPageCoverage(t *testing.T) {
	const old = `{"updated_at":"2026-01-01T00:00:00Z","subject":{"type":"Issue"}}`
	const fresh = `{"updated_at":"2026-01-02T00:00:00Z","subject":{"type":"Issue"}}`
	for _, tt := range []struct {
		name     string
		rows     string
		since    string
		next     string
		overflow bool
	}{
		{"initial full page", strings.Repeat(fresh+",", 99) + fresh, "", "2026-01-02T00:00:00Z", true},
		{"full new page", strings.Repeat(fresh+",", 99) + fresh, "2026-01-02T00:00:00Z", "2026-01-02T00:00:00Z", true},
		{"full old page", strings.Repeat(old+",", 99) + old, "2026-01-02T00:00:00Z", "2026-01-02T00:00:00Z", false},
		{"page reaches past cursor", strings.Repeat(fresh+",", 99) + old, "2026-01-02T00:00:00Z", "2026-01-02T00:00:00Z", false},
		{"short new page", fresh, "2026-01-01T00:00:00Z", "2026-01-02T00:00:00Z", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseNotifications("HTTP/2.0 200 OK\n\n["+tt.rows+"]", "github.example", "", tt.since)
			if err != nil || got.Overflow != tt.overflow || got.Since != tt.next {
				t.Fatalf("page coverage %+v: %v", got, err)
			}
		})
	}
}
