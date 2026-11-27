package lock

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/venkata91/agent-kernel/internal/proc"
)

func TestAcquireRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leader.lock")
	l, err := Acquire(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	o, err := ReadOwner(path)
	if err != nil || o.PID != os.Getpid() || o.PIDStart == "" || o.AcquiredAt != 100 {
		t.Fatalf("owner %+v %v", o, err)
	}
	// flock conflicts between separate open file descriptions, even in one process.
	_, err = Acquire(path, 101)
	var held *HeldError
	if !errors.As(err, &held) || held.Owner.PID != os.Getpid() {
		t.Fatalf("second acquire: %v", err)
	}
	if err := l.Check(); err != nil {
		t.Fatal(err)
	}
	l.Release()
	l2, err := Acquire(path, 102)
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	l2.Release()
}

func TestCheckDetectsReplacedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leader.lock")
	l, err := Acquire(path, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	os.Remove(path)
	if err := l.Check(); err == nil {
		t.Fatal("Check passed after the lock file was removed")
	}
	l2, err := Acquire(path, 2) // a new inode can be locked by someone else
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Release()
	if err := l.Check(); err == nil {
		t.Fatal("Check passed after the lock file was replaced")
	}
}

// The lock must come free when its holder dies, even by SIGKILL.
func TestReleasedOnHolderDeath(t *testing.T) {
	if os.Getenv("AK_LOCK_HELPER") != "" {
		return
	}
	path := filepath.Join(t.TempDir(), "leader.lock")
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperHoldLock$")
	cmd.Env = append(os.Environ(), "AK_LOCK_HELPER="+path)
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || line != "locked\n" {
		t.Fatalf("helper said %q %v", line, err)
	}
	_, err = Acquire(path, 1)
	var held *HeldError
	if !errors.As(err, &held) || held.Owner.PID != cmd.Process.Pid {
		t.Fatalf("acquire while child holds: %v", err)
	}
	start := held.Owner.PIDStart
	cmd.Process.Kill()
	cmd.Wait()
	if !proc.WaitGone(cmd.Process.Pid, start, 5*time.Second) {
		t.Fatal("child did not exit")
	}
	l, err := Acquire(path, 2)
	if err != nil {
		t.Fatalf("acquire after holder died: %v", err)
	}
	l.Release()
}

func TestHelperHoldLock(t *testing.T) {
	path := os.Getenv("AK_LOCK_HELPER")
	if path == "" {
		t.Skip("helper process only")
	}
	if _, err := Acquire(path, 1); err != nil {
		os.Stdout.WriteString("error " + err.Error() + "\n")
		os.Exit(1)
	}
	os.Stdout.WriteString("locked\n")
	time.Sleep(time.Minute)
}
