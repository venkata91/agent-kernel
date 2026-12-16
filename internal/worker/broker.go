package worker

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/venkata91/agent-kernel/internal/store"
)

// Broker answers a run's relayed calls on SocketName in its run dir, with
// the store, for the run's token only.
type Broker struct {
	l      *net.UnixListener
	runDir string
	k      Local
	wg     sync.WaitGroup
}

// maxRequest bounds a call; a report task's findings ride in one.
const maxRequest = 8 << 20

// Listen starts the broker for the run token belongs to.
func Listen(runDir string, s *store.Store, token string, clock func() int64) (*Broker, error) {
	path := filepath.Join(runDir, SocketName)
	// A supervisor that died leaves its socket, and bind won't replace it. A
	// run dir reused after a launch failed may hold an ended mark.
	for _, f := range []string{path, filepath.Join(runDir, EndedName)} {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	var l *net.UnixListener
	if err := viaShortPath(path, func(p string) (err error) {
		l, err = net.ListenUnix("unix", &net.UnixAddr{Name: p, Net: "unix"})
		return err
	}); err != nil {
		return nil, err
	}
	// Close removes it by its real path; the short one may be gone.
	l.SetUnlinkOnClose(false)
	b := &Broker{l: l, runDir: runDir, k: Local{S: s, Token: token, Clock: clock}}
	b.wg.Add(1)
	go b.accept()
	return b, nil
}

// Close stops taking calls, waits for those in flight, and removes the
// socket.
func (b *Broker) Close() {
	b.l.Close()
	b.wg.Wait()
	os.Remove(filepath.Join(b.runDir, SocketName))
}

// End closes the broker of a run that has ended, and marks the run dir so its
// worker's calls get ErrStale at once rather than wait for a supervisor.
func (b *Broker) End() {
	b.Close()
	os.WriteFile(filepath.Join(b.runDir, EndedName), nil, 0o600)
}

func (b *Broker) accept() {
	defer b.wg.Done()
	for {
		c, err := b.l.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			defer c.Close()
			c.SetDeadline(time.Now().Add(callTimeout))
			var req request
			resp := response{}
			if err := json.NewDecoder(io.LimitReader(c, maxRequest)).Decode(&req); err != nil {
				resp.Error = "bad request: " + err.Error()
			} else {
				resp = b.answer(req)
			}
			json.NewEncoder(c).Encode(resp)
		}()
	}
}

func (b *Broker) answer(req request) (resp response) {
	if subtle.ConstantTimeCompare([]byte(req.Token), []byte(b.k.Token)) != 1 {
		return response{Error: ErrStale.Error(), Stale: true}
	}
	var err error
	switch req.Op {
	case opDeclare:
		resp.Event, err = b.k.Declare(req.Declaration)
	case opPropose:
		resp.Event, err = b.k.Propose(req.Learning)
	case opRule:
		resp.Event, err = b.k.Rule(req.Ruling)
	case opRead:
		resp.Messages, err = b.k.ReadMessages()
	case opReview:
		resp.Role, err = b.k.Role()
		// An ak from before roles reads only this.
		resp.Review = resp.Role.Review
	case opHook:
		h := req.Hook
		if err = b.k.Hook(h.Kind, h.Event, h.Detail); err != nil && !errors.Is(err, ErrStale) {
			b.hookError(h.Event, err)
		}
	default:
		err = fmt.Errorf("unknown call %q", req.Op)
	}
	if err != nil {
		resp = response{Error: err.Error(), Stale: errors.Is(err, ErrStale)}
	}
	return resp
}

// hookError notes a hook report the store refused in the run dir, since the
// harness ignores what its hook says.
func (b *Broker) hookError(event string, err error) {
	f, ferr := os.OpenFile(filepath.Join(b.runDir, "hook-errors.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if ferr != nil {
		return
	}
	fmt.Fprintf(f, "%s %s: %v\n", time.Now().Format(time.RFC3339), event, err)
	f.Close()
}
