package term

import (
	"os"
	"path/filepath"
)

// SameDir reports whether a and b are one dir, however they are reached:
// through a symlink in the path or any of its parents, or as the same dir
// by two paths, such as a bind mount. Either may not exist yet.
func SameDir(a, b string) (bool, error) {
	ra, err := resolve(a)
	if err != nil {
		return false, err
	}
	rb, err := resolve(b)
	if err != nil {
		return false, err
	}
	if ra == rb {
		return true, nil
	}
	fa, erra := os.Stat(ra)
	fb, errb := os.Stat(rb)
	return erra == nil && errb == nil && os.SameFile(fa, fb), nil
}

// resolve is dir's absolute path with symlinks resolved, through the nearest
// part of it that exists.
func resolve(dir string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	rest := ""
	for p := dir; ; p = filepath.Dir(p) {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(r, rest), nil
		} else if !os.IsNotExist(err) {
			return "", err
		}
		if filepath.Dir(p) == p {
			return dir, nil
		}
		rest = filepath.Join(filepath.Base(p), rest)
	}
}
