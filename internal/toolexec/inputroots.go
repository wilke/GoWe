package toolexec

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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

// denyRootPrefix marks a DenyRoots entry among the roots (a NUL byte never
// starts a path).
const denyRootPrefix = "\x00deny:"

// DenyRoots returns root entries that refuse every local input below dir
// (made absolute and, when it exists, also with its symlinks resolved),
// whatever the other roots, also when there is no other root (no
// allow-list). Appended to the roots a worker passes everywhere it checks
// local inputs (CheckInputPath, CheckLocalInputs, CheckJobInputs, input
// mounts, IWDR sources, the task scope); used for the artifact cache.
func DenyRoots(dir string) []string {
	var out []string
	for _, r := range NewInputRoots(dir) {
		out = append(out, denyRootPrefix+r)
	}
	return out
}

// splitRoots separates the allow-list from the DenyRoots entries.
func splitRoots(roots []string) (allow, deny []string) {
	for _, r := range roots {
		if d, ok := strings.CutPrefix(r, denyRootPrefix); ok {
			deny = append(deny, d)
		} else {
			allow = append(allow, r)
		}
	}
	return allow, deny
}

// CheckInputPath checks a local input path against roots (from
// NewInputRoots; none = no allow-list, every path passes). The path is
// resolved as the kernel resolves it when the file is opened: nothing is
// cleaned lexically, so a symlink before ".." is followed first (a relative
// path is taken in the current directory). Its real path must be below a
// root. A path that does not exist is judged by the real path of its deepest
// existing ancestor joined with the remaining elements, none of which may be
// ".."; it is accepted only when its lexical form (cleaned) is below a root
// as well. An existing entry on the way that does not resolve (a dangling
// link) is refused, and so is a path that names, lexically or on the way
// while it is resolved, a per-process file system entry (/proc, /dev/fd,
// /dev/stdin, /dev/stdout, /dev/stderr): it means something else to the
// container runtime the path is handed to. The caller must open exactly the
// string it checked. A path refused gets an error wrapping
// ErrInputOutsideRoots that names the path and the --input-root flag; any
// other failure to resolve it (such as a permission error) is reported as
// such.
//
// Entries made by DenyRoots refuse every path whose lexical form or real
// path is their directory, lies below it or is an ancestor of it (a
// directory containing it), whatever the other roots; with deny entries
// only, any other path passes (also one that cannot be resolved).
func CheckInputPath(path string, roots []string) error {
	if len(roots) == 0 {
		return nil
	}
	roots, deny := splitRoots(roots)
	abs, err := absNoClean(path)
	if err != nil {
		if len(roots) == 0 {
			return nil
		}
		return fmt.Errorf("local path %s cannot be checked against the worker's input roots: %w", path, err)
	}
	lexical := filepath.Clean(abs)
	if processSpecific(lexical) {
		err = errProcessSpecific
	}
	var real string
	var missing bool
	if err == nil {
		real, missing, err = resolveInputPath(abs)
	}
	if len(deny) > 0 && (touchesRoot(lexical, deny) || (err == nil && touchesRoot(real, deny))) {
		return fmt.Errorf("local path %s is %w: it lies in or contains the worker's artifact cache, which no job may read", path, ErrInputOutsideRoots)
	}
	if len(roots) == 0 {
		return nil
	}
	switch {
	case errors.Is(err, errDotDotAfterMissing) || errors.Is(err, errDangling) || errors.Is(err, errProcessSpecific):
		return fmt.Errorf("local path %s is taken as %w: %v (the worker operator can allow its directory with --input-root)", path, ErrInputOutsideRoots, err)
	case err != nil:
		return fmt.Errorf("local path %s cannot be checked against the worker's input roots: %w", path, err)
	case belowRoot(real, roots) && (!missing || belowRoot(lexical, roots)):
		return nil
	}
	return fmt.Errorf("local path %s is %w (the worker operator can allow its directory with --input-root)", path, ErrInputOutsideRoots)
}

// resolveInputPath errors for a path that cannot be judged: a ".." element
// after a missing one (where it leads depends on what is created later), an
// existing entry on the way that does not resolve, and a per-process entry
// (processSpecific) on the way.
var (
	errDotDotAfterMissing = errors.New(`".." follows an element that does not exist`)
	errDangling           = errors.New("an entry on the path does not resolve (a dangling link)")
	errProcessSpecific    = errors.New("it names a per-process entry (/proc, /dev/fd, /dev/stdin, /dev/stdout, /dev/stderr)")
)

// processSpecific reports whether the clean absolute path p is, or lies
// below, a file system entry whose meaning depends on the process that
// resolves it.
func processSpecific(p string) bool {
	for _, prefix := range []string{"/proc", "/dev/fd", "/dev/stdin", "/dev/stdout", "/dev/stderr"} {
		if p == prefix || strings.HasPrefix(p, prefix+"/") {
			return true
		}
	}
	return false
}

// absNoClean returns p made absolute without lexical cleaning.
func absNoClean(p string) (string, error) {
	if filepath.IsAbs(p) {
		return p, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return wd + string(filepath.Separator) + p, nil
}

// maxLinkHops bounds the symbolic links followed while resolving one path.
const maxLinkHops = 255

// realPathChecked resolves the absolute path p as the kernel does (like
// filepath.EvalSymlinks) and fails with errProcessSpecific when any
// directory or entry reached on the way, link targets included, is a
// per-process entry (processSpecific).
func realPathChecked(p string) (string, error) {
	rest := strings.Split(p, "/")
	dest := "/"
	hops := 0
	for len(rest) > 0 {
		comp := rest[0]
		rest = rest[1:]
		switch comp {
		case "", ".":
			continue
		case "..":
			dest = filepath.Dir(dest)
			continue
		}
		next := filepath.Join(dest, comp)
		if processSpecific(next) {
			return "", errProcessSpecific
		}
		fi, err := os.Lstat(next)
		if err != nil {
			return "", err
		}
		if fi.Mode()&fs.ModeSymlink == 0 {
			if len(rest) > 0 && !fi.IsDir() {
				return "", &fs.PathError{Op: "lstat", Path: next, Err: syscall.ENOTDIR}
			}
			dest = next
			continue
		}
		if hops++; hops > maxLinkHops {
			return "", &fs.PathError{Op: "lstat", Path: next, Err: syscall.ELOOP}
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(target) {
			dest = "/"
		}
		rest = append(strings.Split(target, "/"), rest...)
	}
	return dest, nil
}

// resolveInputPath returns the path CheckInputPath judges for the absolute
// path p: its real path (missing false), or for a missing p the real path of
// its deepest existing ancestor joined with the remaining elements (missing
// true).
func resolveInputPath(p string) (string, bool, error) {
	sep := string(filepath.Separator)
	var rest []string // missing elements, outermost first
	for {
		real, err := realPathChecked(p)
		if err == nil {
			for _, e := range rest {
				if e == ".." {
					return "", false, errDotDotAfterMissing
				}
			}
			return filepath.Join(append([]string{real}, rest...)...), len(rest) > 0, nil
		}
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return "", false, err
		}
		if _, lerr := os.Lstat(p); lerr == nil {
			return "", false, errDangling
		}
		trimmed := strings.TrimRight(p, sep)
		i := strings.LastIndex(trimmed, sep)
		if trimmed == "" || i < 0 {
			return "", false, err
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

// touchesRoot reports whether path is a root, lies below one or is an
// ancestor of one.
func touchesRoot(path string, roots []string) bool {
	if belowRoot(path, roots) {
		return true
	}
	for _, r := range roots {
		if rel, err := filepath.Rel(path, r); err == nil && filepath.IsLocal(rel) {
			return true
		}
	}
	return false
}

// ResolveLocalImage resolves a local Apptainer image once and returns the
// path to launch: its real path (links resolved as the kernel resolves
// them). image is ResolveApptainerImage's result (ref, the submitted
// reference, and imageDir only name it in messages); a reference with a
// scheme (docker://...) is returned unchanged. The image must exist and be
// a regular file. It is refused when its lexical form or its real path lies
// in a DenyRoots entry of roots (the artifact cache: only the cache itself
// launches its images, Options.ResolvedImageCached) or in one of writable,
// the directories a task can write (NewInputRoots form): there the file or
// a link on its path could be replaced between this check and the moment
// the runtime opens it. Every element of the returned path lies outside
// those directories, so the file it names stays the one checked. ids (from
// NewRootIDs, taken at start-up) also catches such a directory reached
// under another host path (a bind-mount alias): every ancestor of the real
// path is compared with the roots' (device, inode).
func ResolveLocalImage(image, ref, imageDir string, roots, writable []string, ids RootIDs) (string, error) {
	if strings.Contains(image, "://") {
		return image, nil
	}
	abs, err := absNoClean(image)
	if err != nil {
		return "", fmt.Errorf("container image %s cannot be resolved: %w", image, err)
	}
	lexical := filepath.Clean(abs)
	real, err := realPathChecked(abs)
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		return "", fmt.Errorf("container image %s does not exist or a link on its path does not resolve (image %q, worker --image-dir %q)", image, ref, imageDir)
	case err != nil:
		return "", fmt.Errorf("container image %s cannot be resolved (image %q): %w", image, ref, err)
	}
	fi, err := os.Stat(real)
	if err != nil {
		return "", fmt.Errorf("container image %s cannot be resolved (image %q): %w", image, ref, err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("container image %s is not a regular file (image %q, worker --image-dir %q)", image, ref, imageDir)
	}
	inCache, inWritable := imagePlacement(lexical, real, filepath.Dir(real), roots, writable, ids)
	if inCache {
		return "", fmt.Errorf("container image %s %w: a tool names a cached image only by its Shock reference", image, ErrImageInCache)
	}
	if inWritable {
		return "", fmt.Errorf("container image %s %w (--workdir, a file:// --stage-out, --shared-stage-out-dir, --extra-bind, --dataset or --pre-stage-dir): it could be replaced while it starts; keep images in --image-dir or another directory outside them", image, ErrImageInWritableDir)
	}
	return real, nil
}

// ErrImageInCache and ErrImageInWritableDir are wrapped by
// ResolveLocalImage's refusals of an image placed in the artifact cache or
// in a directory a task can write.
var (
	ErrImageInCache       = errors.New("lies in the worker's artifact cache")
	ErrImageInWritableDir = errors.New("lies in a directory tasks on this worker can write")
)

// DirID is a directory's (device, inode) identity.
type DirID struct{ Dev, Ino uint64 }

// RootIDs are the identities of the DenyRoots entries (the artifact cache)
// and of the task-writable directories, taken once (NewRootIDs).
type RootIDs struct{ Deny, Writable []DirID }

// NewRootIDs stats the DenyRoots entries of roots and every writable
// directory; one that cannot be stat'ed is left out (its path checks
// still apply).
func NewRootIDs(roots, writable []string) RootIDs {
	_, deny := splitRoots(roots)
	ids := func(dirs []string) []DirID {
		var out []DirID
		for _, d := range dirs {
			if id, ok := statDirID(d); ok && !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
		return out
	}
	return RootIDs{Deny: ids(deny), Writable: ids(writable)}
}

// imagePlacement reports whether lexical or real lies in the cache (a
// DenyRoots entry of roots) or in a writable root, by path, or whether dir
// or one of its ancestors up to / has the identity of such a root.
func imagePlacement(lexical, real, dir string, roots, writable []string, ids RootIDs) (inCache, inWritable bool) {
	_, deny := splitRoots(roots)
	inCache = belowRoot(lexical, deny) || belowRoot(real, deny)
	inWritable = belowRoot(lexical, writable) || belowRoot(real, writable)
	if inCache || inWritable || len(ids.Deny)+len(ids.Writable) == 0 {
		return inCache, inWritable
	}
	for d := dir; ; d = filepath.Dir(d) {
		if id, ok := statDirID(d); ok {
			if slices.Contains(ids.Deny, id) {
				return true, false
			}
			if slices.Contains(ids.Writable, id) {
				return false, true
			}
		}
		if d == filepath.Dir(d) {
			return false, false
		}
	}
}

// DirPlacement reports whether the directory dir (made absolute; links
// resolved when it exists) lies in the cache or in a writable root, by path
// or by identity (as ResolveLocalImage judges an image in it).
func DirPlacement(dir string, roots, writable []string, ids RootIDs) (inCache, inWritable bool) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return false, false
	}
	real := abs
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		real = r
	}
	return imagePlacement(abs, real, real, roots, writable, ids)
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
	return checkLocalValue(inputID, v, roots, []string{baseDir}, false, false)
}

// CheckJobInputs is CheckLocalInputs for the job of a worker task, whose
// local paths the server always sends absolute: with roots, a local path or
// location that is not absolute is refused as well, instead of being
// resolved against a directory other than the one later code opens it in.
// With DenyRoots entries alone a relative path is accepted, and checked as
// taken in the current directory and below each of baseDirs (the
// directories readers resolve it in, such as the tool's directory). No
// roots: nothing is checked.
func CheckJobInputs(inputID string, v any, roots []string, baseDirs ...string) error {
	if len(roots) == 0 {
		return nil
	}
	// Absolute paths are required with an allow-list only (not for DenyRoots
	// entries alone).
	allow, _ := splitRoots(roots)
	bases := []string{""}
	for _, b := range baseDirs {
		if b != "" {
			bases = append(bases, b)
		}
	}
	return checkLocalValue(inputID, v, roots, bases, false, len(allow) > 0)
}

// checkLocalValue is CheckLocalInputs; bases are the directories a relative
// path is taken in ("" = the current directory), each checked; fileEntry
// marks v as an entry of a listing or secondaryFiles; requireAbs refuses a
// relative local path.
func checkLocalValue(inputID string, v any, roots []string, bases []string, fileEntry, requireAbs bool) error {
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
					candidates := []string{p}
					if !filepath.IsAbs(p) {
						if requireAbs {
							return fmt.Errorf("input %s: local %s %q is not absolute (a worker with --input-root accepts only absolute local paths)", inputID, key, s)
						}
						// Joined as the readers join it: below a base
						// with filepath.Join (loadContents, defaults),
						// else opened in the current directory, which
						// CheckInputPath takes without cleaning.
						candidates = candidates[:0]
						for _, b := range bases {
							if b == "" {
								candidates = append(candidates, p)
							} else {
								candidates = append(candidates, filepath.Join(b, p))
							}
						}
					}
					for _, c := range candidates {
						if err := CheckInputPath(c, roots); err != nil {
							return fmt.Errorf("input %s: %w", inputID, err)
						}
					}
				}
			}
		}
		for k, nested := range val {
			entries := fileObj && (k == "listing" || k == "secondaryFiles")
			if err := checkLocalValue(inputID+"."+k, nested, roots, bases, entries, requireAbs); err != nil {
				return err
			}
		}
	case []any:
		for i, item := range val {
			if err := checkLocalValue(fmt.Sprintf("%s[%d]", inputID, i), item, roots, bases, fileEntry, requireAbs); err != nil {
				return err
			}
		}
	}
	return nil
}
