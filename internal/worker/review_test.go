package worker

import "testing"

func TestParseReviewStrict(t *testing.T) {
	for _, payload := range []string{
		`{"kind":"complete","verdict":"changes","verdict":"approve"}`,
		`{"kind":"complete","verdict":"approve"} {}`,
		`{"kind":"complete","verdict":"changes","findings":[{"text":"x","severity":"blocking","severity":"nit"}]}`,
		`{"kind":"complete","verdict":"changes","findings":[{"text":"x","severity":"bogus"}]}`,
		`{"kind":"complete","verdict":"changes","findings":[{"text":"x","severity":"blocking","extra":true}]}`,
	} {
		if _, err := ParseReview([]byte(payload), true); err == nil {
			t.Errorf("accepted malformed verdict: %s", payload)
		}
	}
}
