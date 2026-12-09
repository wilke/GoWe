//go:build unix

package staging

import "syscall"

// shockOpenNoFollow is added to the flags of a download's temporary file:
// the open fails on a symbolic link.
const shockOpenNoFollow = syscall.O_NOFOLLOW
