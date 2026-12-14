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
	"strings"
	"syscall"
)

// ErrNotPermitted is the one error a refused path yields: a path outside
// the roots, a symlink leaving them, a file that is not regular, or no
// policy at all. Its text is the same for every refusal (it reaches users);
// the reason is logged on the server only.
var ErrNotPermitted = errors.New("not a file the server staged")

// Policy decides which local paths the server may read. A nil *Policy
// allows none.
type Policy struct {
	unrestricted bool
	roots        []string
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

func refuse(path, reason string) error {
	slog.Default().Warn("server file access refused", "path", path, "reason", reason)
	return ErrNotPermitted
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
		return "", "", refuse(path, "no policy")
	}
	if strings.Contains(path, "://") {
		return "", "", fmt.Errorf("not a local file: %s", path)
	}
	if !filepath.IsAbs(path) {
		return "", "", refuse(path, "relative path")
	}
	lexRoot, lexRel, ok := p.below(filepath.Clean(path))
	if !ok {
		return "", "", refuse(path, "outside the server's roots")
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && missingBelow(lexRoot, lexRel) {
			return "", "", notFound(path)
		}
		return "", "", refuse(path, err.Error())
	}
	root, rel, ok = p.below(real)
	if !ok {
		return "", "", refuse(path, "resolves outside the server's roots")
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
			return nil, refuse(path, err.Error())
		}
		defer r.Close()
		if f, err = r.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0); err != nil {
			return nil, refuse(path, err.Error())
		}
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, refuse(path, "not a regular file")
	}
	return f, nil
}

// ReadLimited returns at most max bytes of the regular file at path. Under
// an unrestricted policy the file is opened as os.Open would (the standalone
// runner's loadContents is unchanged); the limit applies either way.
func (p *Policy) ReadLimited(path string, max int64) ([]byte, error) {
	path = strings.TrimPrefix(path, "file://")
	var f *os.File
	var err error
	if p.IsUnrestricted() {
		f, err = os.Open(path)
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
		return nil, refuse(path, err.Error())
	}
	defer r.Close()
	info, err := r.Stat(rel)
	if err != nil {
		return nil, refuse(path, err.Error())
	}
	if !info.Mode().IsRegular() && !info.IsDir() {
		return nil, refuse(path, "not a regular file or directory")
	}
	return info, nil
}

// ReadDir lists the directory at path.
func (p *Policy) ReadDir(path string) ([]fs.DirEntry, error) {
	path = strings.TrimPrefix(path, "file://")
	if p.IsUnrestricted() {
		return os.ReadDir(path)
	}
	root, rel, err := p.resolve(path)
	if err != nil {
		return nil, err
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, refuse(path, err.Error())
	}
	defer r.Close()
	f, err := r.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, refuse(path, err.Error())
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.IsDir() {
		return nil, refuse(path, "not a directory")
	}
	return f.ReadDir(-1)
}
