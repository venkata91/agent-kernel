// Package proc identifies processes by pid plus start time, so a recycled pid
// never passes for the process the kernel launched.
package proc

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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

// P is a running process a scan found.
type P struct {
	PID   int
	Start string
	Cmd   string // its name, which the process sets itself; String quotes it
}

func (p P) String() string { return fmt.Sprintf("pid %d %q", p.PID, p.Cmd) }

// scan returns running processes, other than this one, that match. It reads
// procfs, so without one (macOS) it finds nothing.
func scan(match func(dir string) bool) []P {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	self := os.Getpid()
	var out []P
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}
		dir := "/proc/" + e.Name()
		if !match(dir) {
			continue
		}
		if start := StartTime(pid); start != "" {
			comm, _ := os.ReadFile(dir + "/comm")
			out = append(out, P{PID: pid, Start: start, Cmd: strings.TrimSpace(string(comm))})
		}
	}
	return out
}

// WithEnv finds processes started with key set to one of vals. The
// environment survives setsid, nohup and cd, so this finds processes that
// left their starter's process group or directory. Only what a process had
// at exec counts, and other users' processes can't be read.
func WithEnv(key string, vals ...string) []P {
	want := map[string]bool{}
	for _, v := range vals {
		if v != "" {
			want[key+"="+v] = true
		}
	}
	if len(want) == 0 {
		return nil
	}
	return scan(func(dir string) bool {
		b, err := os.ReadFile(dir + "/environ")
		if err != nil {
			return false
		}
		for _, kv := range bytes.Split(b, []byte{0}) {
			if want[string(kv)] {
				return true
			}
		}
		return false
	})
}

// InDir finds processes whose working directory is dir or below it.
func InDir(dir string) []P {
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil // a directory that isn't there holds no process
	}
	return scan(func(p string) bool {
		cwd, err := os.Readlink(p + "/cwd")
		return err == nil && (cwd == root || strings.HasPrefix(cwd, root+"/"))
	})
}

// Kill ends the processes find returns: SIGTERM, then SIGKILL after step. It
// calls find again on every poll, so a child forked meanwhile gets the
// signal too, and returns whatever is still running at the end. Whatever a
// poll finds is signalled before any deadline is checked, and a phase ends
// only after a poll that found nothing new, so a slow scan (a loaded host)
// can't run out the clock before a process gets its signal. Both phases
// share a budget of two steps, so a phase that keeps finding new processes
// can't make Kill block longer than that and a poll or two.
func Kill(find func() []P, step time.Duration) []P {
	step = max(step, 200*time.Millisecond)
	deadline := time.Now().Add(2 * step)
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		sent := map[P]bool{}
		end := time.Now().Add(step)
		if end.After(deadline) {
			end = deadline
		}
		for {
			ps := find()
			if len(ps) == 0 {
				return nil
			}
			fresh := false
			for _, p := range ps {
				if !sent[p] {
					Signal(p.PID, p.Start, sig)
					sent[p] = true
					fresh = true
				}
			}
			if now := time.Now(); now.After(deadline) || !fresh && now.After(end) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	return find()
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
