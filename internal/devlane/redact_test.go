package devlane

import (
	"strings"
	"testing"
)

func TestRedact(t *testing.T) {
	env := []string{"AK_TOKEN=ak-run-token-123", "MY_API_KEY=k3y-value", "DB_PASSWORD=hunter22", "PATH=/usr/bin",
		"GH_TOKEN=", "SHORT_SECRET=abc", "HOME=/home/me"}
	for _, c := range []struct{ in, out string }{
		{"used ghp_" + strings.Repeat("a1B2", 9) + " to read", "used [redacted] to read"},
		{"pat github_pat_11AAAAAAA0" + strings.Repeat("x", 30) + ".", "pat [redacted]."},
		{"run with AK_TOKEN=deadbeefcafe", "run with AK_TOKEN=[redacted]"},
		{"the token is ak-run-token-123 here", "the token is [redacted] here"},
		{"key k3y-value and pw hunter22", "key [redacted] and pw [redacted]"},
		{"curl -H 'Authorization: Bearer abcdefgh12345678'", "curl -H 'Authorization: Bearer [redacted]'"},
		{"key:\n-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAA\n-----END OPENSSH PRIVATE KEY-----\ndone",
			"key:\n[redacted]\ndone"},
		{"cut -----BEGIN RSA PRIVATE KEY-----\nMIIEow", "cut [redacted]"},
		{"blob Zx9Qm2LkP7vT4wRb8YnC3sHd6JfA1gUe5KoXi0", "blob [redacted]"},
		{"clone https://bob:pa55w0rd@example.com/r.git", "clone https://bob:[redacted]@example.com/r.git"},
		// Ordinary text stays: SHAs, paths, short env values and plain words.
		{"Pushed 0123456789abcdef0123456789abcdef01234567 to internal/supervisor/forge_test.go; abc and /usr/bin",
			"Pushed 0123456789abcdef0123456789abcdef01234567 to internal/supervisor/forge_test.go; abc and /usr/bin"},
		{"Renamed the token field and the KEY constant.", "Renamed the token field and the KEY constant."},
	} {
		if got := Redact(c.in, env); got != c.out {
			t.Errorf("Redact(%q)\n got %q\nwant %q", c.in, got, c.out)
		}
	}
}

// A reply carries the worker's summary redacted.
func TestFollowReplyRedacts(t *testing.T) {
	body := FollowReply("l1", 2, "Fixed it; GH_TOKEN was s3cretvalue.", "", []string{"GH_TOKEN=s3cretvalue"})
	if strings.Contains(body, "s3cretvalue") || !strings.Contains(body, "GH_TOKEN was [redacted].") {
		t.Fatalf("body %q", body)
	}
}
