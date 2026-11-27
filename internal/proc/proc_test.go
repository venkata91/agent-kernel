package proc

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestStartTimeAndAlive(t *testing.T) {
	me := os.Getpid()
	st := StartTime(me)
	if st == "" || !Alive(me, st) {
		t.Fatalf("self start time %q", st)
	}
	if Alive(me, st+"0") {
		t.Fatal("a different start time must not match (pid reuse)")
	}
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	cst := StartTime(pid)
	if !Alive(pid, cst) {
		t.Fatal("child not alive")
	}
	cmd.Process.Kill()
	cmd.Wait()
	if !WaitGone(pid, cst, 2*time.Second) {
		t.Fatal("child still alive after kill")
	}
	if Alive(0, "") {
		t.Fatal("pid 0 alive")
	}
}
