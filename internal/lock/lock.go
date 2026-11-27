// Package lock is the supervisor's leader lock: an OS advisory lock (flock)
// held for the life of the process, plus an owner record (pid, start time,
// boot id, host) for diagnostics. The kernel drops flock locks when the
// holder dies, so there is no stale-lock takeover logic to get wrong.
package lock

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
	"time"

	"github.com/venkata91/agent-kernel/internal/proc"
)

type Owner struct {
	PID        int    `json:"pid"`
	PIDStart   string `json:"pid_start"`
	BootID     string `json:"boot_id"`
	Host       string `json:"host"`
	AcquiredAt int64  `json:"acquired_at"`
}

type Lock struct {
	f     *os.File
	path  string
	Owner Owner
}

// HeldError reports that another process holds the lock.
type HeldError struct {
	Owner *Owner // nil if the record could not be read
}

func (e *HeldError) Error() string {
	if e.Owner == nil {
		return "leader lock is held by another process (owner record unreadable)"
	}
	o := e.Owner
	msg := fmt.Sprintf("leader lock is held by pid %d on %s since %s", o.PID, o.Host,
		time.Unix(o.AcquiredAt, 0).UTC().Format(time.RFC3339))
	if !proc.Alive(o.PID, o.PIDStart) {
		msg += " (that pid is gone or reused, so another process inherited the lock descriptor)"
	}
	return msg
}

// Self returns the owner record for the current process.
func Self(now int64) Owner {
	host, _ := os.Hostname()
	return Owner{PID: os.Getpid(), PIDStart: proc.StartTime(os.Getpid()), BootID: proc.BootID(), Host: host, AcquiredAt: now}
}

// Acquire takes the lock at path without blocking.
func Acquire(path string, now int64) (*Lock, error) {
	// Go opens files close-on-exec, so tmux and worker processes started by
	// the supervisor do not inherit this descriptor (and with it the lock).
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			o, _ := ReadOwner(path)
			return nil, &HeldError{Owner: o}
		}
		return nil, err
	}
	l := &Lock{f: f, path: path, Owner: Self(now)}
	b, _ := json.Marshal(l.Owner)
	if err := f.Truncate(0); err != nil {
		l.Release()
		return nil, err
	}
	if _, err := f.WriteAt(append(b, '\n'), 0); err != nil {
		l.Release()
		return nil, err
	}
	f.Sync()
	return l, nil
}

// ReadOwner reads the owner record of the lock file at path.
func ReadOwner(path string) (*Owner, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	var o Owner
	if err := json.Unmarshal(b, &o); err != nil {
		return nil, err
	}
	return &o, nil
}

// Check verifies the lock is still meaningful: the path still names the file
// this process locked. Deleting or replacing the file would let a second
// supervisor lock a new inode.
func (l *Lock) Check() error {
	if l.f == nil {
		return errors.New("leader lock released")
	}
	held, err := l.f.Stat()
	if err != nil {
		return err
	}
	cur, err := os.Stat(l.path)
	if err != nil {
		return fmt.Errorf("leader lock file: %w", err)
	}
	if !os.SameFile(held, cur) {
		return errors.New("leader lock file was replaced")
	}
	return nil
}

func (l *Lock) Release() error {
	if l.f == nil {
		return nil
	}
	err := l.f.Close() // closing the descriptor drops the flock
	l.f = nil
	return err
}
