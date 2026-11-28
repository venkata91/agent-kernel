package captain

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/adapter"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/supervisor"
)

type harness struct {
	ver   string
	login adapter.Login
	calls int
}

func (h *harness) Name() string { return "claude-code" }
func (h *harness) Version() (string, error) {
	if h.ver == "" {
		return "", errors.New("exec: claude: not found")
	}
	return h.ver, nil
}
func (h *harness) Verified(v string) bool    { return v == "2.1.332" }
func (h *harness) CheckLogin() adapter.Login { h.calls++; return h.login }
func status(cs []Check, name string) Check {
	for _, c := range cs {
		if c.Name == name {
			return c
		}
	}
	return Check{}
}

var (
	loggedIn = adapter.Login{State: adapter.LoginOK, Detail: "logged in via api_key"}
	noLogin  = adapter.Login{State: adapter.LoginMissing, Detail: "claude reports no login"}
)

func TestSetupChecks(t *testing.T) {
	h := &harness{ver: "2.1.332", login: loggedIn}
	s := &Setup{Home: filepath.Join(t.TempDir(), "home"), Bin: os.Args[0], Harness: h,
		Tools: []Tool{{Name: "git", Bin: "git"}, {Name: "gh", Bin: "ak-test-no-such-gh", Fix: "install gh"}}}
	cs := s.Run(false)
	for name, want := range map[string]string{"home": Pass, "git": Pass, "gh": Fail, "claude-code": Pass,
		"supervisor": Pass, "worker login": Pass} {
		if c := status(cs, name); c.Status != want {
			t.Errorf("%s: %+v, want %s", name, c, want)
		}
	}
	if status(cs, "gh").Fix != "install gh" || Healthy(cs) || status(cs, "worker login (live)").Name != "" {
		t.Fatalf("%s", FormatChecks(cs))
	}

	h.login = noLogin
	s.Tools = nil
	s.Probe = func() adapter.Login {
		return adapter.Login{State: adapter.LoginMissing, Detail: "Invalid API key · Fix external API key"}
	}
	cs = s.Run(true)
	l := status(cs, "worker login")
	if l.Status != Fail || l.Detail != "this environment: claude reports no login" || !strings.Contains(l.Fix, "AK_PASS_ENV") ||
		strings.Contains(l.Fix, "restarted") {
		t.Fatalf("%+v", l)
	}
	if c := status(cs, "worker login (live)"); c.Status != Fail || !strings.Contains(c.Detail, "Invalid API key") {
		t.Fatalf("%+v", c)
	}
	out := FormatChecks(cs)
	if !strings.Contains(out, "FAIL  worker login") || !strings.Contains(out, "fix: give the front end") {
		t.Fatal(out)
	}

	h.ver, h.login, s.Probe = "9.9.9", loggedIn, nil
	if cs := s.Run(false); status(cs, "claude-code").Status != Fail || !strings.Contains(status(cs, "claude-code").Fix, "AK_ALLOW_UNVERIFIED") ||
		Healthy(cs) {
		t.Fatalf("%s", FormatChecks(cs))
	}
	s.AllowUnverified = true
	if cs := s.Run(false); status(cs, "claude-code").Status != Warn || strings.Contains(status(cs, "claude-code").Detail, "refused") ||
		!Healthy(cs) {
		t.Fatalf("%s", FormatChecks(cs))
	}
	h.ver, h.calls = "", 0
	if cs := s.Run(true); status(cs, "claude-code").Status != Fail || status(cs, "worker login").Name != "" || h.calls != 0 {
		t.Fatalf("login checked without a harness: %s", FormatChecks(cs))
	}
}

// A launcher on PATH is suggested until AK_CLAUDE picks a harness.
func TestSetupLauncher(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "my-launcher"), []byte("#!/bin/sh\n"), 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	s := &Setup{Home: t.TempDir(), Bin: os.Args[0], Harness: &harness{ver: "2.1.332", login: loggedIn}, Launcher: "my-launcher"}
	if c := status(s.Run(false), "launcher"); c.Status != Warn || !strings.Contains(c.Fix, "-e AK_CLAUDE=my-launcher agent-kernel") {
		t.Fatalf("%+v", c)
	}
	s.HarnessBin = "my-launcher"
	cs := s.Run(false)
	if status(cs, "launcher").Name != "" || status(cs, "claude-code").Detail != "2.1.332 via my-launcher" {
		t.Fatalf("%s", FormatChecks(cs))
	}
	s.HarnessBin, s.Launcher = "", "ak-test-no-such-launcher"
	if status(s.Run(false), "launcher").Name != "" {
		t.Fatal("suggested a launcher that is not installed")
	}
}

// With no supervisor, a submit that would start one without a login is
// refused before anything is queued.
func TestSubmitRefusedWithoutLogin(t *testing.T) {
	home := t.TempDir()
	s, err := store.Open(filepath.Join(home, "ak.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	h := &harness{ver: "2.1.332", login: noLogin}
	c := connect(t, &Service{S: s, Home: home, Setup: &Setup{Home: home, Harness: h},
		Ensure: func() (int, error) { t.Fatal("started a supervisor"); return 0, nil }})
	out, isErr := c.call("submit_task", map[string]any{"repo": home, "task": "x"})
	if !isErr || !strings.Contains(out, "not submitted: worker not logged in (this environment: claude reports no login)") ||
		!strings.Contains(out, "check_setup") {
		t.Fatalf("%v %s", isErr, out)
	}
	if evs, _ := store.ListEvents(s.DB, "", "", 10); len(evs) != 0 {
		t.Fatalf("queued %d events", len(evs))
	}
}

// A running supervisor's login check reaches the captain: check_setup and
// submit_task report it, and a lane whose worker cannot log in shows the
// reason in needs_attention.
func TestLoginReachesCaptain(t *testing.T) {
	home, repo, s, ad := kernelAd(t)
	h := &harness{ver: "2.1.332", login: loggedIn} // this process's own answer, which must not be used
	c := connect(t, &Service{S: s, Home: home, Wait: 10 * time.Second, Setup: &Setup{Home: home, Bin: os.Args[0], Harness: h}})

	id := laneID(t, c.ok("submit_task", map[string]any{"repo": repo, "task": "NO LOGIN"}, "queued lane"))
	att := c.until("needs_attention", nil, "worker not logged in")
	for _, w := range []string{id + "  failed", "worker not logged in: Not logged in · Please run /login",
		"check_setup says how, then retry_lane"} {
		if !strings.Contains(att, w) {
			t.Fatalf("needs_attention missing %q:\n%s", w, att)
		}
	}
	c.ok("show_lane", map[string]any{"lane": id}, "harness_failed", "screen when the kernel stopped run #1",
		filepath.Join(home, "runs", id, "1", supervisor.ExitCapture), "  | stub screen\n")

	ad.SetLogin(&noLogin)
	id2 := laneID(t, c.ok("submit_task", map[string]any{"repo": repo, "task": "x"}, "queued lane"))
	c.until("show_lane", map[string]any{"lane": id2}, "launch_refused")
	c.ok("check_setup", nil, "FAIL  worker login", "running supervisor (pid", "claude reports no login",
		"ask the user before stopping it", "next: fix each FAIL line")
	c.ok("submit_task", map[string]any{"repo": repo, "task": "y"}, "WARNING: worker not logged in (running supervisor")
	if h.calls != 0 {
		t.Fatal("used this process's login instead of the supervisor's record")
	}
}
