//go:build unix

package toolexec

import "syscall"

// statDirID returns the (device, inode) identity of path (links followed).
func statDirID(path string) (DirID, bool) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return DirID{}, false
	}
	return DirID{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}, true
}
