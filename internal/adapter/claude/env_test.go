package claude

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestPassEnv(t *testing.T) {
	pats, bad := PassPatterns("MAIGENT_*, MY_PORT bad-name *X")
	if strings.Join(bad, ",") != "bad-name,*X" {
		t.Fatalf("bad %v", bad)
	}
	environ := []string{
		"ANTHROPIC_BASE_URL=http://proxy", "ANTHROPIC_API_KEY=k=1", "MAIGENT_PORT=9", "MY_PORT=8",
		"MY_PORT2=x", "HOME=/h", "CLAUDE_CODE_USE_BEDROCK=1", "CLAUDECODE=1", "https_proxy=p", "noequals",
		"MAIGENT_A-B=1", // matches MAIGENT_* but is no shell name, so export would fail
	}
	got := PassEnv(environ, pats)
	want := "ANTHROPIC_API_KEY=k=1,ANTHROPIC_BASE_URL=http://proxy,CLAUDE_CODE_USE_BEDROCK=1,MAIGENT_PORT=9,MY_PORT=8,https_proxy=p"
	if strings.Join(got, ",") != want {
		t.Fatalf("got %v", got)
	}
	if n := strings.Join(Names(got), ","); strings.Contains(n, "=") || !strings.HasPrefix(n, "ANTHROPIC_API_KEY,") {
		t.Fatalf("names %q", n)
	}
	dropped := []string{"CLAUDE_CODE_CHILD_SESSION=1", "GIT_DIR=/o", "GIT_INDEX_FILE=/o", "TMUX=/s", "TMUX_PANE=%1", "HC_SESSION=x"}
	if got := PassEnv(dropped, []string{"CLAUDE_*", "GIT_*", "TMUX*", "HC_*"}); len(got) != 0 {
		t.Fatalf("passed what the launch script drops: %v", got)
	}
	if def := PassEnv(environ, DefaultPassEnv); strings.Contains(strings.Join(def, ","), "MAIGENT") {
		t.Fatalf("default list took MAIGENT_*: %v", def)
	}
}

// The export script must reproduce every value exactly in bash, and the
// unset loop must clear inherited names the list covers and nothing else.
func TestEnvScriptsInBash(t *testing.T) {
	env := []string{"ANTHROPIC_API_KEY=it's $HOME `x` \"q\"\nline2", "MY_PORT="}
	pats, _ := PassPatterns("MY_PORT")
	script := unsetScript(pats) + "\n" + string(exportScript(env)) +
		`printf '%s|%s|%s|%s' "$ANTHROPIC_API_KEY" "${MY_PORT-unset}" "${ANTHROPIC_MODEL-unset}" "$KEEP"`
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "ANTHROPIC_MODEL=stale", "MY_PORT=stale", "KEEP=yes"}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if want := "it's $HOME `x` \"q\"\nline2||unset|yes"; string(out) != want {
		t.Fatalf("got %q want %q", out, want)
	}
}

func TestSendEnv(t *testing.T) {
	pipe := filepath.Join(t.TempDir(), envPipe)
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "out")
	cmd := exec.Command("bash", "-c", `sleep 0.2; . "$1" || exit 1; printf %s "$ANTHROPIC_API_KEY" > "$2"`, "x", pipe, out)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := sendEnv(pipe, exportScript([]string{"ANTHROPIC_API_KEY=s3"}), cmd.Process.Pid, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	cmd.Wait()
	if b, _ := os.ReadFile(out); string(b) != "s3" {
		t.Fatalf("got %q", b)
	}

	// A session that dies without opening the pipe must not hang the launch.
	dead := exec.Command("true")
	dead.Start()
	pid := dead.Process.Pid
	go dead.Wait()
	start := time.Now()
	if err := sendEnv(pipe, []byte("x"), pid, 5*time.Second); err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("err %v after %s", err, time.Since(start))
	}

	// Nor must a live session that never opens it.
	live := exec.Command("sleep", "5")
	live.Start()
	defer func() { live.Process.Kill(); live.Wait() }()
	start = time.Now()
	if err := sendEnv(pipe, []byte("x"), live.Process.Pid, 200*time.Millisecond); err == nil ||
		!strings.Contains(err.Error(), "did not read") || time.Since(start) > 3*time.Second {
		t.Fatalf("err %v after %s", err, time.Since(start))
	}

	// A reader that goes away before reading it all fails the send.
	quit := exec.Command("bash", "-c", `exec 3<"$1"; sleep 0.2`, "x", pipe)
	if err := quit.Start(); err != nil {
		t.Fatal(err)
	}
	defer quit.Wait()
	if err := sendEnv(pipe, make([]byte, 1<<20), quit.Process.Pid, 5*time.Second); err == nil {
		t.Fatal("a write nobody read succeeded")
	}
}

// Every variable git names as repository-local is dropped for the worker.
func TestRepoVarsCoverGit(t *testing.T) {
	out, err := exec.Command("git", "rev-parse", "--local-env-vars").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range strings.Fields(string(out)) {
		if !dropped(v) {
			t.Errorf("%s is not dropped", v)
		}
	}
}
