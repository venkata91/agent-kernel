package session

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/proc"
)

// The test binary doubles as a fake hc when AK_FAKE_HC_DIR is set. It keeps
// terminals in state.json, starts real processes for them, and logs each
// call's arguments and hc routing environment to calls.jsonl.
func TestMain(m *testing.M) {
	if dir := os.Getenv("AK_FAKE_HC_DIR"); dir != "" {
		os.Exit(fakeHC(dir, os.Args[1:]))
	}
	os.Exit(privateTmux(m))
}

// privateTmux gives this package's tmux servers their own socket directory:
// tmux leaves a server's socket file behind after kill-server.
func privateTmux(m *testing.M) int {
	dir, err := os.MkdirTemp("", "aktmux")
	if err != nil {
		return m.Run()
	}
	defer os.RemoveAll(dir)
	os.Setenv("TMUX_TMPDIR", dir)
	return m.Run()
}

type fakeTerm struct {
	Address string            `json:"address"`
	Name    string            `json:"name"`
	State   string            `json:"state"`
	PID     int               `json:"pid"`
	Labels  map[string]string `json:"labels"`
	Argv    []string          `json:"argv"`
	Cwd     string            `json:"cwd"`
	Screen  string            `json:"screen"`
}

type fakeState struct {
	Next  int         `json:"next"`
	Terms []*fakeTerm `json:"terms"`
}

type fakeCall struct {
	Args []string          `json:"args"`
	Env  map[string]string `json:"env"`
}

func fakeHC(dir string, args []string) int {
	call := fakeCall{Args: args, Env: map[string]string{}}
	for _, k := range []string{"HC_SESSION", "HC_SOCKET", "HC_TERMINAL_ID", "HC_TERMINAL_SOCKET", "HC_SCOPE"} {
		if v, ok := os.LookupEnv(k); ok {
			call.Env[k] = v
		}
	}
	if f, err := os.OpenFile(filepath.Join(dir, "calls.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		json.NewEncoder(f).Encode(call)
		f.Close()
	}
	var st fakeState
	if b, err := os.ReadFile(filepath.Join(dir, "state.json")); err == nil {
		json.Unmarshal(b, &st)
	}
	save := func() {
		b, _ := json.Marshal(st)
		os.WriteFile(filepath.Join(dir, "state.json"), b, 0o600)
	}
	fail := func(code int, kind, msg string) int {
		fmt.Printf(`{"error":{"kind":%q,"message":%q}}`+"\n", kind, msg)
		return code
	}
	out := func(v any) int {
		json.NewEncoder(os.Stdout).Encode(v)
		return 0
	}
	find := func(ref string) *fakeTerm {
		var hit *fakeTerm
		for _, t := range st.Terms {
			if t.Address == ref || (t.Name == ref && (hit == nil || t.State == "live")) {
				hit = t
			}
		}
		return hit
	}
	if len(args) == 0 {
		return fail(2, "usage", "no command")
	}
	// Split flags from positionals; everything after -- is positional.
	cmd, rest := args[0], args[1:]
	flags := map[string][]string{}
	var pos []string
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		switch {
		case a == "--":
			pos = append(pos, rest[i+1:]...)
			i = len(rest)
		case a == "--name" || a == "--label" || a == "--cwd" || a == "--lines":
			flags[a] = append(flags[a], rest[i+1])
			i++
		case strings.HasPrefix(a, "--"):
			flags[a] = append(flags[a], "")
		default:
			pos = append(pos, a)
		}
	}
	switch cmd {
	case "run":
		name := ""
		if n := flags["--name"]; len(n) > 0 {
			name = n[0]
		}
		for _, t := range st.Terms {
			if name != "" && t.Name == name && t.State == "live" {
				return fail(1, "name_taken", "a live terminal is already named "+name)
			}
		}
		t := &fakeTerm{Name: name, State: "live", Labels: map[string]string{}, Argv: pos}
		for _, l := range flags["--label"] {
			k, v, _ := strings.Cut(l, "=")
			t.Labels[k] = v
		}
		c := exec.Command(pos[0], pos[1:]...)
		if cwd := flags["--cwd"]; len(cwd) > 0 {
			c.Dir, t.Cwd = cwd[0], cwd[0]
		}
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := c.Start(); err != nil {
			return fail(1, "spawn", err.Error())
		}
		st.Next++
		t.Address, t.PID = fmt.Sprintf("t%d", st.Next), c.Process.Pid
		st.Terms = append(st.Terms, t)
		save()
		return out(map[string]any{"address": t.Address, "name": t.Name, "state": t.State})
	case "get":
		t := find(pos[0])
		if t == nil {
			return fail(hcNotFound, "not_found", "no terminal "+pos[0])
		}
		return out(t)
	case "ls":
		var want [][2]string
		for _, l := range flags["--label"] {
			k, v, _ := strings.Cut(l, "=")
			want = append(want, [2]string{k, v})
		}
		_, all := flags["--all"]
		list := []map[string]any{}
	next:
		for _, t := range st.Terms {
			for _, kv := range want {
				if t.Labels[kv[0]] != kv[1] {
					continue next
				}
			}
			if all || t.State == "live" {
				list = append(list, map[string]any{"address": t.Address, "name": t.Name, "state": t.State})
			}
		}
		return out(map[string]any{"terminals": list})
	case "send", "keys":
		t := find(pos[0])
		if t == nil {
			return fail(hcNotFound, "not_found", "no terminal "+pos[0])
		}
		if t.State != "live" {
			return fail(11, "finished", t.Address+" has finished")
		}
		if cmd == "send" {
			t.Screen += pos[1] + "\n"
		} else {
			t.Screen += "<" + strings.Join(pos[1:], ",") + ">\n"
		}
		save()
		return out(map[string]any{"status": nil})
	case "read":
		t := find(pos[0])
		if t == nil {
			return fail(hcNotFound, "not_found", "no terminal "+pos[0])
		}
		fmt.Print(t.Screen)
		return 0
	case "kill":
		t := find(pos[0])
		if t == nil {
			return fail(hcNotFound, "not_found", "no terminal "+pos[0])
		}
		if t.State == "live" {
			// Like hc, hang up, then escalate: a test run under a parent
			// that ignores SIGHUP passes that on to the terminal's process.
			start := proc.StartTime(t.PID)
			for _, sig := range []syscall.Signal{syscall.SIGHUP, syscall.SIGKILL} {
				syscall.Kill(-t.PID, sig)
				syscall.Kill(t.PID, sig)
				if proc.WaitGone(t.PID, start, time.Second) {
					break
				}
			}
			t.State = "finished"
		}
		save()
		return out(t)
	case "rm":
		t := find(pos[0])
		if t == nil {
			return fail(hcNotFound, "not_found", "no terminal "+pos[0])
		}
		if t.State == "live" {
			return fail(1, "live", t.Address+" is still running")
		}
		for i, x := range st.Terms {
			if x == t {
				st.Terms = append(st.Terms[:i], st.Terms[i+1:]...)
				break
			}
		}
		save()
		return out(map[string]any{"removed": t.Address})
	}
	return fail(2, "usage", "fake hc does not do "+cmd)
}
