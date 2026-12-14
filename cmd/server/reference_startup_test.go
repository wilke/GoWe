package main

import (
	"os"
	"strings"
	"testing"

	"github.com/me/gowe/internal/server"
)

// Without a home directory the credential files cannot be excluded:
// --reference-dirs fails closed.
func TestReferenceDirSecrets_NoHome(t *testing.T) {
	if _, _, err := referenceDirSecrets("", ""); err == nil || !strings.Contains(err.Error(), "home directory") {
		t.Errorf("err = %v, want a refusal naming the home directory", err)
	}
}

// A percent-encoded SQLite file: URI names its decoded file.
func TestSQLiteFilePath_PercentDecoded(t *testing.T) {
	if got := sqliteFilePath("file:/srv/my%20db/gowe.db?mode=rwc"); got != "/srv/my db/gowe.db" {
		t.Errorf("sqliteFilePath = %q, want the decoded path", got)
	}
}

// Kernel and runtime file systems are never reference dirs.
func TestResolveReferenceDirs_SystemDirs(t *testing.T) {
	for _, d := range []string{"/proc", "/sys", "/dev", "/run", "/sys/kernel", "/dev/shm"} {
		info, err := os.Lstat(d)
		if err != nil || !info.IsDir() {
			continue
		}
		if _, err := server.ResolveReferenceDirs([]string{d}, nil, nil, nil); err == nil || !strings.Contains(err.Error(), "system directory") {
			t.Errorf("%s: err = %v, want the system directory refusal", d, err)
		}
	}
}
