package supervisor

import (
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/proc"
)

// LoginRecord is the supervisor's last login check, kept in AK_HOME so the
// captain and `ak doctor` can see what workers will get without holding the
// supervisor's environment. It never holds secret values.
type LoginRecord struct {
	adapter.Login
	CheckedAt int64  `json:"checked_at"`
	PID       int    `json:"pid"`
	PIDStart  string `json:"pid_start"` // tells this supervisor from a later process with its pid
}

func LoginPath(home string) string { return filepath.Join(home, "worker-login.json") }

func ReadLogin(home string) (LoginRecord, error) {
	var r LoginRecord
	b, err := os.ReadFile(LoginPath(home))
	if err == nil {
		err = json.Unmarshal(b, &r)
	}
	return r, err
}

// checkLogin asks the adapter whether a worker launched now would be logged
// in, and records the answer. ok is false when the adapter cannot tell.
func (sv *Supervisor) checkLogin() (l adapter.Login, ok bool) {
	c, ok := sv.cfg.Adapter.(adapter.LoginChecker)
	if !ok {
		return adapter.Login{}, false
	}
	l = c.CheckLogin()
	b, _ := json.Marshal(LoginRecord{Login: l, CheckedAt: sv.now(), PID: os.Getpid(),
		PIDStart: proc.StartTime(os.Getpid())})
	tmp := LoginPath(sv.cfg.Home) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err == nil {
		os.Rename(tmp, LoginPath(sv.cfg.Home))
	}
	return l, true
}
