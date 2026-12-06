package main

import (
	"strings"
	"testing"
)

const mod = "example.com/m"

func ev(action, pkg, test, output string) string {
	s := `{"Action":"` + action + `","Package":"` + mod + "/" + pkg + `"`
	if test != "" {
		s += `,"Test":"` + test + `"`
	}
	if output != "" {
		s += `,"Output":` + quote(output)
	}
	return s + "}\n"
}

func quote(s string) string {
	return `"` + strings.NewReplacer(`"`, `\"`, "\n", `\n`, "\t", `\t`).Replace(s) + `"`
}

func TestRun(t *testing.T) {
	skipLFS := ev("run", "p", "TestLFS", "") +
		ev("output", "p", "TestLFS", "=== RUN   TestLFS\n") +
		ev("output", "p", "TestLFS", "    lfs_test.go:21: git-lfs not installed\n") +
		ev("output", "p", "TestLFS", "--- SKIP: TestLFS (0.00s)\n") +
		ev("skip", "p", "TestLFS", "")
	pass := ev("output", "p", "TestOK", "=== RUN   TestOK\nchatter\n") + ev("pass", "p", "TestOK", "")
	pkgOK := ev("output", "p", "", "ok  \texample.com/m/p\t0.1s\n") + ev("pass", "p", "", "")
	for _, c := range []struct {
		name, in, allow string
		code            int
		want, notWant   []string
	}{
		{name: "clean", in: pass + pkgOK, code: 0, want: []string{"ok  \texample.com/m/p", "0 skipped tests"}, notWant: []string{"chatter"}},
		{name: "unexpected skip", in: skipLFS + pass + pkgOK, code: 1,
			want: []string{"UNEXPECTED p TestLFS: lfs_test.go:21: git-lfs not installed", "1 tests skipped without"}},
		{name: "allowed skip", in: skipLFS + pkgOK, allow: "# c\n\np TestLFS\n", code: 0, want: []string{"allowed    p TestLFS"}},
		{name: "allowed for another package", in: skipLFS + pkgOK, allow: "q TestLFS", code: 1, want: []string{"UNEXPECTED"}},
		{name: "failure prints its output", code: 1,
			in:   ev("output", "p", "TestBad", "    x_test.go:9: boom\n") + ev("fail", "p", "TestBad", "") + ev("output", "p", "", "FAIL\texample.com/m/p\n") + ev("fail", "p", "", ""),
			want: []string{"x_test.go:9: boom", "FAIL\texample.com/m/p"}},
		{name: "panic prints the running test's output", code: 1,
			in: ev("run", "p", "TestHang", "") + ev("output", "p", "TestHang", "=== RUN   TestHang\n") +
				ev("output", "p", "TestHang", "panic: test timed out after 2m0s\n\trunning tests:\n\t\tTestHang (2m0s)\n") +
				ev("output", "p", "", "FAIL\texample.com/m/p\t120.0s\n") + ev("fail", "p", "", ""),
			want: []string{"panic: test timed out after 2m0s", "TestHang (2m0s)"}},
		{name: "build failure", code: 1,
			in:   `{"ImportPath":"example.com/m/p [example.com/m/p.test]","Action":"build-output","Output":"p/x.go:1: undefined: y\n"}` + "\n" + `{"ImportPath":"example.com/m/p [example.com/m/p.test]","Action":"build-fail"}` + "\n",
			want: []string{"undefined: y"}},
		{name: "plain text passes through", in: "no Go files\n", code: 0, want: []string{"no Go files"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			allow, err := parseAllow(c.allow)
			if err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			if code := run(strings.NewReader(c.in), &out, allow, mod); code != c.code {
				t.Errorf("exit %d, want %d\n%s", code, c.code, out.String())
			}
			for _, w := range c.want {
				if !strings.Contains(out.String(), w) {
					t.Errorf("output lacks %q:\n%s", w, out.String())
				}
			}
			for _, w := range c.notWant {
				if strings.Contains(out.String(), w) {
					t.Errorf("output has %q:\n%s", w, out.String())
				}
			}
		})
	}
	if _, err := parseAllow("only-one-field"); err == nil {
		t.Error("parseAllow accepted a line without a test name")
	}
}
