package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/captain"
	"github.com/venkata91/agent-kernel/internal/proc"
)

// rpc is a raw JSON-RPC client for `ak mcp-captain` over stdio, as Claude Code
// and Copilot CLI speak it: one JSON message per line.
type rpc struct {
	t    *testing.T
	cmd  *exec.Cmd
	in   io.WriteCloser
	out  *bufio.Scanner
	next int
}

func startCaptain(t *testing.T, d *demo, args ...string) *rpc {
	t.Helper()
	cmd := exec.Command(d.bin, append([]string{"mcp-captain"}, args...)...)
	cmd.Env, cmd.Dir = d.env, d.repo
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	var stderr syncBuf
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close() // EOF on stdin ends the server
		cmd.Wait()
		if t.Failed() {
			t.Logf("mcp-captain stderr:\n%s", stderr.String())
		}
	})
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	r := &rpc{t: t, cmd: cmd, in: in, out: sc}
	init := r.request("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "smoke", "version": "0"}})
	if !strings.Contains(string(init), `"agent-kernel"`) || !strings.Contains(string(init), `"instructions"`) {
		t.Fatalf("initialize: %s", init)
	}
	r.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	return r
}

func (r *rpc) send(msg map[string]any) {
	r.t.Helper()
	b, _ := json.Marshal(msg)
	if _, err := r.in.Write(append(b, '\n')); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rpc) request(method string, params any) json.RawMessage {
	r.t.Helper()
	r.next++
	id := r.next
	r.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	for r.out.Scan() {
		var m struct {
			ID     *int            `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(r.out.Bytes(), &m); err != nil {
			r.t.Fatalf("bad line %q: %v", r.out.Text(), err)
		}
		if m.ID == nil || *m.ID != id {
			continue // a notification or a server request
		}
		if m.Error != nil {
			r.t.Fatalf("%s: %s", method, m.Error)
		}
		return m.Result
	}
	r.t.Fatalf("%s: server closed stdout: %v", method, r.out.Err())
	return nil
}

func (r *rpc) tool(name string, args map[string]any) (string, bool) {
	r.t.Helper()
	var res struct {
		Content []struct{ Text string } `json:"content"`
		IsError bool                    `json:"isError"`
	}
	if err := json.Unmarshal(r.request("tools/call", map[string]any{"name": name, "arguments": args}), &res); err != nil {
		r.t.Fatal(err)
	}
	return res.Content[0].Text, res.IsError
}

// TestCaptainMCPStdio drives the real binary's captain server over stdio. The
// first tool call starts a detached supervisor; a second server on the same
// home finds it and starts no other.
func TestCaptainMCPStdio(t *testing.T) {
	needTmux(t)
	d := newDemo(t)
	t.Cleanup(func() {
		if o := captain.Leader(d.home); o != nil {
			if err := proc.Signal(o.PID, o.PIDStart, syscall.SIGTERM); err != nil {
				t.Error(err)
			}
			if !proc.WaitGone(o.PID, o.PIDStart, 5*time.Second) {
				t.Errorf("supervisor pid %d survived cleanup", o.PID)
			}
		}
	})
	r := startCaptain(t, d)

	var list struct{ Tools []struct{ Name string } }
	json.Unmarshal(r.request("tools/list", map[string]any{}), &list)
	if len(list.Tools) != 35 {
		t.Fatalf("%d tools: %+v", len(list.Tools), list.Tools)
	}
	if out, isErr := r.tool("check_setup", nil); isErr || !strings.Contains(out, "ok    worker login") ||
		!strings.Contains(out, "submit_task is ready") {
		t.Fatalf("check_setup: %v\n%s", isErr, out)
	}

	out, isErr := r.tool("submit_task", map[string]any{"repo": ".", "task": "Add a greeting file"})
	if isErr || !strings.Contains(out, "started one in the background") || !strings.Contains(out, "queued lane") ||
		!strings.Contains(out, d.repo) {
		t.Fatalf("submit_task: %v\n%s", isErr, out)
	}
	leader := captain.Leader(d.home)
	if leader == nil {
		t.Fatal("no supervisor after submit_task")
	}

	// wait_attention blocks until the PR is ready.
	if out, _ = r.tool("wait_attention", map[string]any{"timeout_seconds": 60}); !strings.Contains(out, "https://example.invalid/pull/1") {
		t.Fatalf("no PR from wait_attention:\n%s\nsupervise.log:\n%s", out, d.run("cat", d.home+"/supervise.log"))
	}
	if out, _ = r.tool("wait_attention", map[string]any{"timeout_seconds": 1}); !strings.Contains(out, "nothing new in 1s") {
		t.Fatalf("the PR came back:\n%s", out)
	}

	r2 := startCaptain(t, d)
	out, _ = r2.tool("list_lanes", nil)
	if !strings.Contains(out, fmt.Sprintf("supervisor: running (pid %d)", leader.PID)) || !strings.Contains(out, "  following") {
		t.Fatalf("second server: %s", out)
	}
}

// TestCaptainMCPBackend checks that a supervisor the captain server starts
// gets its -session-backend and AK_MAX_LIVE. The hc binary is /bin/false and
// no run starts, so no hc core is ever contacted.
func TestCaptainMCPBackend(t *testing.T) {
	d := newDemo(t)
	d.env = append(d.env, "AK_HC=/bin/false", "AK_HC_SESSION=ak-mcp-test", "AK_HC_SOCKET="+d.tmp+"/none.sock", "AK_MAX_LIVE=5")
	t.Cleanup(func() {
		if o := captain.Leader(d.home); o != nil {
			syscall.Kill(o.PID, syscall.SIGTERM)
		}
	})
	r := startCaptain(t, d, "-session-backend", "hc")
	if out, _ := r.tool("needs_attention", nil); !strings.Contains(out, "started one in the background") {
		t.Fatalf("needs_attention:\n%s", out)
	}
	// The server returns once the supervisor holds the lock, before it logs
	// where it runs.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		log := d.run("cat", d.home+"/supervise.log")
		if strings.Contains(log, "(hc session ak-mcp-test), up to 5 live lanes") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("supervisor not on hc:\n%s", log)
		}
	}
}
