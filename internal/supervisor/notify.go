package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"syscall"
	"time"
)

// notifier runs the configured command once per new attention item, with the
// item as JSON on stdin. One goroutine runs them in order, each with a
// timeout, so a slow or failing command never holds up a tick; when the
// queue is full the item is dropped and logged.
type notifier struct {
	cmd     string
	timeout time.Duration
	logf    func(string, ...any)
	queue   chan Note
}

func startNotifier(cmd string, timeout time.Duration, logf func(string, ...any)) *notifier {
	n := &notifier{cmd: cmd, timeout: timeout, logf: logf, queue: make(chan Note, 64)}
	go func() {
		for note := range n.queue {
			n.run(note)
		}
	}()
	return n
}

func (n *notifier) send(note Note) {
	select {
	case n.queue <- note:
	default:
		n.logf("notify: queue full, dropped attention item %d", note.ID)
	}
}

func (n *notifier) stop() { close(n.queue) }

func (n *notifier) run(note Note) {
	payload, _ := json.Marshal(note)
	ctx, cancel := context.WithTimeout(context.Background(), n.timeout)
	defer cancel()
	c := exec.CommandContext(ctx, "/bin/sh", "-c", n.cmd)
	c.Stdin = bytes.NewReader(append(payload, '\n'))
	// Kill the whole process group on timeout, and stop waiting for output a
	// stray child may still hold open.
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error { return syscall.Kill(-c.Process.Pid, syscall.SIGKILL) }
	c.WaitDelay = time.Second
	if out, err := c.CombinedOutput(); err != nil {
		n.logf("notify: attention item %d: %v: %s", note.ID, err, bytes.TrimSpace(out))
	}
}
