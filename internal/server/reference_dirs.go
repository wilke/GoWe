package server

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// referenceDirsSetter is the scheduler side of --reference-dirs
// (scheduler.Loop.SetReferenceDirs).
type referenceDirsSetter interface {
	SetReferenceDirs(dirs []string)
}

// WithReferenceDirs sets the reference directories (--reference-dirs), as
// returned by ResolveReferenceDirs: read-only roots of every submitter's
// server-side file access. They are not download directories.
func WithReferenceDirs(dirs []string) Option {
	return func(s *Server) {
		s.referenceDirs = append([]string(nil), dirs...)
	}
}

// ResolveReferenceDirs checks the --reference-dirs entries and returns
// their real paths, without duplicates. An entry must be an absolute path
// of an existing directory that is not itself a symbolic link and does not
// resolve to /; it must neither contain nor lie below one of writable
// (directories submissions can write into: the upload directory, the
// download directories, the scheduler's staging directories). Empty
// entries are ignored.
func ResolveReferenceDirs(entries []string, writable []string) ([]string, error) {
	var out []string
	seen := make(map[string]bool)
	for _, e := range entries {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if !filepath.IsAbs(e) {
			return nil, fmt.Errorf("reference dir %q: not an absolute path", e)
		}
		info, err := os.Lstat(e)
		if err != nil {
			return nil, fmt.Errorf("reference dir %q: %w", e, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("reference dir %q: is a symbolic link; give the directory it points to", e)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("reference dir %q: not a directory", e)
		}
		real, err := filepath.EvalSymlinks(e)
		if err != nil {
			return nil, fmt.Errorf("reference dir %q: %w", e, err)
		}
		if real == string(filepath.Separator) {
			return nil, fmt.Errorf("reference dir %q: the root directory cannot be a reference dir", e)
		}
		for _, w := range writable {
			for _, wp := range pathForms(w) {
				if overlaps(real, wp) {
					return nil, fmt.Errorf("reference dir %q overlaps %s, a directory submissions can write into; reference data must be read-only", e, w)
				}
			}
		}
		if !seen[real] {
			seen[real] = true
			out = append(out, real)
		}
	}
	return out, nil
}

// pathForms returns p as an absolute path and, when it exists, its real
// path.
func pathForms(p string) []string {
	if strings.TrimSpace(p) == "" {
		return nil
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return nil
	}
	forms := []string{abs}
	if real, err := filepath.EvalSymlinks(abs); err == nil && real != abs {
		forms = append(forms, real)
	}
	return forms
}

// overlaps reports whether a and b are the same directory or one lies
// below the other.
func overlaps(a, b string) bool {
	within := func(root, p string) bool {
		rel, err := filepath.Rel(root, p)
		return err == nil && (rel == "." || filepath.IsLocal(rel))
	}
	return within(a, b) || within(b, a)
}
