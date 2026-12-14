// Package loadcontents provides CWL loadContents functionality with 64KB limit.
// Per CWL v1.2 spec, loadContents MUST fail if the file exceeds 64KB.
//
// Which local files may be read is a Policy. Tool execution (the worker, the
// server host executors) and the standalone cwl-runner read any file the
// process can read (Process, Unrestricted): they run a tool on the files of
// whoever runs it. The server's scheduler, which evaluates loadContents for
// workflow inputs, step inputs and ExpressionTools on behalf of a submitter,
// reads only files below roots the server itself controls (Confined); its
// policy is chosen in one place, scheduler.Loop.loadContentsPolicy.
package loadcontents

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// MaxSize is the maximum file size for loadContents (64KB per CWL spec).
const MaxSize = 64 * 1024

// ErrNotPermitted is returned by Policy.Read for a file the policy does not
// allow: not below an allowed root, not a regular file, or no policy at all.
var ErrNotPermitted = errors.New("loadContents is applied only to files the server staged")

// Policy decides which local files loadContents reads. A nil *Policy reads
// nothing.
type Policy struct {
	unrestricted bool
	roots        []string
}

// Unrestricted returns a policy that reads any file the process can read.
func Unrestricted() *Policy {
	return &Policy{unrestricted: true}
}

// Confined returns a policy that reads only regular files whose real path
// (symlinks resolved) lies below one of roots. Relative and empty roots are
// ignored.
func Confined(roots ...string) *Policy {
	return (&Policy{}).WithRoots(roots...)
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

// Read returns the first MaxSize+1 bytes of the file at path (an absolute
// path, or a file:// location), so a caller can tell a file over the limit
// without trusting its reported size. Under a confined policy the path must
// lie below an allowed root, every symlink on the way must stay below that
// root, and the file must be a regular file; otherwise the error wraps
// ErrNotPermitted and nothing outside the root is opened.
func (p *Policy) Read(path string) ([]byte, error) {
	path = strings.TrimPrefix(path, "file://")
	if p == nil {
		return nil, ErrNotPermitted
	}
	if p.unrestricted {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return readLimited(f)
	}

	if strings.Contains(path, "://") {
		// Another scheme (ws://, shock://, http://): not a local file, and
		// unreadable here under either policy.
		return nil, fmt.Errorf("not a local file: %s", path)
	}
	if !filepath.IsAbs(path) {
		return nil, ErrNotPermitted
	}
	// Nothing outside the roots is looked at: the path as given must be
	// below a root before any file system call.
	if _, _, ok := p.below(filepath.Clean(path)); !ok {
		return nil, ErrNotPermitted
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotPermitted, err)
	}
	root, rel, ok := p.below(real)
	if !ok {
		return nil, ErrNotPermitted
	}
	return readBelow(root, rel)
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

// readBelow opens rel (a path without symlinks) inside root through os.Root,
// which refuses any path that resolves outside root, so a component replaced
// by a symlink after the check is not followed out of it. O_NONBLOCK keeps a
// FIFO from blocking the open; it is then refused as not a regular file.
func readBelow(root, rel string) ([]byte, error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	f, err := r.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotPermitted, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, ErrNotPermitted
	}
	return readLimited(f)
}

func readLimited(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxSize+1))
	if err != nil {
		return nil, fmt.Errorf("read file contents: %w", err)
	}
	return data, nil
}

// Process loads file contents into File objects with 64KB limit enforcement,
// reading any local file (Unrestricted). Returns an error if any file exceeds
// the 64KB limit.
func Process(val any, cwlDir string) (any, error) {
	return Unrestricted().Process(val, cwlDir)
}

// Process loads file contents into File objects with 64KB limit enforcement,
// reading only the files p allows. Returns an error if any file exceeds the
// 64KB limit or cannot be read; a file p does not allow is an error wrapping
// ErrNotPermitted.
func (p *Policy) Process(val any, cwlDir string) (any, error) {
	switch v := val.(type) {
	case map[string]any:
		if class, ok := v["class"].(string); ok && class == "File" {
			return p.processFile(v, cwlDir)
		}
		return val, nil

	case []any:
		// Process array of Files.
		result := make([]any, len(v))
		for i, item := range v {
			processed, err := p.Process(item, cwlDir)
			if err != nil {
				return nil, err
			}
			result[i] = processed
		}
		return result, nil

	default:
		return val, nil
	}
}

// processFile loads contents of a single File object.
func (p *Policy) processFile(fileObj map[string]any, cwlDir string) (map[string]any, error) {
	// Get the file path.
	path := ""
	if s, ok := fileObj["path"].(string); ok {
		path = s
	} else if loc, ok := fileObj["location"].(string); ok {
		path = strings.TrimPrefix(loc, "file://")
	}
	if path == "" {
		return nil, fmt.Errorf("File object has no path or location")
	}

	// Resolve relative paths.
	if !filepath.IsAbs(path) && cwlDir != "" {
		path = filepath.Join(cwlDir, path)
	}

	// Check file size - MUST fail if > 64KB per CWL spec. The reported size
	// is checked first for a clear message; the read limit below also
	// catches files whose reported size is wrong (e.g. 0 for special files).
	if p != nil && p.unrestricted {
		info, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("stat file: %w", err)
		}
		if info.Size() > MaxSize {
			return nil, fmt.Errorf("loadContents: file %q is %d bytes, exceeds 64KB limit", path, info.Size())
		}
	}

	content, err := p.Read(path)
	if err != nil {
		return nil, err
	}
	if len(content) > MaxSize {
		return nil, fmt.Errorf("loadContents: file %q exceeds 64KB limit", path)
	}

	// Create a copy of the map with contents added.
	result := make(map[string]any)
	for k, val := range fileObj {
		result[k] = val
	}
	result["contents"] = string(content)
	return result, nil
}

// HasContents reports whether v (a File object) already carries a contents
// string, so no read is needed to provide it.
func HasContents(v map[string]any) bool {
	_, ok := v["contents"].(string)
	return ok
}
