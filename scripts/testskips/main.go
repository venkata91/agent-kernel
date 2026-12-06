// Command testskips reads `go test -json` on stdin, prints the package
// results and the output of failed tests, lists every skipped test with its
// reason, and exits 1 when a test failed or skipped without being on the
// allowlist. Without it a test that stops running (git-lfs missing, an old
// git) looks the same as one that passes.
//
// Allowlist lines are "<package> <test>", the package relative to the module
// (internal/devlane) and the test as go test names it (TestX or TestX/sub).
// Blank lines and lines starting with # are ignored.
//
//	set -o pipefail; go test -json ./... | go run ./scripts/testskips -allow .github/expected-skips
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

type event struct {
	Action     string
	Package    string
	ImportPath string
	Test       string
	Output     string
}

type key struct{ pkg, test string }

func main() {
	allowPath := flag.String("allow", "", "file listing the tests allowed to skip")
	module := flag.String("module", "github.com/venkata91/agent-kernel", "module path stripped from package names")
	flag.Parse()
	allow := map[key]bool{}
	if *allowPath != "" {
		b, err := os.ReadFile(*allowPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		if allow, err = parseAllow(string(b)); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", *allowPath, err)
			os.Exit(2)
		}
	}
	os.Exit(run(os.Stdin, os.Stdout, allow, *module))
}

func parseAllow(s string) (map[key]bool, error) {
	allow := map[key]bool{}
	for i, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 2 {
			return nil, fmt.Errorf("line %d: want \"<package> <test>\", got %q", i+1, line)
		}
		allow[key{f[0], f[1]}] = true
	}
	return allow, nil
}

func run(in io.Reader, out io.Writer, allow map[key]bool, module string) int {
	short := func(pkg string) string {
		if pkg == module {
			return "."
		}
		return strings.TrimPrefix(pkg, module+"/")
	}
	logs := map[key][]string{}
	skips := map[key]string{}
	failed := false
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		line := sc.Bytes()
		var e event
		if json.Unmarshal(line, &e) != nil || e.Action == "" {
			// go test writes some errors (a package that doesn't build) as
			// plain text.
			fmt.Fprintln(out, string(line))
			continue
		}
		k := key{short(e.Package), e.Test}
		switch e.Action {
		case "build-output":
			fmt.Fprint(out, e.Output)
		case "build-fail":
			failed = true
		case "output":
			if e.Test == "" {
				if e.Output != "PASS\n" {
					fmt.Fprint(out, e.Output)
				}
			} else {
				logs[k] = append(logs[k], e.Output)
			}
		case "fail":
			failed = true
			if e.Test != "" {
				fmt.Fprint(out, strings.Join(logs[k], ""))
				delete(logs, k)
				break
			}
			var open []key
			for lk := range logs {
				if lk.pkg == k.pkg {
					open = append(open, lk)
				}
			}
			sort.Slice(open, func(i, j int) bool { return open[i].test < open[j].test })
			for _, lk := range open {
				fmt.Fprint(out, strings.Join(logs[lk], ""))
				delete(logs, lk)
			}
		case "skip":
			if e.Test != "" {
				skips[k] = reason(logs[k])
			}
			delete(logs, k)
		case "pass":
			delete(logs, k)
		}
	}
	if err := sc.Err(); err != nil {
		fmt.Fprintln(out, "reading go test output:", err)
		return 1
	}

	keys := make([]key, 0, len(skips))
	for k := range skips {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].pkg != keys[j].pkg {
			return keys[i].pkg < keys[j].pkg
		}
		return keys[i].test < keys[j].test
	})
	var unexpected []key
	fmt.Fprintf(out, "\n%d skipped tests:\n", len(keys))
	for _, k := range keys {
		mark := "allowed   "
		if !allow[k] {
			mark = "UNEXPECTED"
			unexpected = append(unexpected, k)
		}
		fmt.Fprintf(out, "  %s %s %s: %s\n", mark, k.pkg, k.test, skips[k])
	}
	if len(unexpected) > 0 {
		fmt.Fprintf(out, "\n%d tests skipped without being in the allowlist. Make them run here, or add them to the allowlist if skipping is expected.\n", len(unexpected))
		return 1
	}
	if failed {
		return 1
	}
	return 0
}

// reason is the skip message: what the test logged, minus go test's own
// framing lines.
func reason(lines []string) string {
	var parts []string
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "=== ") || strings.HasPrefix(t, "--- SKIP") {
			continue
		}
		parts = append(parts, t)
	}
	return strings.Join(parts, " ")
}
