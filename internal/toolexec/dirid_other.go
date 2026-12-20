//go:build !unix

package toolexec

// statDirID has no (device, inode) identity here: only the path checks of
// ResolveLocalImage apply.
func statDirID(string) (DirID, bool) { return DirID{}, false }
