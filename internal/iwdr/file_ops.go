package iwdr

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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
// src is opened without blocking and must be a regular file (a FIFO, socket
// or device is refused). A symlink at dst is replaced, never written through.
func copyFile(src, dst string) error {
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("read %s: %w", src, err)
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return fmt.Errorf("read %s: %w", src, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("read %s: not a regular file", src)
	}
	if err := removeSymlink(dst); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return fmt.Errorf("copy %s: %w", src, err)
	}
	return out.Close()
}

// copyDir recursively copies a directory tree with write permissions,
// reading nothing outside it (copyTree without followOutside).
func copyDir(src, dst string) error {
	return copyTree(src, dst, false)
}

// copyTree recursively copies the directory src to dst with write
// permissions. Only regular files, directories and symlinks are copied;
// other entries (FIFOs, sockets, devices) are skipped with a WARN. A symlink
// whose target lies inside src is resolved: a file target is copied, a
// directory target is recreated as a relative link. A symlink to a target
// outside src, or a dangling one, is skipped with a WARN, unless
// followOutside is set (the standalone runner's own files): then a regular
// file target is copied.
func copyTree(src, dst string, followOutside bool) error {
	root, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	srcInfo, err := os.Stat(root)
	if err != nil {
		return err
	}
	if !srcInfo.IsDir() {
		return fmt.Errorf("%s is not a directory", src)
	}
	if err := removeSymlink(dst); err != nil {
		return err
	}
	if err := os.MkdirAll(dst, srcInfo.Mode()|0755); err != nil {
		return err
	}
	return copyTreeEntries(root, root, dst, followOutside)
}

// copyTreeEntries copies the entries of dir, a real directory inside root,
// into dst.
func copyTreeEntries(root, dir, dst string, followOutside bool) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		srcPath := filepath.Join(dir, entry.Name())
		dstPath := filepath.Join(dst, entry.Name())
		switch t := entry.Type(); {
		case t.IsDir():
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if err := removeSymlink(dstPath); err != nil {
				return err
			}
			if err := os.MkdirAll(dstPath, info.Mode()|0755); err != nil {
				return err
			}
			if err := copyTreeEntries(root, srcPath, dstPath, followOutside); err != nil {
				return err
			}
		case t.IsRegular():
			if err := copyFile(srcPath, dstPath); err != nil {
				return err
			}
		case t&os.ModeSymlink != 0:
			if err := copyTreeLink(root, srcPath, dstPath, followOutside); err != nil {
				return err
			}
		default:
			slog.Warn("skipping special file while copying a directory", "path", srcPath, "type", t.String())
		}
	}
	return nil
}

// copyTreeLink copies the symlink link, found inside root, to dst.
func copyTreeLink(root, link, dst string, followOutside bool) error {
	target, err := filepath.EvalSymlinks(link)
	if err != nil {
		slog.Warn("skipping dangling symlink while copying a directory", "path", link)
		return nil
	}
	inside := withinAny([]string{root}, target)
	if !inside && !followOutside {
		slog.Warn("skipping symlink to a target outside the copied directory", "path", link)
		return nil
	}
	fi, err := os.Stat(target)
	if err != nil {
		return err
	}
	switch {
	case fi.IsDir() && inside:
		rel, err := filepath.Rel(filepath.Dir(link), target)
		if err != nil {
			return err
		}
		if err := removeSymlink(dst); err != nil {
			return err
		}
		return os.Symlink(rel, dst)
	case fi.Mode().IsRegular():
		return copyFile(target, dst)
	default:
		slog.Warn("skipping symlink to a special file or to a directory outside the copied directory", "path", link)
		return nil
	}
}

// CopyDirContents copies the contents of src directory into dst directory.
// Unlike copyDir, this does not create a subdirectory with the source name.
// As with copyDir, nothing outside src is read.
func CopyDirContents(src, dst string) error {
	root, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	return copyTreeEntries(root, root, dst, false)
}

// removeSymlink removes path when it is a symlink, so that a copy never
// writes through a link placed in the destination tree.
func removeSymlink(path string) error {
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		if err := os.Remove(path); err != nil {
			return fmt.Errorf("replace symlink %s: %w", path, err)
		}
	}
	return nil
}
