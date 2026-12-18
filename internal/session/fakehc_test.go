package session

import (
	"os"
	"testing"

	"github.com/venkata91/agent-kernel/internal/hcfake"
	"github.com/venkata91/agent-kernel/internal/testenv"
)

// The test binary doubles as a fake hc when AK_FAKE_HC_DIR is set; see
// package hcfake.
func TestMain(m *testing.M) {
	if dir := os.Getenv("AK_FAKE_HC_DIR"); dir != "" {
		os.Exit(hcfake.Main(dir, os.Args[1:]))
	}
	os.Exit(testenv.WithTmux(m))
}

type (
	fakeTerm = hcfake.Term
	fakeCall = hcfake.Call
)
