//go:build !linux

package staging

import "os"

// PreallocateFile reserves nothing on this platform (no fallocate).
func PreallocateFile(f *os.File, size int64) error { return nil }
