package iwdr

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/me/gowe/internal/runtimearg"
	"github.com/me/gowe/pkg/cwl"
)

// sourcePolicy decides which host paths may be bind-mounted into a container
// for InitialWorkDirRequirement entries (absolute entrynames and
// InplaceUpdateRequirement). With trust set (StageOptions.TrustSources: the
// standalone runner, whose tool and job are the local user's own) every source
// is accepted. Otherwise a source must resolve inside one of the task's own
// directories or, for read-only and copied entries, inside an input of the job.
type sourcePolicy struct {
	trust      bool
	workDir    string             // the task's working directory (a copied tree must not contain it)
	taskRoots  []string           // real paths of the task's own directories
	inputRoots []string           // real paths of the job's File/Directory inputs
	check      func(string) error // StageOptions.CheckSource; nil = none
	// literalBudget bounds the copies of entries written in the tool
	// document on a confined run (one per Stage call); budget is set on the
	// policy those copies use (forToolLiteral), nil otherwise.
	literalBudget *copyBudget
	budget        *copyBudget
}

// newSourcePolicy builds the policy for one Stage call. The task's own
// directories are workDir and its "_tmp", "_output" and "_staging" siblings,
// plus literalDir when set. Inputs are collected before any expression is
// evaluated.
func newSourcePolicy(opts StageOptions, workDir string, inputs map[string]any) *sourcePolicy {
	p := &sourcePolicy{trust: opts.TrustSources, check: opts.CheckSource, workDir: workDir}
	if p.trust {
		return p
	}
	p.literalBudget = newCopyBudget()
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
	var inputPaths []string
	for _, in := range inputs {
		collectInputPaths(in, &inputPaths)
	}
	// With a source check (the worker's input roots), an input path that
	// fails it is no input root: listings are filled in after the job's
	// input-root check, and an entry may link outside the roots.
	for _, ip := range inputPaths {
		if p.check == nil || p.check(ip) == nil {
			p.inputRoots = append(p.inputRoots, ip)
		}
	}
	p.inputRoots = outermost(p.inputRoots)
	return p
}

// outermost returns the roots that lie inside no other root (duplicates
// removed), so that withinAny stays short for a deep input listing.
func outermost(roots []string) []string {
	// Ordered by root + separator, everything inside a root directly
	// follows it, so comparing with the last kept root is enough.
	sep := string(filepath.Separator)
	sort.Slice(roots, func(i, j int) bool { return roots[i]+sep < roots[j]+sep })
	var out []string
	for _, r := range roots {
		if n := len(out); n > 0 && withinAny(out[n-1:], r) {
			continue
		}
		out = append(out, r)
	}
	return out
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

// objectPath returns the host path of a File/Directory object: its path,
// else the local path its location names as readers take it (percent-decoded,
// LocationPaths); "" when it names none (another scheme or host).
func objectPath(obj map[string]any) string {
	if p, ok := obj["path"].(string); ok && p != "" {
		return p
	}
	if loc, ok := obj["location"].(string); ok {
		if paths, err := LocationPaths(loc); err == nil && len(paths) > 0 {
			return paths[0]
		}
	}
	return ""
}

// LocationPaths returns the local paths a File/Directory location names, in
// every form a reader of it may take: a file:// location without host (or
// with host "localhost") or a scheme-less one, both percent-decoded as
// cwl.DecodePath does (first) and as written, and for "localhost" also the
// rest after "file://" as a relative path. Relative forms are returned as
// they are. Nil for a location with another scheme; an error for a file://
// location that names another host.
func LocationPaths(loc string) ([]string, error) {
	var forms []string
	switch {
	case loc == "":
		return nil, nil
	case strings.HasPrefix(loc, "file://"):
		rest := loc[len("file://"):]
		if !strings.HasPrefix(rest, "/") {
			host, tail, _ := strings.Cut(rest, "/")
			if !strings.EqualFold(host, "localhost") {
				return nil, fmt.Errorf("location %q names host %q: only local files are taken", loc, host)
			}
			forms = append(forms, "/"+tail)
		}
		forms = append(forms, rest)
	case strings.Contains(loc, "://"):
		return nil, nil
	default:
		forms = append(forms, loc)
	}
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, f := range forms {
		add(cwl.DecodePath(f))
		add(f)
	}
	return out, nil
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

// checkSource runs StageOptions.CheckSource, if any, on src made absolute
// without lexical cleaning (absRaw), the form the entry is then copied or
// linked from.
func (p *sourcePolicy) checkSource(src string) error {
	if p == nil || p.check == nil {
		return nil
	}
	abs, err := absRaw(src)
	if err != nil {
		return fmt.Errorf("source %q: %w", src, err)
	}
	return p.check(abs)
}

// linkTarget returns the target of the symlink that stages src: with trust
// (the standalone runner) src made absolute as before, otherwise src made
// absolute without lexical cleaning (absRaw), so that the link leads to the
// file checkSource and the policy judged, also when a symlink precedes a
// ".." in src.
func (p *sourcePolicy) linkTarget(src string) string {
	if p.trusted() {
		if abs, err := filepath.Abs(src); err == nil {
			return abs
		}
		return src
	}
	if abs, err := absRaw(src); err == nil {
		return abs
	}
	return src
}

// trusted reports whether every source is accepted (StageOptions.TrustSources).
func (p *sourcePolicy) trusted() bool { return p == nil || p.trust }

// absRaw returns p made absolute without lexical cleaning: a relative p is
// appended to the current directory, as the kernel takes it.
func absRaw(p string) (string, error) {
	if filepath.IsAbs(p) {
		return p, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return wd + string(filepath.Separator) + p, nil
}

// plainLastElement reports whether the last element of p (after its last
// separator) is a name: not empty (a trailing separator), "." or "..".
func plainLastElement(p string) bool {
	base := p[strings.LastIndex(p, string(filepath.Separator))+1:]
	return base != "" && base != "." && base != ".."
}

// rawDir returns the directory part of the absolute path p without lexical
// cleaning (everything before its last separator), so that a symlink before
// a ".." in p is resolved as when p itself is opened.
func rawDir(p string) string {
	sep := string(filepath.Separator)
	trimmed := strings.TrimRight(p, sep)
	i := strings.LastIndex(trimmed, sep)
	if i <= 0 {
		return sep
	}
	return trimmed[:i]
}

// treeOptions returns the options of a copyTree under p: its source check,
// the task's working directory to keep out of the copied tree, and the
// budget of tool-document copies (forToolLiteral).
func (p *sourcePolicy) treeOptions() treeOptions {
	if p == nil {
		return treeOptions{}
	}
	o := treeOptions{check: p.check, budget: p.budget}
	if p.workDir != "" {
		o.avoid = []string{p.workDir}
	}
	return o
}

// forToolLiteral returns the policy for an entry written in the tool
// document: p with the Stage call's literal budget applied to its copies
// (none when trusted).
func (p *sourcePolicy) forToolLiteral() *sourcePolicy {
	if p == nil || p.literalBudget == nil {
		return p
	}
	q := *p
	q.budget = p.literalBudget
	return &q
}

// chargeFile charges a file copied under p to its budget, if any.
func (p *sourcePolicy) chargeFile(src string) error {
	if p == nil || p.budget == nil {
		return nil
	}
	var size int64
	if fi, err := os.Stat(src); err == nil {
		size = fi.Size()
	}
	return p.budget.take(size)
}

// realPath resolves p as the kernel does: a relative p is taken in the
// current directory, and nothing is cleaned lexically before symbolic links
// are followed, so a link before ".." is resolved first.
func realPath(p string) (string, error) {
	p, err := absRaw(p)
	if err != nil {
		return "", err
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
// check, when set (the worker's input roots), is applied to the real path
// of every input: one that fails it is not part of the scope.
func NewTaskScope(workDir string, inputs map[string]any, check func(string) error) *TaskScope {
	return &TaskScope{p: newSourcePolicy(StageOptions{CheckSource: check}, workDir, inputs)}
}

// Outside reports whether p resolves (symlinks followed) to a real path that
// is neither inside one of the task's directories nor inside an input of the
// job, or exists but does not resolve (Unresolved). A missing path is not
// reported: nothing can be read through it.
func (s *TaskScope) Outside(p string) bool {
	real, err := realPath(p)
	if err != nil {
		return Unresolved(p)
	}
	return !withinAny(s.p.taskRoots, real) && !withinAny(s.p.inputRoots, real)
}

// Unresolved reports whether p exists (os.Lstat) but its real path cannot be
// resolved: a dangling symbolic link, or a link that names no path in the
// file system (such as a /proc descriptor of a deleted file).
func Unresolved(p string) bool {
	if _, err := realPath(p); err == nil {
		return false
	}
	_, err := os.Lstat(p)
	return err == nil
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
