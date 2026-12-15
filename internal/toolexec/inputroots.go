package toolexec

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
)

// ErrInputOutsideRoots is wrapped by the error for a local input path that
// is not below one of the worker's input roots.
var ErrInputOutsideRoots = errors.New("outside the worker's input roots")

// NewInputRoots returns the roots CheckInputPath accepts: each dir made
// absolute and cleaned and, when it exists, also with its symlinks
// resolved. Empty entries are skipped.
func NewInputRoots(dirs ...string) []string {
	var roots []string
	for _, d := range dirs {
		if d == "" {
			continue
		}
		abs, err := filepath.Abs(d)
		if err != nil {
			continue
		}
		roots = append(roots, abs)
		if real, err := filepath.EvalSymlinks(abs); err == nil && real != abs {
			roots = append(roots, real)
		}
	}
	return roots
}

// CheckInputPath checks a local input path (absolute) against roots (from
// NewInputRoots; none = no allow-list, every path passes): its real path
// (symlinks resolved) must be below a root, or, when it does not exist,
// the path itself. The error names the path and the --input-root flag.
func CheckInputPath(path string, roots []string) error {
	if len(roots) == 0 {
		return nil
	}
	p := filepath.Clean(path)
	real, err := filepath.EvalSymlinks(p)
	switch {
	case err == nil && belowRoot(real, roots):
		return nil
	case errors.Is(err, fs.ErrNotExist) && belowRoot(p, roots):
		return nil
	}
	return fmt.Errorf("local path %s is %w (the worker operator can allow its directory with --input-root)", path, ErrInputOutsideRoots)
}

// belowRoot reports whether path is a root or lies below one.
func belowRoot(path string, roots []string) bool {
	for _, r := range roots {
		if rel, err := filepath.Rel(r, path); err == nil && (rel == "." || filepath.IsLocal(rel)) {
			return true
		}
	}
	return false
}
