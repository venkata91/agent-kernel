package supervisor

import (
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/venkata91/agent-kernel/internal/proc"
)

// VersionRecord is what the supervisor decided about its default harness's
// version when it started, kept in AK_HOME so the captain and `ak doctor`
// judge an unverified version by the supervisor's own setting, not by the
// environment they happen to run in.
type VersionRecord struct {
	Harness         string `json:"harness"`
	Version         string `json:"version,omitempty"` // empty when it could not be read
	AllowUnverified bool   `json:"allow_unverified"`
	PID             int    `json:"pid"`
	PIDStart        string `json:"pid_start"` // tells this supervisor from a later process with its pid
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

// recordVersion writes this supervisor's VersionRecord.
func (sv *Supervisor) recordVersion() {
	a := sv.cfg.Adapter
	v, _ := a.Version()
	b, _ := json.Marshal(VersionRecord{Harness: a.Name(), Version: v, AllowUnverified: sv.cfg.AllowUnverified,
		PID: os.Getpid(), PIDStart: proc.StartTime(os.Getpid())})
	tmp := VersionPath(sv.cfg.Home) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err == nil {
		os.Rename(tmp, VersionPath(sv.cfg.Home))
	}
}
