package proc

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// start runs cmd in a session of its own and waits until it has exec'd sleep.
func start(t *testing.T, cmd *exec.Cmd) int {
	t.Helper()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go cmd.Wait()
	t.Cleanup(func() { cmd.Process.Kill() })
	pid := cmd.Process.Pid
	for i := 0; i < 200; i++ {
		if b, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/comm"); strings.TrimSpace(string(b)) == "sleep" {
			return pid
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("pid %d never ran sleep", pid)
	return 0
}

func pids(ps []P) []int {
	out := make([]int, len(ps))
	for i, p := range ps {
		out[i] = p.PID
	}
	slices.Sort(out)
	return out
}

func TestScanAndKill(t *testing.T) {
	if _, err := os.Stat("/proc/self/environ"); err != nil {
		t.Skip("needs procfs")
	}
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	os.Mkdir(sub, 0o755)

	// Unique per test process: WithEnv sees every process the user owns,
	// including another go test's.
	yes, other := "yes-"+strconv.Itoa(os.Getpid()), "other-"+strconv.Itoa(os.Getpid())
	tagged := exec.Command("sleep", "600")
	tagged.Env = append(os.Environ(), "AK_TEST_TAG="+yes)
	a := start(t, tagged)
	// Ignores SIGTERM, so only the SIGKILL ends it.
	stubborn := exec.Command("sh", "-c", `trap "" TERM; exec sleep 600`)
	stubborn.Env = append(os.Environ(), "AK_TEST_TAG="+other)
	b := start(t, stubborn)
	inSub := exec.Command("sleep", "600")
	inSub.Dir = sub
	c := start(t, inSub)

	if got, want := pids(WithEnv("AK_TEST_TAG", yes, other)), pids([]P{{PID: a}, {PID: b}}); !slices.Equal(got, want) {
		t.Fatalf("WithEnv %v, want %v", got, want)
	}
	if got := WithEnv("AK_TEST_TAG", yes[:len(yes)-1]); len(got) != 0 {
		t.Fatalf("a prefix matched: %v", got)
	}
	if got := WithEnv("AK_TEST_TAG", ""); len(got) != 0 {
		t.Fatalf("an empty value matched: %v", got)
	}
	if got := InDir(dir); len(got) != 1 || got[0].PID != c || got[0].Cmd != "sleep" {
		t.Fatalf("InDir %v, want pid %d", got, c)
	}
	if got := InDir(dir + "-not"); len(got) != 0 {
		t.Fatalf("a sibling matched: %v", got)
	}

	if left := Kill(func() []P { return WithEnv("AK_TEST_TAG", yes, other) }, 200*time.Millisecond); len(left) != 0 {
		t.Fatalf("survived: %v", left)
	}
	if StartTime(a) != "" || StartTime(b) != "" || StartTime(c) == "" {
		t.Fatal("Kill ended the wrong processes")
	}
}

// A scan slower than the step (a loaded host) still signals what it found.
func TestKillWithSlowScan(t *testing.T) {
	if _, err := os.Stat("/proc/self/environ"); err != nil {
		t.Skip("needs procfs")
	}
	tag := "slow-" + strconv.Itoa(os.Getpid())
	stubborn := exec.Command("sh", "-c", `trap "" TERM; exec sleep 600`)
	stubborn.Env = append(os.Environ(), "AK_TEST_TAG="+tag)
	pid := start(t, stubborn)
	find := func() []P {
		time.Sleep(300 * time.Millisecond)
		return WithEnv("AK_TEST_TAG", tag)
	}
	if left := Kill(find, 200*time.Millisecond); len(left) != 0 {
		t.Fatalf("survived: %v", left)
	}
	if StartTime(pid) != "" {
		t.Fatalf("pid %d still running", pid)
	}
}

// A scan that finds a new process on every poll can't stretch Kill past its
// budget of two steps.
func TestKillKeepsItsBudget(t *testing.T) {
	n := 0
	find := func() []P {
		n++
		// A pid past pid_max has no start time, so it is never signalled.
		return []P{{PID: 1 << 30, Start: "fake-" + strconv.Itoa(n)}}
	}
	start := time.Now()
	Kill(find, 200*time.Millisecond)
	if d := time.Since(start); d > 700*time.Millisecond {
		t.Fatalf("Kill took %v, want about 400ms", d)
	}
}
