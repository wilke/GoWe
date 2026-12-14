package cwlrunner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A basename that is not a plain file name is refused: nothing outside the
// work dir is removed or replaced by a link.
func TestStageRenamedInputs_RefusesNonPlainBasename(t *testing.T) {
	root := t.TempDir()
	workDir := filepath.Join(root, "a", "b", "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(root, "a", "victim.txt")
	src := filepath.Join(root, "submitted.txt")
	for p, c := range map[string]string{victim: "original", src: "other"} {
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	in := map[string]any{"class": "File", "path": src, "secondaryFiles": []any{
		map[string]any{"class": "File", "path": src, "basename": "../../victim.txt"},
	}}
	err := stageRenamedInputs(map[string]any{"in": in}, workDir)
	if err == nil || !strings.Contains(err.Error(), "basename") {
		t.Fatalf("err = %v, want a refused basename", err)
	}
	if fi, err := os.Lstat(victim); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("victim replaced: %v", err)
	}
	if got, _ := os.ReadFile(victim); string(got) != "original" {
		t.Errorf("victim = %q", got)
	}
}
