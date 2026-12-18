package supervisor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/proc"
)

// VersionRecord is what the supervisor knows about launching its default
// harness: whether it allows unverified versions, which binary it runs, and
// what that binary's version was when it last read it. It is kept in AK_HOME
// so the captain and `ak doctor` judge a version by the supervisor's own
// setting and binary, not by the environment they happen to run in.
type VersionRecord struct {
	Harness         string `json:"harness"`
	AllowUnverified bool   `json:"allow_unverified"` // applies to every harness the supervisor runs
	// Bin is the absolute path the supervisor launches, "" when the adapter
	// does not say.
	Bin string `json:"bin,omitempty"`
	// Version is what Bin reported at CheckedAt, and Verified whether it is
	// inside the verified range. Version is "" until the first read and when
	// a read failed.
	Version   string `json:"version,omitempty"`
	Verified  bool   `json:"verified,omitempty"`
	CheckedAt int64  `json:"checked_at,omitempty"`
	PID       int    `json:"pid"`
	PIDStart  string `json:"pid_start"` // tells this supervisor from a later process with its pid
}

func VersionPath(home string) string { return filepath.Join(home, "harness-version.json") }

func ReadVersion(home string) (VersionRecord, error) {
	var r VersionRecord
	b, err := os.ReadFile(VersionPath(home))
	if err == nil {
		err = json.Unmarshal(b, &r)
	}
	return r, err
}

// Binary is implemented by adapters that run one resolved binary.
type Binary interface{ Binary() string }

var versionMu sync.Mutex

// recordVersion writes this supervisor's VersionRecord, with the default
// adapter's version when read is set (ver and err from its Version).
func (sv *Supervisor) recordVersion(read bool, ver string, err error) {
	a := sv.cfg.Adapter
	r := VersionRecord{Harness: a.Name(), AllowUnverified: sv.cfg.AllowUnverified, PID: os.Getpid(),
		PIDStart: proc.StartTime(os.Getpid())}
	if b, ok := a.(Binary); ok {
		r.Bin = b.Binary()
	}
	if read {
		r.CheckedAt = sv.now()
		if err == nil {
			r.Version, r.Verified = ver, a.Verified(ver)
		}
	}
	b, _ := json.Marshal(r)
	versionMu.Lock()
	defer versionMu.Unlock()
	tmp := VersionPath(sv.cfg.Home) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err == nil {
		os.Rename(tmp, VersionPath(sv.cfg.Home))
	}
}

// readVersion reads a's version, and records it when a is the default adapter.
func (sv *Supervisor) readVersion(a adapter.Adapter) (string, error) {
	ver, err := a.Version()
	if a == sv.cfg.Adapter {
		sv.recordVersion(true, ver, err)
	}
	return ver, err
}
