package devlane

import (
	"os"
	"testing"
)

// F2: only failure and timed_out are failures (judge-lane.md:123). GitHub
// leaves a startup_failure suite with no check runs out of the PR's rollup,
// so counting it red keeps a PR from ever going green.
func TestKnownStartupFailureIsNotAFailure(t *testing.T) {
	if os.Getenv("AK_KNOWN_BUGS") == "" {
		t.Skip("known bug F2, ak-adversarial report; AK_KNOWN_BUGS=1 runs it")
	}
	if got := runResult("completed", "startup_failure"); got == CIFail {
		t.Errorf("startup_failure reads as %q", got)
	}
}
