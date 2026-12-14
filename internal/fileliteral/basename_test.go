package fileliteral

import (
	"os"
	"path/filepath"
	"testing"
)

// Submission handling materializes literals with MaterializeRecursive into
// the shared $TMPDIR/cwl-literals: a basename that is not a plain file name
// is refused there too, nothing is written and the literal stays as given.
func TestMaterializeRecursive_RefusesNonPlainBasename(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	for _, name := range []string{"../escape", "..", "a/b"} {
		t.Run(name, func(t *testing.T) {
			lit := map[string]any{"class": "File", "contents": "x", "basename": name}
			in := map[string]any{"class": "Directory", "listing": []any{lit}}
			if _, err := MaterializeRecursive(in); err == nil {
				t.Fatalf("basename %q accepted", name)
			}
			if _, has := lit["path"]; has {
				t.Errorf("literal got a path: %v", lit["path"])
			}
			for _, p := range []string{filepath.Join(tmp, "escape"), filepath.Join(tmp, "cwl-literals", "a")} {
				if _, err := os.Lstat(p); err == nil {
					t.Errorf("%s written", p)
				}
			}
		})
	}
}
