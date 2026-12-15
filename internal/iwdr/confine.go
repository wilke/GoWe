package iwdr

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/me/gowe/internal/runtimearg"
)

// sourcePolicy decides which host paths may be bind-mounted into a container
// for InitialWorkDirRequirement entries (absolute entrynames and
// InplaceUpdateRequirement). With trust set (StageOptions.TrustSources: the
// standalone runner, whose tool and job are the local user's own) every source
// is accepted. Otherwise a source must resolve inside one of the task's own
// directories or, for read-only and copied entries, inside an input of the job.
type sourcePolicy struct {
	trust      bool
	taskRoots  []string // real paths of the task's own directories
	inputRoots []string // real paths of the job's File/Directory inputs
}

// newSourcePolicy builds the policy for one Stage call. The task's own
// directories are workDir and its "_tmp", "_output" and "_staging" siblings,
// plus literalDir when set. Inputs are collected before any expression is
// evaluated.
func newSourcePolicy(opts StageOptions, workDir string, inputs map[string]any) *sourcePolicy {
	p := &sourcePolicy{trust: opts.TrustSources}
	if p.trust {
		return p
	}
	roots := []string{workDir, workDir + "_tmp", workDir + "_output", workDir + "_staging"}
	if opts.LiteralDir != "" {
		roots = append(roots, opts.LiteralDir)
	}
	for _, r := range roots {
		if real, err := realPath(r); err == nil {
			p.taskRoots = append(p.taskRoots, real)
		} else if parent, err := realPath(filepath.Dir(r)); err == nil {
			// Not created yet (e.g. the literal dir): anything placed
			// there later is still the task's own.
			p.taskRoots = append(p.taskRoots, filepath.Join(parent, filepath.Base(r)))
		}
	}
	for _, in := range inputs {
		collectInputPaths(in, &p.inputRoots)
	}
	return p
}

// collectInputPaths appends the real paths of every File/Directory in v
// (records, arrays, listings, secondaryFiles).
func collectInputPaths(v any, out *[]string) {
	switch val := v.(type) {
	case map[string]any:
		class, _ := val["class"].(string)
		if class == "File" || class == "Directory" {
			if p := objectPath(val); p != "" {
				if real, err := realPath(p); err == nil {
					*out = append(*out, real)
				}
			}
			for _, key := range []string{"listing", "secondaryFiles"} {
				if items, ok := val[key].([]any); ok {
					for _, item := range items {
						collectInputPaths(item, out)
					}
				}
			}
			return
		}
		for _, nested := range val {
			collectInputPaths(nested, out)
		}
	case []any:
		for _, item := range val {
			collectInputPaths(item, out)
		}
	}
}

// objectPath returns the host path of a File/Directory object.
func objectPath(obj map[string]any) string {
	if p, ok := obj["path"].(string); ok && p != "" {
		return p
	}
	if loc, ok := obj["location"].(string); ok {
		return strings.TrimPrefix(loc, "file://")
	}
	return ""
}

// mountSource checks src as the host side of a container mount and returns the
// path to mount. allowInputs accepts sources inside the job's inputs as well as
// inside the task's directories.
func (p *sourcePolicy) mountSource(src string, allowInputs bool) (string, error) {
	if p.trust {
		abs, err := filepath.Abs(src)
		if err != nil {
			return src, nil
		}
		return abs, nil
	}
	real, err := realPath(src)
	if err != nil {
		return "", fmt.Errorf("source %q: %w", src, err)
	}
	if withinAny(p.taskRoots, real) || (allowInputs && withinAny(p.inputRoots, real)) {
		return real, nil
	}
	if allowInputs {
		return "", fmt.Errorf("source %q is neither in the task directory nor an input of the job", src)
	}
	return "", fmt.Errorf("source %q is not in the task directory", src)
}

// realPath resolves p as the kernel does: a relative p is taken in the
// current directory, and nothing is cleaned lexically before symbolic links
// are followed, so a link before ".." is resolved first.
func realPath(p string) (string, error) {
	if !filepath.IsAbs(p) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		p = wd + string(filepath.Separator) + p
	}
	return filepath.EvalSymlinks(p)
}

func withinAny(roots []string, p string) bool {
	for _, r := range roots {
		if rel, err := filepath.Rel(r, p); err == nil && filepath.IsLocal(rel) {
			return true
		}
	}
	return false
}

// checkPlainName checks a name taken from a File/Directory object's basename:
// not empty, not "." or "..", no path separator, no NUL byte.
func checkPlainName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, 0) ||
		strings.ContainsRune(name, '/') || strings.ContainsRune(name, filepath.Separator) {
		return fmt.Errorf("basename %q is not a plain file name", name)
	}
	return nil
}

// localDest returns the path for an InitialWorkDirRequirement entryname
// inside dir (LocalDest).
func localDest(dir, name string) (string, error) {
	return LocalDest(dir, name, "entryname")
}

// LocalDest returns the path for name inside dir, where an entry is about to
// be written, linked or created; what names the value in errors. name must be
// a local relative path; parents below dir that are missing are created, and
// every existing one must be a real directory, not a symlink. An existing
// final entry must not be a symlink either, so nothing is placed outside dir.
func LocalDest(dir, name, what string) (string, error) {
	if !filepath.IsLocal(name) {
		return "", fmt.Errorf("%s %q must stay inside the working directory", what, name)
	}
	parts := strings.Split(filepath.Clean(name), string(filepath.Separator))
	cur := dir
	for _, part := range parts[:len(parts)-1] {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		switch {
		case errors.Is(err, os.ErrNotExist):
			if err := os.Mkdir(cur, 0755); err != nil {
				return "", fmt.Errorf("create parent dir for %q: %w", name, err)
			}
		case err != nil:
			return "", fmt.Errorf("%s %q: %w", what, name, err)
		case fi.Mode()&os.ModeSymlink != 0:
			return "", fmt.Errorf("%s %q: %q is a symlink", what, name, part)
		case !fi.IsDir():
			return "", fmt.Errorf("%s %q: %q is not a directory", what, name, part)
		}
	}
	dest := filepath.Join(dir, filepath.Clean(name))
	if fi, err := os.Lstat(dest); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%s %q: already exists as a symlink", what, name)
	}
	return dest, nil
}

// TaskScope holds the real paths of a task's own directories (workDir and
// its "_tmp", "_output" and "_staging" siblings) and of the File/Directory
// inputs of its job (records, arrays, listings, secondaryFiles).
type TaskScope struct{ p *sourcePolicy }

// NewTaskScope builds the scope of the task run in workDir with inputs.
func NewTaskScope(workDir string, inputs map[string]any) *TaskScope {
	return &TaskScope{p: newSourcePolicy(StageOptions{}, workDir, inputs)}
}

// Outside reports whether p resolves (symlinks followed) to a real path that
// is neither inside one of the task's directories nor inside an input of the
// job. A path that does not resolve (missing, dangling link) is not reported:
// nothing can be read through it.
func (s *TaskScope) Outside(p string) bool {
	real, err := realPath(p)
	if err != nil {
		return false
	}
	return !withinAny(s.p.taskRoots, real) && !withinAny(s.p.inputRoots, real)
}

// InTaskDirs reports whether p resolves (symlinks followed) inside one of
// the task's own directories.
func (s *TaskScope) InTaskDirs(p string) bool {
	real, err := realPath(p)
	return err == nil && withinAny(s.p.taskRoots, real)
}

// containerEntryPath validates an absolute entryname used as a mount target
// inside the container and returns it cleaned. The container root and any
// character that a runtime's mount syntax would split on are refused.
func containerEntryPath(entryname string) (string, error) {
	p := filepath.Clean(entryname)
	if p == "/" {
		return "", fmt.Errorf("entryname %q: cannot mount over the container root", entryname)
	}
	if err := runtimearg.BindValue(p); err != nil {
		return "", fmt.Errorf("entryname %q: %w", entryname, err)
	}
	return p, nil
}

// mountStagePath returns a fresh path, in a directory of its own, for the
// host side of a mount at containerPath, so that entries with the same base
// name never share a staged copy. It lies in the task's "<workDir>_tmp"
// sibling, outside the working directory, so it is never collected as a
// tool output.
func mountStagePath(workDir, containerPath string) (string, error) {
	base := workDir + "_tmp"
	if err := os.MkdirAll(base, 0755); err != nil {
		return "", fmt.Errorf("create mount staging dir: %w", err)
	}
	dir, err := os.MkdirTemp(base, "_mount_")
	if err != nil {
		return "", fmt.Errorf("create mount staging dir: %w", err)
	}
	return filepath.Join(dir, filepath.Base(containerPath)), nil
}

// relativeEntryname maps an absolute entryname that is not mounted into a
// container (no container runtime) to the relative path below the working
// directory it is staged at.
func relativeEntryname(name string) string {
	if filepath.IsAbs(name) {
		return strings.TrimLeft(name, "/")
	}
	return name
}
