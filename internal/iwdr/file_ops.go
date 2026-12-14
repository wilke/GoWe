package iwdr

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
		containerPath := filepath.Clean(name)
		stagePath, err := localDest(workDir, "_mount_"+filepath.Base(containerPath))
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

// copyFile copies a file from src to dst with write permissions.
// A symlink at dst is replaced, never written through.
func copyFile(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("read %s: %w", src, err)
	}
	if err := removeSymlink(dst); err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0644)
}

// copyDir recursively copies a directory tree with write permissions.
func copyDir(src, dst string) error {
	srcInfo, err := os.Stat(src)
	if err != nil {
		return err
	}

	if err := removeSymlink(dst); err != nil {
		return err
	}
	if err := os.MkdirAll(dst, srcInfo.Mode()|0755); err != nil {
		return err
	}

	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		srcPath := filepath.Join(src, entry.Name())
		dstPath := filepath.Join(dst, entry.Name())

		if entry.IsDir() {
			if err := copyDir(srcPath, dstPath); err != nil {
				return err
			}
		} else {
			if err := copyFile(srcPath, dstPath); err != nil {
				return err
			}
		}
	}

	return nil
}

// CopyDirContents copies the contents of src directory into dst directory.
// Unlike copyDir, this does not create a subdirectory with the source name.
func CopyDirContents(src, dst string) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		srcPath := filepath.Join(src, entry.Name())
		dstPath := filepath.Join(dst, entry.Name())

		if entry.IsDir() {
			if err := copyDir(srcPath, dstPath); err != nil {
				return err
			}
		} else {
			if err := copyFile(srcPath, dstPath); err != nil {
				return err
			}
		}
	}

	return nil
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
