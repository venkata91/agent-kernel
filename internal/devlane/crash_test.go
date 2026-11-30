package devlane

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/venkata91/agent-kernel/internal/store"
)

// crashWrapper stands in for git or gh in a delivering child process. It
// counts the child's own calls (not those of fake-gh's git) and SIGKILLs the
// child just before or just after call number $CRASH_AT. configOff's listing
// changes nothing, so a crash around it is one before the call it's for.
const crashWrapper = `#!/bin/sh
real='%s'
mine=
[ "$PPID" = "$CRASH_PID" ] && mine=1
case " $* " in *" config -z --get-regexp "*) mine= ;; esac
if [ -n "$mine" ]; then
  n=$(( $(cat "$CRASH_COUNT" 2>/dev/null || echo 0) + 1 ))
  echo "$n" > "$CRASH_COUNT"
  echo "$n ${real##*/} $(printf '%%s' "$*" | head -n1)" >> "$CRASH_COUNT.log"
  if [ "$n" = "$CRASH_AT" ] && [ "$CRASH_WHEN" = before ]; then kill -9 "$PPID"; exit 1; fi
fi
"$real" "$@"
rc=$?
if [ -n "$mine" ] && [ "$n" = "$CRASH_AT" ] && [ "$CRASH_WHEN" = after ]; then kill -9 "$PPID"; fi
exit $rc
`

// TestDeliverCrashChild is the delivering process that crashTrial kills.
func TestDeliverCrashChild(t *testing.T) {
	db := os.Getenv("AK_CRASH_DB")
	if db == "" {
		t.Skip("helper process only")
	}
	os.Setenv("CRASH_PID", strconv.Itoa(os.Getpid()))
	s, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	l, err := store.GetLane(s.DB, os.Getenv("AK_CRASH_LANE"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Deliver(t.Context(), s, 10, l, GH{Bin: os.Getenv("AK_CRASH_GH")}, "summary"); err != nil {
		t.Fatal(err)
	}
}

// Delivery survives a SIGKILL at every external call: before and after each
// git and gh command the delivering process runs, including after the push
// lands but before its effect row is done, and after the PR is created but
// before its row is. A restart from the same store pushes each commit to
// origin once, never opens a second PR, and ends with origin and the PR at
// HEAD.
func TestDeliverCrashAtEveryStep(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the delivery in a child process once per crash point")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	scenarios := []struct {
		name string
		// prepare commits in wt and returns how many pushes origin has had
		// for the branch before the crashing delivery.
		prepare func(t *testing.T, s *store.Store, l *store.Lane, gh GH) int
	}{
		{"first delivery", func(t *testing.T, s *store.Store, l *store.Lane, gh GH) int {
			commit(t, l.Worktree, "a.txt", "a")
			return 0
		}},
		{"follow-up commit", func(t *testing.T, s *store.Store, l *store.Lane, gh GH) int {
			commit(t, l.Worktree, "a.txt", "a")
			if _, err := Deliver(t.Context(), s, 1, l, gh, ""); err != nil {
				t.Fatal(err)
			}
			commit(t, l.Worktree, "b.txt", "b")
			return 1
		}},
		{"amended commit", func(t *testing.T, s *store.Store, l *store.Lane, gh GH) int {
			commit(t, l.Worktree, "a.txt", "a")
			if _, err := Deliver(t.Context(), s, 1, l, gh, ""); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(l.Worktree, "a.txt"), "a2")
			must(t, l.Worktree, "commit", "-qa", "--amend", "-m", "amended")
			return 1
		}},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			points := 0
			for at := 1; ; at++ {
				killed := 0
				for _, when := range []string{"before", "after"} {
					if crashTrial(t, sc.prepare, at, when) {
						killed++
						points++
					}
				}
				if killed == 0 {
					break
				}
			}
			// Precheck's fetch and HEAD, the push's ls-remote, push and
			// ls-remote, gh pr list, and more for a first PR.
			if points < 10 {
				t.Fatalf("only %d crash points; the wrappers are not counting the delivery's calls", points)
			}
		})
	}
}

// crashTrial delivers a fresh lane in a child process that is SIGKILLed
// before or after its call number at, then restarts delivery in this process
// and checks the outcome. It reports whether the child was killed; past the
// last call it delivers and exits normally.
func crashTrial(t *testing.T, prepare func(*testing.T, *store.Store, *store.Lane, GH) int, at int, when string) bool {
	t.Helper()
	f := newFixture(t)
	fakeGH, err := filepath.Abs("../../demo/fake-gh")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_GH_DIR", filepath.Join(f.tmp, "gh"))
	pushLog := filepath.Join(f.tmp, "pushes")
	write(t, filepath.Join(f.origin, "hooks", "post-receive"), "#!/bin/sh\ncat >> "+pushLog+"\n")
	if err := os.Chmod(filepath.Join(f.origin, "hooks", "post-receive"), 0o755); err != nil {
		t.Fatal(err)
	}
	wrappers := filepath.Join(f.tmp, "wrap")
	os.Mkdir(wrappers, 0o755)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	for name, real := range map[string]string{"git": realGit, "gh": fakeGH} {
		write(t, filepath.Join(wrappers, name), fmt.Sprintf(crashWrapper, real))
		os.Chmod(filepath.Join(wrappers, name), 0o755)
	}

	db := filepath.Join(f.tmp, "ak.db")
	s, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	wt := f.worktree(t, "c")
	l := f.newLane(t, s, "c", wt)
	gh := GH{Bin: fakeGH}
	before := prepare(t, s, l, gh)
	s.Close()
	head := must(t, wt, "rev-parse", "HEAD")

	child := exec.Command(os.Args[0], "-test.run=^TestDeliverCrashChild$", "-test.count=1")
	child.Env = append(os.Environ(), "AK_CRASH_DB="+db, "AK_CRASH_LANE=c", "AK_CRASH_GH="+filepath.Join(wrappers, "gh"),
		"CRASH_AT="+strconv.Itoa(at), "CRASH_WHEN="+when, "CRASH_COUNT="+filepath.Join(f.tmp, "count"),
		"PATH="+wrappers+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := child.CombinedOutput()
	killed := false
	if ee, ok := err.(*exec.ExitError); ok {
		ws, _ := ee.Sys().(syscall.WaitStatus)
		killed = ws.Signaled() && ws.Signal() == syscall.SIGKILL
	}
	if err != nil && !killed {
		t.Fatalf("crash %s call %d: child failed without being killed: %v\n%s", when, at, err, out)
	}
	calls, _ := os.ReadFile(filepath.Join(f.tmp, "count.log"))
	where := fmt.Sprintf("crash %s call %d", when, at)
	if killed {
		where = fmt.Sprintf("crash %s call %d (%s)", when, at, lastCall(string(calls)))
	}

	// Restart: a new process opens the same store and delivers again, twice
	// to show the second is a no-op.
	s, err = store.Open(db)
	if err != nil {
		t.Fatalf("%s: reopen store: %v", where, err)
	}
	defer s.Close()
	for i := range 2 {
		l, err := store.GetLane(s.DB, "c")
		if err != nil {
			t.Fatal(err)
		}
		d, err := Deliver(t.Context(), s, int64(20+i), l, gh, "summary")
		if err != nil || d.Reject.Feedback != "" || d.Head != head || d.PRURL != "https://example.invalid/pull/1" {
			t.Fatalf("%s: restart %d: %+v %v\ncalls:\n%s", where, i, d, err, calls)
		}
	}

	if got := must(t, f.origin, "rev-parse", "refs/heads/ak/c"); got != head {
		t.Fatalf("%s: origin has %s, want HEAD %s", where, got, head)
	}
	pushes, _ := os.ReadFile(pushLog)
	var branchPushes []string
	for _, line := range strings.Split(strings.TrimSpace(string(pushes)), "\n") {
		if strings.HasSuffix(line, " refs/heads/ak/c") {
			branchPushes = append(branchPushes, line)
		}
	}
	if len(branchPushes) != before+1 || strings.Fields(branchPushes[before])[1] != head {
		t.Fatalf("%s: want %d push(es) to ak/c ending at %s, got:\n%s\ncalls:\n%s", where, before+1, head, pushes, calls)
	}
	ghCalls, _ := os.ReadFile(filepath.Join(f.tmp, "gh", "calls.log"))
	if n := strings.Count(string(ghCalls), "pr create"); n != 1 {
		t.Fatalf("%s: gh pr create ran %d times:\n%s", where, n, ghCalls)
	}
	prs, _ := filepath.Glob(filepath.Join(f.tmp, "gh", "prs", "ak_c"))
	if len(prs) != 1 {
		t.Fatalf("%s: %d PRs for ak/c", where, len(prs))
	}
	effs, err := store.LaneEffects(s.DB, "c")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range effs {
		if e.Status != "done" {
			t.Fatalf("%s: effect %+v not done after restart", where, e)
		}
	}
	if killed {
		t.Logf("%s: restart delivered once", where)
	}
	return killed
}

func lastCall(log string) string {
	lines := strings.Split(strings.TrimSpace(log), "\n")
	return lines[len(lines)-1]
}
