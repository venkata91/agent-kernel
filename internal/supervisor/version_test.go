package supervisor

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter/stub"
)

// slowVersion is a stub whose version read waits for gate, and which names
// the binary it launches.
type slowVersion struct {
	*stub.Adapter
	gate chan struct{}
}

func (a *slowVersion) Version() (string, error) { <-a.gate; return a.Adapter.Version() }
func (a *slowVersion) Binary() string           { return "/opt/harness/bin" }

// The supervisor publishes its launch policy before the version read that
// can take seconds, then adds what the read found. A launch reads the version
// again and records that.
func TestVersionRecord(t *testing.T) {
	ad := &slowVersion{Adapter: &stub.Adapter{Ver: "9.9.9"}, gate: make(chan struct{})}
	cfg := Config{Home: filepath.Join(t.TempDir(), "home"), AKBin: "/bin/false", Adapter: ad, AllowUnverified: true,
		Log: log.New(io.Discard, "", 0), Backend: "stub", ExitTimeout: 3 * time.Second}
	opened := make(chan *Supervisor)
	go func() {
		sv, err := Open(cfg)
		if err != nil {
			t.Error(err)
		}
		opened <- sv
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		r, err := ReadVersion(cfg.Home)
		if err == nil {
			if r.PID != os.Getpid() || !r.AllowUnverified || r.Bin != "/opt/harness/bin" || r.Version != "" || r.CheckedAt != 0 {
				t.Fatalf("before the version read: %+v", r)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no record while the version read is pending")
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(ad.gate)
	sv := <-opened
	if sv == nil {
		return
	}
	defer sv.Close()
	if r, _ := ReadVersion(cfg.Home); r.Version != "9.9.9" || r.Verified || r.CheckedAt == 0 || r.Harness != "stub" {
		t.Fatalf("after the version read: %+v", r)
	}
	ad.Ver = "1.0.0"
	if _, err := sv.readVersion(ad); err != nil {
		t.Fatal(err)
	}
	if r, _ := ReadVersion(cfg.Home); r.Version != "1.0.0" || !r.Verified {
		t.Fatalf("a launch's read: %+v", r)
	}
}
