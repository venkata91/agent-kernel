// Package proc identifies processes by pid plus start time, so a recycled pid
// never passes for the process the kernel launched.
package proc

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// StartTime returns an opaque start-time token for a running pid, or "" if the
// pid is not running (zombies count as not running).
func StartTime(pid int) string {
	if pid <= 0 {
		return ""
	}
	if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		// Fields after the parenthesised command: state is field 3, starttime field 22.
		i := bytes.LastIndexByte(b, ')')
		if i < 0 {
			return ""
		}
		f := strings.Fields(string(b[i+1:]))
		if len(f) < 20 || f[0] == "Z" || f[0] == "X" {
			return ""
		}
		return f[19]
	} else if _, statErr := os.Stat("/proc/self/stat"); statErr == nil {
		return "" // procfs exists, so the pid is gone
	}
	// No procfs (macOS): ask ps.
	out, err := exec.Command("ps", "-o", "stat=,lstart=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	s := strings.TrimSpace(string(out))
	if s == "" || strings.HasPrefix(s, "Z") {
		return ""
	}
	if f := strings.SplitN(s, " ", 2); len(f) == 2 {
		return strings.TrimSpace(f[1])
	}
	return ""
}

// Alive reports whether pid is running with the recorded start time.
func Alive(pid int, start string) bool {
	return start != "" && StartTime(pid) == start
}

// Signal sends sig to pid only if it is still the recorded process.
func Signal(pid int, start string, sig syscall.Signal) error {
	if !Alive(pid, start) {
		return nil
	}
	return syscall.Kill(pid, sig)
}

// WaitGone polls until the recorded process is gone or the timeout passes.
func WaitGone(pid int, start string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if !Alive(pid, start) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// BootID identifies the current boot where the OS exposes one.
func BootID() string {
	if b, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err == nil {
		return strings.TrimSpace(string(b))
	}
	if out, err := exec.Command("sysctl", "-n", "kern.boottime").Output(); err == nil {
		return strings.TrimSpace(string(out))
	}
	return ""
}
