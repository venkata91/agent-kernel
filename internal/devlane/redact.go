package devlane

import (
	"math"
	"regexp"
	"slices"
	"strings"
)

// Redacted stands in for what Redact takes out.
const Redacted = "[redacted]"

// The reply a worker writes for a PR is posted where anyone who can read the
// PR sees it, and the comments it answers came from anyone who can post
// there. Redact is best-effort: it knows common token formats, private key
// blocks, long random-looking strings and the supervisor's own secrets, not
// every secret.
var (
	privateKey = regexp.MustCompile(`(?s)-{4,5} ?BEGIN [A-Z0-9 ]*(?:PRIVATE|SECRET) KEY[A-Z ]*-{4,5}.*?` +
		`(?:-{4,5} ?END [A-Z0-9 ]*(?:PRIVATE|SECRET) KEY[A-Z ]*-{4,5}|\z)`)
	tokens = regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|glpat-[A-Za-z0-9_-]{20,}|` +
		`A(?:KIA|SIA)[A-Z2-7]{16}|\bxox[abprs]-[A-Za-z0-9-]{10,}|\bsk-[A-Za-z0-9_-]{20,}|` +
		`\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)
	// A bearer token, or the value of a secret-named setting, keeps its lead
	// (group 1) so the reply still reads.
	bearer   = regexp.MustCompile(`(?i)(\bbearer\s+)[A-Za-z0-9._~+/=-]{8,}`)
	assigned = regexp.MustCompile(`(?i)(\b[A-Z0-9_]*(?:TOKEN|SECRET|PASSWORD|PASSWD|API_?KEY|PRIVATE_KEY)[A-Z0-9_]*["']?\s*[:=]\s*["']?)` +
		`[^\s"']{4,}`)
	// URL userinfo with a password.
	urlPassword = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://[^\s/?#:@]*:)[^\s/?#@]+@`)
	longRandom  = regexp.MustCompile(`[A-Za-z0-9_+/=-]{32,}`)
)

// minEnvSecret is the shortest secret env value Redact looks for: shorter
// ones would match ordinary words.
const minEnvSecret = 6

// Redact takes what looks like a secret out of s: token formats (GitHub,
// AK_TOKEN and other secret-named settings, bearer tokens and more), private
// key blocks, long high-entropy strings, and the values in env (KEY=VALUE
// pairs, as os.Environ gives) whose names hold TOKEN, SECRET, KEY or
// PASSWORD.
func Redact(s string, env []string) string {
	var vals []string
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		k = strings.ToUpper(k)
		if !ok || len(v) < minEnvSecret || !(strings.Contains(k, "TOKEN") || strings.Contains(k, "SECRET") ||
			strings.Contains(k, "KEY") || strings.Contains(k, "PASSWORD")) {
			continue
		}
		vals = append(vals, v)
	}
	// Longest first, so a value that holds another goes whole.
	slices.SortFunc(vals, func(a, b string) int { return len(b) - len(a) })
	for _, v := range vals {
		s = strings.ReplaceAll(s, v, Redacted)
	}
	s = privateKey.ReplaceAllString(s, Redacted)
	s = tokens.ReplaceAllString(s, Redacted)
	s = bearer.ReplaceAllString(s, "${1}"+Redacted)
	s = assigned.ReplaceAllString(s, "${1}"+Redacted)
	s = urlPassword.ReplaceAllString(s, "${1}"+Redacted+"@")
	return longRandom.ReplaceAllStringFunc(s, func(m string) string {
		if randomLooking(m) {
			return Redacted
		}
		return m
	})
}

// randomLooking reports whether a long run of token characters looks like a
// key rather than a word, path or hash: upper and lower case and digits
// mixed, with more entropy per character than hex has, so commit SHAs stay.
func randomLooking(s string) bool {
	if !strings.ContainsAny(s, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") || !strings.ContainsAny(s, "abcdefghijklmnopqrstuvwxyz") ||
		!strings.ContainsAny(s, "0123456789") {
		return false
	}
	n := map[rune]int{}
	for _, r := range s {
		n[r]++
	}
	var h float64
	for _, c := range n {
		p := float64(c) / float64(len(s))
		h -= p * math.Log2(p)
	}
	return h > 4.2
}
