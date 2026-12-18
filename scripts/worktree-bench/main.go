// Command worktree-bench times how long a WorktreeProvider takes to hand a
// lane its worktree in a given repo, and to take it back, so providers can be
// compared on the same checkout. It is not run in CI.
//
// Each run acquires a worktree on a new branch ak-bench/<pid>-<n> in a
// temporary directory, then releases it with force, which removes the
// worktree and deletes the branch. By default the branch starts at
// origin/<base> as it is now and nothing is fetched, so the checkout's refs
// are left alone and only the checkout itself is timed. With -fetch each run
// also fetches origin <base> first, as a new lane does.
//
//	go run ./scripts/worktree-bench -repo /path/to/checkout -runs 3
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/venkata91/agent-kernel/internal/devlane"
)

func main() {
	repo := flag.String("repo", "", "the checkout to make worktrees of (required)")
	base := flag.String("base", "", "the base branch (default: origin's default branch)")
	runs := flag.Int("runs", 3, "how many worktrees to make, one after another")
	fetch := flag.Bool("fetch", false, "fetch origin <base> in each run, as a new lane does")
	flag.Parse()
	if *repo == "" || *runs < 1 {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(*repo, *base, *runs, *fetch); err != nil {
		fmt.Fprintln(os.Stderr, "worktree-bench:", err)
		os.Exit(1)
	}
}

func run(repo, base string, runs int, fetch bool) error {
	repo, err := devlane.RepoRoot(repo)
	if err != nil {
		return err
	}
	if base == "" {
		base = devlane.DefaultBranch(repo)
	}
	// As a lane's base is checked: with -fetch it goes to git fetch, where
	// a refspec would write a ref of its own choosing.
	if !devlane.ValidBranch(base) {
		return fmt.Errorf("-base %q is not a branch name", base)
	}
	start := ""
	if !fetch {
		out, err := exec.Command("git", "-C", repo, "rev-parse", "--verify", "origin/"+base+"^{commit}").Output()
		if err != nil {
			return fmt.Errorf("no origin/%s in %s: %v", base, repo, err)
		}
		start = strings.TrimSpace(string(out))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	tmp, err := os.MkdirTemp("", "worktree-bench-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)

	p := devlane.ProviderFor(nil)
	fmt.Printf("provider %s, repo %s, base %s, fetch %v\n", p.Name(), repo, base, fetch)
	var acquires, releases []time.Duration
	id := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	for i := 1; i <= runs; i++ {
		req := devlane.Acquire{Lane: fmt.Sprintf("bench%d", i), Repo: repo, Dir: filepath.Join(tmp, fmt.Sprint(i)),
			Branch: fmt.Sprintf("ak-bench/%s-%d", id, i), Base: base, Start: start}
		acquire, release, steps, err := once(ctx, p, req)
		if err != nil {
			return fmt.Errorf("run %d: %v", i, err)
		}
		acquires, releases = append(acquires, acquire), append(releases, release)
		fmt.Printf("run %d: acquire %s (%s), release %s\n", i, round(acquire), strings.Join(steps, ", "), round(release))
	}
	fmt.Printf("median: acquire %s, release %s\n", round(median(acquires)), round(median(releases)))
	return nil
}

// once acquires req's worktree and releases it, timing both. req.Branch
// must not exist yet, so the release deletes only a branch this run made.
func once(ctx context.Context, p devlane.WorktreeProvider, req devlane.Acquire) (acquire, release time.Duration, steps []string, err error) {
	if hasBranch(req.Repo, req.Branch) {
		return 0, 0, nil, fmt.Errorf("branch %s already exists, and the benchmark only uses branches it makes", req.Branch)
	}
	req.Step = func(name string) func(error) {
		began := time.Now()
		return func(error) { steps = append(steps, fmt.Sprintf("%s %s", name, round(time.Since(began)))) }
	}
	began := time.Now()
	lease, err := p.Acquire(ctx, req)
	acquire = time.Since(began)
	if err != nil {
		// git removes a half-made worktree. The branch is this run's if it
		// exists now, since it didn't before.
		if hasBranch(req.Repo, req.Branch) {
			lease = devlane.Lease{Provider: p.Name(), Repo: req.Repo, Dir: req.Dir, Branch: req.Branch}
			if rerr := p.Release(context.Background(), lease, true); rerr != nil {
				err = fmt.Errorf("%v, and cleaning up failed: %v", err, rerr)
			}
		}
		return 0, 0, nil, fmt.Errorf("acquire: %v", err)
	}
	began = time.Now()
	if err := p.Release(context.Background(), lease, true); err != nil {
		return 0, 0, nil, fmt.Errorf("release: %v", err)
	}
	return acquire, time.Since(began), steps, nil
}

func hasBranch(repo, branch string) bool {
	return exec.Command("git", "-C", repo, "show-ref", "--verify", "--quiet", "refs/heads/"+branch).Run() == nil
}

func median(ds []time.Duration) time.Duration {
	ds = slices.Clone(ds)
	slices.Sort(ds)
	n := len(ds)
	if n%2 == 0 {
		return (ds[n/2-1] + ds[n/2]) / 2
	}
	return ds[n/2]
}

func round(d time.Duration) time.Duration { return d.Round(10 * time.Millisecond) }
