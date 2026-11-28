package main

import (
	"bufio"
	"io"
	"os"
	"strings"
	"unicode"
)

// dropControls copies src to dst without control characters other than
// newline and tab, or bidi controls (which can make text read in another
// order than it runs), flushing whenever src has nothing more buffered.
func dropControls(dst io.Writer, src io.Reader) error {
	br, bw := bufio.NewReader(src), bufio.NewWriter(dst)
	for {
		c, _, err := br.ReadRune()
		if err != nil {
			if ferr := bw.Flush(); err == io.EOF {
				return ferr
			}
			return err
		}
		if c == '\n' || c == '\t' || !unicode.IsControl(c) && !unicode.Is(unicode.Bidi_Control, c) {
			bw.WriteRune(c)
		}
		if br.Buffered() == 0 {
			if err := bw.Flush(); err != nil {
				return err
			}
		}
	}
}

// clean is s through dropControls, for event results and errors, which can
// carry git output and so text a worker wrote.
func clean(s string) string {
	var b strings.Builder
	dropControls(&b, strings.NewReader(s))
	return b.String()
}

// cleanStdout sends os.Stdout through dropControls, so text a worker wrote (a
// report, a question, its screen) cannot drive the captain's terminal with
// escape sequences. The returned func waits for the output to be written.
func cleanStdout() func() {
	r, w, err := os.Pipe()
	if err != nil {
		return func() {}
	}
	out := os.Stdout
	os.Stdout = w
	done := make(chan struct{})
	go func() {
		defer close(done)
		dropControls(out, r)
		io.Copy(io.Discard, r) // never leave a writer blocked on a closed reader
	}()
	return func() {
		w.Close()
		<-done
		os.Stdout = out
	}
}
