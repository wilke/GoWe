//go:build linux

package staging

import (
	"errors"
	"os"
	"syscall"
)

// PreallocateFile reserves size bytes of disk for f (fallocate(2), mode 0:
// the file's size becomes at least size), so a full file system fails the
// caller before a download starts rather than during it. A file system
// without fallocate support is not an error: nothing is reserved there.
func PreallocateFile(f *os.File, size int64) error {
	if size <= 0 {
		return nil
	}
	for {
		err := syscall.Fallocate(int(f.Fd()), 0, 0, size)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOSYS):
			return nil
		}
		return err
	}
}
