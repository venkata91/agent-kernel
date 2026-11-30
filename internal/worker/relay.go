package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
)

// Kernel is what a run's worker tools and commands call: the store, in the
// supervisor (Local), or the supervisor's broker for the run (Relay).
type Kernel interface {
	Declare(Declaration) (int64, error)
	Propose(Learning) (int64, error)
	ReadMessages() ([]Message, error)
	Hook(kind, harnessEvent, detail string) error
	// Review reports whether the run reviews another lane's change.
	Review() (bool, error)
}

// Local is a Kernel on the store for the run Token belongs to.
type Local struct {
	S     *store.Store
	Token string
	Clock func() int64 // nil is the wall clock
}

func (k Local) now() int64 {
	if k.Clock == nil {
		return time.Now().Unix()
	}
	return k.Clock()
}

func (k Local) Declare(d Declaration) (int64, error) { return Declare(k.S, k.now(), k.Token, d) }
func (k Local) Propose(n Learning) (int64, error)    { return Propose(k.S, k.now(), k.Token, n) }
func (k Local) Hook(kind, ev, detail string) error {
	return Hook(k.S, k.now(), k.Token, kind, ev, detail)
}

func (k Local) ReadMessages() ([]Message, error) {
	ms, err := ReadMessages(k.S, k.now(), k.Token)
	if err != nil {
		return nil, err
	}
	out := []Message{}
	for _, m := range ms {
		out = append(out, Message{Seq: m.Seq, Text: m.Text})
	}
	return out, nil
}

func (k Local) Review() (bool, error) {
	r, err := CurrentRun(k.S.DB, k.Token)
	if err != nil {
		return false, err
	}
	l, err := store.GetLane(k.S.DB, r.LaneID)
	if err != nil {
		return false, err
	}
	return l.Pack == lane.KindReview, nil
}

// SocketName is the broker's socket in a run dir, and EndedName marks a run
// dir whose run has ended (see Broker.End).
const (
	SocketName = "ak.sock"
	EndedName  = "ended"
)

// Relay is a Kernel that sends each call, with the token, to the
// supervisor's broker for the run (see Listen), so a worker's ak never opens
// ak.db.
type Relay struct {
	RunDir, Token string
	// Wait is how long a call keeps trying while it can't reach the
	// supervisor, through a restart say. A call it repeats is deduped like a
	// worker's own repeat, except progress and hooks, which add a duplicate.
	Wait time.Duration
}

const (
	opDeclare = "declare"
	opPropose = "propose"
	opRead    = "read"
	opHook    = "hook"
	opReview  = "review"
)

type request struct {
	Token       string      `json:"token"`
	Op          string      `json:"op"`
	Declaration Declaration `json:"declaration,omitzero"`
	Learning    Learning    `json:"learning,omitzero"`
	Hook        hookReport  `json:"hook,omitzero"`
}

type hookReport struct {
	Kind   string `json:"kind"`
	Event  string `json:"event"`
	Detail string `json:"detail,omitempty"`
}

type response struct {
	Event    int64     `json:"event,omitempty"`
	Messages []Message `json:"messages,omitempty"`
	Review   bool      `json:"review,omitempty"`
	Error    string    `json:"error,omitempty"`
	Stale    bool      `json:"stale,omitempty"`
}

func (k Relay) Declare(d Declaration) (int64, error) {
	resp, err := k.call(request{Op: opDeclare, Declaration: d})
	return resp.Event, err
}

func (k Relay) Propose(n Learning) (int64, error) {
	resp, err := k.call(request{Op: opPropose, Learning: n})
	return resp.Event, err
}

func (k Relay) ReadMessages() ([]Message, error) {
	resp, err := k.call(request{Op: opRead})
	if err != nil {
		return nil, err
	}
	return append([]Message{}, resp.Messages...), nil
}

func (k Relay) Hook(kind, ev, detail string) error {
	_, err := k.call(request{Op: opHook, Hook: hookReport{kind, ev, detail}})
	return err
}

func (k Relay) Review() (bool, error) {
	resp, err := k.call(request{Op: opReview})
	return resp.Review, err
}

func (k Relay) call(req request) (response, error) {
	req.Token = k.Token
	sock := filepath.Join(k.RunDir, SocketName)
	deadline := time.Now().Add(k.Wait)
	for pause := 100 * time.Millisecond; ; pause = min(2*pause, 2*time.Second) {
		resp, err := roundTrip(sock, req)
		switch {
		case err == nil && resp.Stale:
			return resp, ErrStale
		case err == nil && resp.Error != "":
			return resp, errors.New(resp.Error)
		case err == nil:
			return resp, nil
		}
		if _, serr := os.Lstat(filepath.Join(k.RunDir, EndedName)); serr == nil {
			return response{}, ErrStale
		}
		if time.Now().Add(pause).After(deadline) {
			return response{}, fmt.Errorf("can't reach the supervisor (%v); it may be restarting, so try again in a minute", err)
		}
		time.Sleep(pause)
	}
}

// callTimeout bounds one call; the broker's store waits up to 10s for a lock.
const callTimeout = time.Minute

func roundTrip(sock string, req request) (resp response, err error) {
	var c net.Conn
	if err := viaShortPath(sock, func(p string) (err error) {
		c, err = net.DialTimeout("unix", p, 5*time.Second)
		return err
	}); err != nil {
		return resp, err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(callTimeout))
	if err := json.NewEncoder(c).Encode(req); err != nil {
		return resp, err
	}
	err = json.NewDecoder(c).Decode(&resp)
	return resp, err
}

// maxSocketPath is under the size of a socket address's path on Linux (108)
// and macOS (104).
const maxSocketPath = 100

// viaShortPath calls f with a path to file short enough for a socket
// address: file itself, or one through a symlink to its dir in a new temp
// dir, which it removes after.
func viaShortPath(file string, f func(string) error) error {
	if len(file) <= maxSocketPath {
		return f(file)
	}
	tmp, err := os.MkdirTemp("", "ak")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	link := filepath.Join(tmp, "d")
	if err := os.Symlink(filepath.Dir(file), link); err != nil {
		return err
	}
	return f(filepath.Join(link, filepath.Base(file)))
}
