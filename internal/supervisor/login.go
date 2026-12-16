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

// checkLogin asks a whether a worker launched now would be logged in, and
// records the default adapter's answer. ok is false when a cannot tell,
// including when the supervisor's shutdown stopped the check.
func (sv *Supervisor) checkLogin(a adapter.Adapter) (l adapter.Login, ok bool) {
	if c, ok := a.(adapter.ContextLoginChecker); ok {
		ctx := sv.runCtx()
		if l = c.CheckLoginContext(ctx); ctx.Err() != nil {
			return adapter.Login{}, false
		}
	} else if c, ok := a.(adapter.LoginChecker); ok {
		l = c.CheckLogin()
	} else {
		return adapter.Login{}, false
	}
	// The record is the default adapter's: status and doctor show one login.
	if a != sv.cfg.Adapter {
		return l, true
	}
	b, _ := json.Marshal(LoginRecord{Login: l, CheckedAt: sv.now(), PID: os.Getpid(),
		PIDStart: proc.StartTime(os.Getpid())})
	tmp := LoginPath(sv.cfg.Home) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err == nil {
		os.Rename(tmp, LoginPath(sv.cfg.Home))
	}
	return l, true
}
