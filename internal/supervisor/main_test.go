package supervisor

import (
	"os"
	"testing"

	"github.com/venkata91/agent-kernel/internal/testenv"
)

func TestMain(m *testing.M) {
	testenv.ScrubGit()
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "ak test", "GIT_COMMITTER_NAME": "ak test",
		"GIT_AUTHOR_EMAIL": "ak@example.invalid", "GIT_COMMITTER_EMAIL": "ak@example.invalid",
	} {
		if err := os.Setenv(k, v); err != nil {
			panic(err)
		}
	}
	os.Exit(testenv.WithTmux(m))
}

var forgeTestSlots = make(chan struct{}, 4)

// Environment-changing and supervisor-restart tests stay serial.
func parallelForgeTest(t *testing.T) {
	t.Helper()
	t.Parallel()
	forgeTestSlots <- struct{}{}
	t.Cleanup(func() { <-forgeTestSlots })
}
