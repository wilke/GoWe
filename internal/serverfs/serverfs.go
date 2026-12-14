// Package serverfs decides which local files the server process reads,
// lists or uploads because submitted data names them.
//
// Tool execution (the worker, the server host executors) and the standalone
// cwl-runner work on the files of whoever runs them and use Unrestricted.
// The server's scheduler, acting for a submitter, uses Confined: only
// regular files and directories whose real path (symlinks resolved) lies
// below a root the server itself controls. The scheduler chooses the policy
// for a submission in one place (scheduler.Loop.serverFilePolicy).
package serverfs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
)

// ErrNotPermitted is the one error a refused path yields: a path outside
// the roots, a symlink leaving them, a file that is not regular, or no
// policy at all. Its text is the same for every refusal (it reaches users);
// the reason is logged on the server only.
var ErrNotPermitted = errors.New("not a file the server staged")

// ErrNotLocal is wrapped by the error for a location with a scheme other
// than file:// (ws://, shock://, http(s)://, s3://...).
var ErrNotLocal = errors.New("not a local file")

// Policy decides which local paths the server may read. A nil *Policy
// allows none.
type Policy struct {
	unrestricted bool
	roots        []string
	// refused, when set (Counting), counts refusals instead of logging
	// each one.
	refused *atomic.Int64
}

// Unrestricted returns a policy that allows any path the process can read.
func Unrestricted() *Policy {
	return &Policy{unrestricted: true}
}

// Confined returns a policy that allows only paths whose real path lies
// below one of roots. Relative and empty roots are ignored.
func Confined(roots ...string) *Policy {
	return (&Policy{}).WithRoots(roots...)
}

// IsUnrestricted reports whether p allows any path.
func (p *Policy) IsUnrestricted() bool {
	return p != nil && p.unrestricted
}

// WithRoots returns a copy of p that also allows roots (each as given and,
// when it exists, with its symlinks resolved). An unrestricted policy is
// returned unchanged.
func (p *Policy) WithRoots(roots ...string) *Policy {
	if p == nil {
		p = &Policy{}
	}
	if p.unrestricted {
		return p
	}
	q := &Policy{roots: append([]string(nil), p.roots...)}
	for _, r := range roots {
		if r == "" || !filepath.IsAbs(r) {
			continue
		}
		q.roots = append(q.roots, filepath.Clean(r))
		if real, err := filepath.EvalSymlinks(r); err == nil && real != filepath.Clean(r) {
			q.roots = append(q.roots, real)
		}
	}
	return q
}

func (p *Policy) refuse(path, reason string) error {
	if p != nil && p.refused != nil {
		p.refused.Add(1)
		return ErrNotPermitted
	}
	slog.Default().Warn("server file access refused", "path", path, "reason", reason)
	return ErrNotPermitted
}

// Counting returns a copy of p that does not log its refusals but counts
// them, and a function returning the count: for a caller that reports
// many lookups at once.
func (p *Policy) Counting() (*Policy, func() int64) {
	q := &Policy{refused: new(atomic.Int64)}
	if p != nil {
		q.unrestricted, q.roots = p.unrestricted, p.roots
	}
	return q, q.refused.Load
}

// OpenReal is Open that also returns the file's real path (symlinks
// resolved, cleaned), checked to name the opened file.
func (p *Policy) OpenReal(path string) (*os.File, string, error) {
	path = strings.TrimPrefix(path, "file://")
	var real string
	if p.IsUnrestricted() {
		r, err := filepath.EvalSymlinks(path)
		if err != nil {
			return nil, "", err
		}
		real = r
	} else {
		root, rel, err := p.resolve(path)
		if err != nil {
			return nil, "", err
		}
		real = filepath.Join(root, rel)
	}
	f, err := p.Open(real)
	if err != nil {
		return nil, "", err
	}
	fi, err1 := f.Stat()
	ri, err2 := os.Stat(real)
	if err1 != nil || err2 != nil || !os.SameFile(fi, ri) {
		f.Close()
		return nil, "", p.refuse(path, "changed while opened")
	}
	return f, real, nil
}

// notFound is the error for a path below a root that does not exist.
func notFound(path string) error {
	return fmt.Errorf("file not found: %s: %w", path, fs.ErrNotExist)
}

// resolve maps path (absolute, or a file:// location) to the root it lies
// below and the symlink-free path relative to that root. Nothing outside
// the roots is opened: the path as given must be below a root before any
// file system call. A path below a root that does not exist is notFound,
// told apart from a refusal only when the lookup never left the root.
func (p *Policy) resolve(path string) (root, rel string, err error) {
	if p == nil {
		return "", "", p.refuse(path, "no policy")
	}
	if strings.Contains(path, "://") {
		return "", "", fmt.Errorf("%w: %s", ErrNotLocal, path)
	}
	if !filepath.IsAbs(path) {
		return "", "", p.refuse(path, "relative path")
	}
	lexRoot, lexRel, ok := p.below(filepath.Clean(path))
	if !ok {
		return "", "", p.refuse(path, "outside the server's roots")
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && missingBelow(lexRoot, lexRel) {
			return "", "", notFound(path)
		}
		return "", "", p.refuse(path, err.Error())
	}
	root, rel, ok = p.below(real)
	if !ok {
		return "", "", p.refuse(path, "resolves outside the server's roots")
	}
	return root, rel, nil
}

// missingBelow reports whether rel does not exist below root, looked up
// without leaving root.
func missingBelow(root, rel string) bool {
	r, err := os.OpenRoot(root)
	if err != nil {
		return false
	}
	defer r.Close()
	_, err = r.Lstat(rel)
	return errors.Is(err, fs.ErrNotExist)
}

// below returns the first root path lies strictly below, and the relative
// path from it.
func (p *Policy) below(path string) (root, rel string, ok bool) {
	for _, root := range p.roots {
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		return root, rel, true
	}
	return "", "", false
}

// Open opens a regular file for reading. The open is non-blocking (a FIFO
// cannot stall the caller) and anything but a regular file is refused,
// under either policy. Under a confined policy the file is opened through
// os.Root, so a component replaced by a symlink after the check is not
// followed out of the root.
func (p *Policy) Open(path string) (*os.File, error) {
	path = strings.TrimPrefix(path, "file://")
	var f *os.File
	if p.IsUnrestricted() {
		var err error
		if f, err = os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0); err != nil {
			return nil, err
		}
	} else {
		root, rel, err := p.resolve(path)
		if err != nil {
			return nil, err
		}
		r, err := os.OpenRoot(root)
		if err != nil {
			return nil, p.refuse(path, err.Error())
		}
		defer r.Close()
		if f, err = r.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0); err != nil {
			return nil, p.refuse(path, err.Error())
		}
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, p.refuse(path, "not a regular file")
	}
	return f, nil
}

// ReadLimited returns at most max bytes of the regular file at path. Under
// an unrestricted policy any path is opened (the standalone runner's and
// the workers' loadContents), but non-blocking and only a regular file, so
// a FIFO or device cannot hold the caller; the limit applies either way.
func (p *Policy) ReadLimited(path string, max int64) ([]byte, error) {
	path = strings.TrimPrefix(path, "file://")
	var f *os.File
	var err error
	if p.IsUnrestricted() {
		f, err = openRegular(path)
	} else {
		f, err = p.Open(path)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, max))
	if err != nil {
		return nil, fmt.Errorf("read file contents: %w", err)
	}
	return data, nil
}

// openRegular opens path non-blocking and returns it only when it is a
// regular file.
func openRegular(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("not a regular file: %s", path)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Stat returns the file information of path (symlinks followed within the
// roots), for a regular file or a directory.
func (p *Policy) Stat(path string) (fs.FileInfo, error) {
	path = strings.TrimPrefix(path, "file://")
	if p.IsUnrestricted() {
		return os.Stat(path)
	}
	root, rel, err := p.resolve(path)
	if err != nil {
		return nil, err
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, p.refuse(path, err.Error())
	}
	defer r.Close()
	info, err := r.Stat(rel)
	if err != nil {
		return nil, p.refuse(path, err.Error())
	}
	if !info.Mode().IsRegular() && !info.IsDir() {
		return nil, p.refuse(path, "not a regular file or directory")
	}
	return info, nil
}

// ReadDir lists the directory at path, sorted by name.
func (p *Policy) ReadDir(path string) ([]fs.DirEntry, error) {
	return p.ReadDirN(path, -1)
}

// ReadDirN lists at most n entries of the directory at path (all when
// n <= 0), sorted by name; a caller asking for one more than it accepts
// learns that a directory is too large without reading all of it.
func (p *Policy) ReadDirN(path string, n int) ([]fs.DirEntry, error) {
	path = strings.TrimPrefix(path, "file://")
	var f *os.File
	if p.IsUnrestricted() {
		var err error
		if f, err = os.Open(path); err != nil {
			return nil, err
		}
	} else {
		root, rel, err := p.resolve(path)
		if err != nil {
			return nil, err
		}
		r, err := os.OpenRoot(root)
		if err != nil {
			return nil, p.refuse(path, err.Error())
		}
		defer r.Close()
		if f, err = r.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0); err != nil {
			return nil, p.refuse(path, err.Error())
		}
		if info, err := f.Stat(); err != nil || !info.IsDir() {
			f.Close()
			return nil, p.refuse(path, "not a directory")
		}
	}
	defer f.Close()
	entries, err := f.ReadDir(n)
	if err != nil && !(errors.Is(err, io.EOF) && n > 0) {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	return entries, nil
}
