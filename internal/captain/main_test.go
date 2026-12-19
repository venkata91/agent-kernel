package captain

import (
	"os"
	"testing"

	"github.com/venkata91/agent-kernel/internal/testenv"
)

func TestMain(m *testing.M) {
	testenv.ScrubGit()
	testenv.ScrubAK()
	os.Exit(m.Run())
}
