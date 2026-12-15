package serverfs

import (
	"os"
	"path/filepath"
	"testing"
)

// RemoveSubmissionDirs removes only the named submissions' directories, and
// nothing through a parent that is not the server's private directory.
func TestRemoveSubmissionDirs(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	keep, err := LiteralDir("sub_keep")
	if err != nil {
		t.Fatal(err)
	}
	gone, err := LiteralDir("sub_gone")
	if err != nil {
		t.Fatal(err)
	}
	// The Workspace stage parent is a link to a directory elsewhere.
	elsewhere := t.TempDir()
	victim := filepath.Join(elsewhere, "sub_gone")
	if err := os.Mkdir(victim, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, WSStageParent()); err != nil {
		t.Fatal(err)
	}

	if err := RemoveSubmissionDirs("sub_gone", "", "..", "."); err == nil {
		t.Error("want an error for the linked parent")
	}
	if _, err := os.Lstat(gone); err == nil {
		t.Errorf("%s still there", gone)
	}
	for _, d := range []string{keep, victim, LiteralParent()} {
		if _, err := os.Lstat(d); err != nil {
			t.Errorf("%s removed: %v", d, err)
		}
	}
}
