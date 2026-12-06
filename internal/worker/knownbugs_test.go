package worker

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// F5: End runs on the supervisor's tick, so a client that connects and
// sends nothing must not hold it for callTimeout.
func TestKnownIdleConnDoesNotStallEnd(t *testing.T) {
	if os.Getenv("AK_KNOWN_BUGS") == "" {
		t.Skip("known bug F5, ak-adversarial report; AK_KNOWN_BUGS=1 runs it")
	}
	s, _, r := setup(t)
	dir := t.TempDir()
	b, err := Listen(dir, s, r.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("unix", filepath.Join(dir, SocketName))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	b.End()
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("End took %v with one idle connection", d)
	}
}
