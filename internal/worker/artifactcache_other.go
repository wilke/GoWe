//go:build !linux

package worker

import "errors"

// fsFreeBytes cannot read the free space here: --artifact-cache-min-free
// then refuses every fetch that needs room (fails closed).
func fsFreeBytes(string) (int64, error) {
	return 0, errors.New("free space not available on this platform")
}
