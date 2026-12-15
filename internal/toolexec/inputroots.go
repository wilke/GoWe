package toolexec

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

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
						if baseDir != "" {
							p = filepath.Join(baseDir, p)
						} else if abs, err := filepath.Abs(p); err == nil {
							p = abs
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
