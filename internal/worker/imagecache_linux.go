//go:build linux

package worker

import (
	"fmt"
	"os"
	"syscall"
)

// fileIdentity returns a key that changes whenever the file is replaced or
// modified in place: device, inode, size, mtime and ctime. ok is false when
// the platform cannot supply it (the cache is then bypassed).
func fileIdentity(path string) (key string, ok bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", false
	}
	st, isStat := fi.Sys().(*syscall.Stat_t)
	if !isStat {
		return "", false
	}
	return fmt.Sprintf("%d:%d:%d:%d.%d:%d.%d", st.Dev, st.Ino, st.Size,
		st.Mtim.Sec, st.Mtim.Nsec, st.Ctim.Sec, st.Ctim.Nsec), true
}

// portableIdentity is fileIdentity without the device number, for the
// persistent digest file shared by workers on several hosts: an NFS file has
// the same inode, size, mtime and ctime on every client, but its st_dev
// depends on the client's mount. Replacing or modifying the file still
// changes the key (new inode, or new ctime, which users cannot set back).
func portableIdentity(path string) (key string, ok bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", false
	}
	st, isStat := fi.Sys().(*syscall.Stat_t)
	if !isStat {
		return "", false
	}
	return fmt.Sprintf("%d:%d:%d.%d:%d.%d", st.Ino, st.Size,
		st.Mtim.Sec, st.Mtim.Nsec, st.Ctim.Sec, st.Ctim.Nsec), true
}

// fileOwnerUID returns the owner uid of path.
func fileOwnerUID(fi os.FileInfo) (int, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(st.Uid), true
}
