package toolexec

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/me/gowe/internal/iwdr"
	"github.com/me/gowe/pkg/cwl"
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

// CheckInputPath checks a local input path against roots (from
// NewInputRoots; none = no allow-list, every path passes). The path is
// resolved as the kernel resolves it when the file is opened: nothing is
// cleaned lexically, so a symlink before ".." is followed first (a relative
// path is taken in the current directory). Its real path must be below a
// root. A path that does not exist is judged by the real path of its deepest
// existing ancestor joined with the remaining elements, none of which may be
// ".."; an existing entry on the way that does not resolve (a dangling link)
// is refused. The caller must open exactly the string it checked. A path
// refused gets an error wrapping ErrInputOutsideRoots that names the path and
// the --input-root flag; any other failure to resolve it (such as a
// permission error) is reported as such.
func CheckInputPath(path string, roots []string) error {
	if len(roots) == 0 {
		return nil
	}
	real, err := resolveInputPath(path)
	switch {
	case errors.Is(err, errDotDotAfterMissing) || errors.Is(err, errDangling):
		return fmt.Errorf("local path %s is taken as %w: %v (the worker operator can allow its directory with --input-root)", path, ErrInputOutsideRoots, err)
	case err != nil:
		return fmt.Errorf("local path %s cannot be checked against the worker's input roots: %w", path, err)
	case belowRoot(real, roots):
		return nil
	}
	return fmt.Errorf("local path %s is %w (the worker operator can allow its directory with --input-root)", path, ErrInputOutsideRoots)
}

// resolveInputPath errors for a path that cannot be judged: a ".." element
// after a missing one (where it leads depends on what is created later), and
// an existing entry on the way that does not resolve.
var (
	errDotDotAfterMissing = errors.New(`".." follows an element that does not exist`)
	errDangling           = errors.New("an entry on the path does not resolve (a dangling link)")
)

// resolveInputPath returns the path CheckInputPath judges for p: its real
// path, or for a missing p the real path of its deepest existing ancestor
// joined with the remaining elements.
func resolveInputPath(p string) (string, error) {
	sep := string(filepath.Separator)
	if !filepath.IsAbs(p) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		p = wd + sep + p
	}
	var rest []string // missing elements, outermost first
	for {
		real, err := filepath.EvalSymlinks(p)
		if err == nil {
			for _, e := range rest {
				if e == ".." {
					return "", errDotDotAfterMissing
				}
			}
			return filepath.Join(append([]string{real}, rest...)...), nil
		}
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return "", err
		}
		if _, lerr := os.Lstat(p); lerr == nil {
			return "", errDangling
		}
		trimmed := strings.TrimRight(p, sep)
		i := strings.LastIndex(trimmed, sep)
		if trimmed == "" || i < 0 {
			return "", err
		}
		if e := trimmed[i+1:]; e != "" && e != "." {
			rest = append([]string{e}, rest...)
		}
		p = trimmed[:i]
		if p == "" {
			p = sep
		}
	}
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

// CheckLocalInputs checks every local path of the File and Directory
// objects in v (records, arrays, listings and secondaryFiles at any depth;
// "path" and a file:// or scheme-less "location") against roots
// (CheckInputPath). Every entry of a listing or secondaryFiles counts as a
// File or Directory object whatever its class, as stage-in treats it. A
// relative path is taken below baseDir (the tool's directory, as
// loadContents resolves it), else the current directory. No roots: nothing
// is checked.
func CheckLocalInputs(inputID string, v any, roots []string, baseDir string) error {
	if len(roots) == 0 {
		return nil
	}
	return checkLocalValue(inputID, v, roots, baseDir, false, false)
}

// CheckJobInputs is CheckLocalInputs for the job of a worker task, whose
// local paths the server always sends absolute: with roots, a local path or
// location that is not absolute is refused as well, instead of being
// resolved against a directory other than the one later code opens it in.
// No roots: nothing is checked.
func CheckJobInputs(inputID string, v any, roots []string) error {
	if len(roots) == 0 {
		return nil
	}
	return checkLocalValue(inputID, v, roots, "", false, true)
}

// checkLocalValue is CheckLocalInputs; fileEntry marks v as an entry of a
// listing or secondaryFiles; requireAbs refuses a relative local path.
func checkLocalValue(inputID string, v any, roots []string, baseDir string, fileEntry, requireAbs bool) error {
	switch val := v.(type) {
	case map[string]any:
		class, _ := val["class"].(string)
		fileObj := fileEntry || class == "File" || class == "Directory"
		if fileObj {
			for _, key := range []string{"path", "location"} {
				s, _ := val[key].(string)
				if s == "" || strings.HasPrefix(s, "_:") { // literal: written by the worker
					continue
				}
				paths := []string{s}
				if key == "location" {
					scheme, _ := cwl.ParseLocationScheme(s)
					if scheme != cwl.SchemeFile && scheme != "" {
						continue
					}
					loc := s
					if scheme == cwl.SchemeFile { // the scheme in any case
						loc = "file://" + s[len("file://"):]
					}
					// Every local form a reader may take (percent-decoded
					// and as written, file://localhost), as the task scope
					// and output checks derive them; another host is refused.
					var err error
					if paths, err = iwdr.LocationPaths(loc); err != nil {
						return fmt.Errorf("input %s: %w", inputID, err)
					}
				}
				for _, p := range paths {
					if p == "" {
						continue
					}
					if !filepath.IsAbs(p) {
						if requireAbs {
							return fmt.Errorf("input %s: local %s %q is not absolute (a worker with --input-root accepts only absolute local paths)", inputID, key, s)
						}
						// Joined as the readers join it: below baseDir
						// with filepath.Join (loadContents, defaults),
						// else opened in the current directory, which
						// CheckInputPath takes without cleaning.
						if baseDir != "" {
							p = filepath.Join(baseDir, p)
						}
					}
					if err := CheckInputPath(p, roots); err != nil {
						return fmt.Errorf("input %s: %w", inputID, err)
					}
				}
			}
		}
		for k, nested := range val {
			entries := fileObj && (k == "listing" || k == "secondaryFiles")
			if err := checkLocalValue(inputID+"."+k, nested, roots, baseDir, entries, requireAbs); err != nil {
				return err
			}
		}
	case []any:
		for i, item := range val {
			if err := checkLocalValue(fmt.Sprintf("%s[%d]", inputID, i), item, roots, baseDir, fileEntry, requireAbs); err != nil {
				return err
			}
		}
	}
	return nil
}
