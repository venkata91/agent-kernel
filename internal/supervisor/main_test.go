package supervisor

import (
	"os"
	"testing"

	"github.com/venkata91/agent-kernel/internal/testenv"
)

func TestMain(m *testing.M) {
	testenv.ScrubGit()
	testenv.ScrubAK("AK_KNOWN_BUGS")
	os.Exit(testenv.WithTmux(m))
}
