//go:build !linux && !darwin

package worker

import "os"

// fileIdentity is unavailable on other platforms; the digest cache is bypassed and every
// token-bearing task re-hashes its image.
func fileIdentity(string) (string, bool) { return "", false }

// portableIdentity is unavailable on other platforms; the persistent digest
// file is then never consulted.
func portableIdentity(string) (string, bool) { return "", false }

func fileOwnerUID(os.FileInfo) (int, bool) { return 0, false }
