package iwdr

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/me/gowe/internal/fileliteral"
)

// writeIWDFile writes content to a file in the work directory.
// name must stay inside workDir (see localDest).
func writeIWDFile(workDir, name, content string) error {
	outPath, err := localDest(workDir, name)
	if err != nil {
		return err
	}
	return os.WriteFile(outPath, []byte(content), 0644)
}

// writeIWDFileWithMounts writes content to a file and handles absolute paths for containers.
// If name is an absolute path and copyForContainer is true, the file is written to workDir
// but a ContainerMount is returned to mount it at the absolute path inside the container.
// allowAbsoluteEntryname is validated upstream; this function trusts it.
func writeIWDFileWithMounts(workDir, name, content string, copyForContainer bool, allowAbsoluteEntryname bool) ([]ContainerMount, error) {
	// Handle absolute path for container execution.
	if copyForContainer && strings.HasPrefix(name, "/") {
		// Write to a staging file in workDir, return mount for container.
		// Use the basename for local storage.
		containerPath, err := containerEntryPath(name)
		if err != nil {
			return nil, err
		}
		stagePath, err := mountStagePath(workDir, containerPath)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(stagePath, []byte(content), 0644); err != nil {
			return nil, fmt.Errorf("write staged file for %q: %w", name, err)
		}
		return []ContainerMount{{
			HostPath:      stagePath,
			ContainerPath: containerPath,
			IsDirectory:   false,
		}}, nil
	}

	// Normal case: write to workDir with the given name.
	if err := writeIWDFile(workDir, relativeEntryname(name), content); err != nil {
		return nil, err
	}
	return nil, nil
}

// copyFile copies a regular file from src to dst with write permissions.
// src (a symlink is followed) must be a regular file: anything else (FIFO,
// socket, device) is refused before it is opened, and the open is
// non-blocking as a second guard. A symlink at dst is replaced, never
// written through. Errors carry no host path: callers name the entry.
func copyFile(src, dst string) error {
	if fi, err := os.Stat(src); err != nil {
		return pathless(err)
	} else if !fi.Mode().IsRegular() {
		return fmt.Errorf("not a regular file")
	}
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return pathless(err)
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return pathless(err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("not a regular file")
	}
	if err := removeSymlink(dst); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return pathless(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return pathless(err)
	}
	return pathless(out.Close())
}

// copyDir is copyTree without options.
func copyDir(src, dst string) error {
	return copyTree(src, dst, treeOptions{})
}

// treeOptions are the options of one copyTree.
type treeOptions struct {
	// check, when not nil (a worker with --input-root), is called with the
	// real path of every file outside the tree that a symlink leads to.
	check func(string) error
	// avoid are directories (the task's working directory) the copied tree
	// must not contain.
	avoid []string
	// budget, when not nil, bounds the entries and bytes copied.
	budget *copyBudget
}

// Bounds of the tool-document entries copied for InitialWorkDirRequirement
// on a confined run (copyBudget), per Stage call: the server's entry limit
// for expression results and its limit of bytes hashed per call.
// Variables only so that tests can lower them.
var (
	maxLiteralCopyEntries int64 = fileliteral.ServerMaxEntries
	maxLiteralCopyBytes   int64 = fileliteral.ServerMaxHashTotalBytes
)

// copyBudget is what is left to copy: entries (files, directories, links)
// and bytes of file content.
type copyBudget struct {
	entries, bytes int64
}

func newCopyBudget() *copyBudget {
	return &copyBudget{entries: maxLiteralCopyEntries, bytes: maxLiteralCopyBytes}
}

// take charges one entry of size bytes; nil budget: no limit.
func (b *copyBudget) take(size int64) error {
	if b == nil {
		return nil
	}
	b.entries--
	b.bytes -= size
	if b.entries < 0 {
		return fmt.Errorf("more than %d entries to copy (the limit for files written in the tool document)", maxLiteralCopyEntries)
	}
	if b.bytes < 0 {
		return fmt.Errorf("more than %d bytes to copy (the limit for files written in the tool document)", maxLiteralCopyBytes)
	}
	return nil
}

// realDest returns the real path dst will have: the real path of its
// deepest existing ancestor joined with the rest (dst is cleaned first: it
// is always a path GoWe built).
func realDest(dst string) (string, error) {
	p := filepath.Clean(dst)
	var rest []string
	for {
		real, err := realPath(p)
		if err == nil {
			return filepath.Join(append([]string{real}, rest...)...), nil
		}
		parent := filepath.Dir(p)
		if parent == p {
			return "", err
		}
		rest = append([]string{filepath.Base(p)}, rest...)
		p = parent
	}
}

// copyTree recursively copies the directory src, a job input or an entry
// source the source policy accepted, to dst with write permissions. src
// itself may be a symlink (a staged input): the tree is its target. Regular
// files and directories are copied. A symlink whose target lies inside the
// tree is resolved: a file target is copied, a directory target is
// recreated as a relative link. A symlink to a regular file outside the
// tree is followed and the file copied (a job may name any readable path as
// an input anyway). Any other entry fails the copy with an error naming it
// relative to src: a dangling symlink, a FIFO, socket or device, and a
// symlink to a directory or special file outside the tree. opts.check, when
// not nil (a worker with --input-root), is called with the real path of every
// file outside the tree that a symlink leads to before it is copied; an
// error fails the copy (without naming the target). A tree that contains
// the destination or one of opts.avoid is refused before anything is
// written, and opts.budget, when set, bounds what is copied.
func copyTree(src, dst string, opts treeOptions) error {
	root, err := filepath.EvalSymlinks(src)
	if err != nil {
		return fmt.Errorf("copy directory: %w", pathless(err))
	}
	realDst, err := realDest(dst)
	if err != nil {
		return fmt.Errorf("copy directory: destination: %w", pathless(err))
	}
	if realDst == root || withinAny([]string{root}, realDst) {
		return fmt.Errorf("copy directory: the source directory contains the destination")
	}
	for _, a := range opts.avoid {
		if ra, err := realPath(a); err == nil && (ra == root || withinAny([]string{root}, ra)) {
			return fmt.Errorf("copy directory: the source directory contains the task's working directory")
		}
	}
	srcInfo, err := os.Stat(root)
	if err != nil {
		return fmt.Errorf("copy directory: %w", pathless(err))
	}
	if !srcInfo.IsDir() {
		return fmt.Errorf("copy directory: source is not a directory")
	}
	if err := removeSymlink(dst); err != nil {
		return err
	}
	if err := os.MkdirAll(dst, srcInfo.Mode()|0755); err != nil {
		return fmt.Errorf("copy directory: %w", pathless(err))
	}
	c := &treeCopy{root: root, followFiles: true, check: opts.check, budget: opts.budget}
	return c.entries(root, dst, "")
}

// CopyDirContents copies the contents of src directory into dst directory:
// the copy-back of a tool-written output directory. Unlike copyDir, this
// does not create a subdirectory with the source name. src must be a real
// directory, not a symlink, and nothing outside it is read: a symlink
// leaving the tree fails the copy like the other entries copyTree refuses.
func CopyDirContents(src, dst string) error {
	fi, err := os.Lstat(src)
	if err != nil {
		return fmt.Errorf("copy output directory: %w", pathless(err))
	}
	if !fi.IsDir() {
		return fmt.Errorf("copy output directory: source is not a directory")
	}
	root, err := filepath.EvalSymlinks(src)
	if err != nil {
		return fmt.Errorf("copy output directory: %w", pathless(err))
	}
	if realDst, err := realDest(dst); err != nil {
		return fmt.Errorf("copy output directory: destination: %w", pathless(err))
	} else if realDst == root || withinAny([]string{root}, realDst) {
		return fmt.Errorf("copy output directory: the source directory contains the destination")
	}
	c := &treeCopy{root: root}
	return c.entries(root, dst, "")
}

// treeCopy is one copyTree / CopyDirContents run.
type treeCopy struct {
	root        string             // real path of the copied tree
	followFiles bool               // follow links to regular files outside root (input copies)
	check       func(string) error // checks a followed file outside root; nil = none
	budget      *copyBudget        // bounds entries and bytes; nil = none
}

// entries copies the entries of the real directory dir into dst; rel is
// dir's path relative to the copied tree, for error messages.
func (c *treeCopy) entries(dir, dst, rel string) error {
	list, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("copy directory: %q: %w", rel, pathless(err))
	}
	for _, entry := range list {
		srcPath := filepath.Join(dir, entry.Name())
		dstPath := filepath.Join(dst, entry.Name())
		entryRel := filepath.Join(rel, entry.Name())
		var size int64
		if entry.Type().IsRegular() && c.budget != nil {
			if fi, err := entry.Info(); err == nil {
				size = fi.Size()
			}
		}
		if err := c.budget.take(size); err != nil {
			return fmt.Errorf("copy directory: %w", err)
		}
		switch t := entry.Type(); {
		case t.IsDir():
			if err := c.dir(srcPath, dstPath, entryRel); err != nil {
				return err
			}
		case t.IsRegular():
			if err := copyFile(srcPath, dstPath); err != nil {
				return fmt.Errorf("copy directory: %q: %w", entryRel, err)
			}
		case t&os.ModeSymlink != 0:
			if err := c.link(srcPath, dstPath, entryRel); err != nil {
				return err
			}
		default:
			return fmt.Errorf("copy directory: %q is not a regular file, directory or symlink", entryRel)
		}
	}
	return nil
}

// dir copies the real directory src to dst.
func (c *treeCopy) dir(src, dst, rel string) error {
	info, err := os.Stat(src)
	if err != nil {
		return fmt.Errorf("copy directory: %q: %w", rel, pathless(err))
	}
	if err := removeSymlink(dst); err != nil {
		return err
	}
	if err := os.MkdirAll(dst, info.Mode()|0755); err != nil {
		return fmt.Errorf("copy directory: %q: %w", rel, pathless(err))
	}
	return c.entries(src, dst, rel)
}

// link copies the symlink at link to dst.
func (c *treeCopy) link(link, dst, rel string) error {
	target, err := filepath.EvalSymlinks(link)
	if err != nil {
		return fmt.Errorf("copy directory: %q is a dangling symlink", rel)
	}
	fi, err := os.Stat(target)
	if err != nil {
		return fmt.Errorf("copy directory: symlink %q: %w", rel, pathless(err))
	}
	inside := withinAny([]string{c.root}, target)
	switch {
	case fi.IsDir() && inside:
		relTarget, err := filepath.Rel(filepath.Dir(link), target)
		if err != nil {
			return fmt.Errorf("copy directory: symlink %q: %w", rel, err)
		}
		if err := removeSymlink(dst); err != nil {
			return err
		}
		if err := os.Symlink(relTarget, dst); err != nil {
			return fmt.Errorf("copy directory: symlink %q: %w", rel, pathless(err))
		}
		return nil
	case !inside && !c.followFiles:
		return fmt.Errorf("copy directory: symlink %q points outside the copied directory", rel)
	case fi.IsDir():
		// Not followed: a linked directory outside could pull in any tree,
		// the destination's own ancestors included.
		return fmt.Errorf("copy directory: symlink %q points to a directory outside the copied directory", rel)
	case fi.Mode().IsRegular():
		if !inside && c.check != nil {
			// The message names no host path (the target's real path).
			if c.check(target) != nil {
				return fmt.Errorf("copy directory: symlink %q leads to a file outside the worker's input roots (the worker operator can allow its directory with --input-root)", rel)
			}
		}
		if err := c.budget.take(fi.Size()); err != nil {
			return fmt.Errorf("copy directory: %w", err)
		}
		if err := copyFile(target, dst); err != nil {
			return fmt.Errorf("copy directory: symlink %q: %w", rel, err)
		}
		return nil
	default:
		return fmt.Errorf("copy directory: symlink %q points to a special file", rel)
	}
}

// removeSymlink removes path when it is a symlink, so that a copy never
// writes through a link placed in the destination tree.
func removeSymlink(path string) error {
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		if err := os.Remove(path); err != nil {
			return fmt.Errorf("replace symlink: %w", pathless(err))
		}
	}
	return nil
}

// pathless returns err without the host path an *fs.PathError or
// *os.LinkError carries, so that an error reaching a task's report names no
// host path; nil stays nil.
func pathless(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return fmt.Errorf("%s: %w", pe.Op, pe.Err)
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return fmt.Errorf("%s: %w", le.Op, le.Err)
	}
	return err
}
