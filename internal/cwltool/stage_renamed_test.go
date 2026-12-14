package cwltool

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A basename that is not a plain file name is refused: nothing outside the
// work dir is removed or replaced by a link.
func TestStageRenamedInputs_RefusesNonPlainBasename(t *testing.T) {
	tests := []struct {
		name  string
		input func(src string) map[string]any
	}{
		{"File", func(src string) map[string]any {
			return map[string]any{"class": "File", "path": src, "basename": "../../victim.txt"}
		}},
		{"secondaryFile", func(src string) map[string]any {
			return map[string]any{"class": "File", "path": src, "secondaryFiles": []any{
				map[string]any{"class": "File", "path": src, "basename": "../../victim.txt"},
			}}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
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
			err := StageRenamedInputs(map[string]any{"in": tt.input(src)}, workDir)
			if err == nil || !strings.Contains(err.Error(), "basename") {
				t.Fatalf("err = %v, want a refused basename", err)
			}
			fi, err := os.Lstat(victim)
			if err != nil || !fi.Mode().IsRegular() {
				t.Fatalf("victim replaced: %v", err)
			}
			if got, _ := os.ReadFile(victim); string(got) != "original" {
				t.Errorf("victim = %q", got)
			}
		})
	}
}

// A plain renamed basename is still linked into the work dir.
func TestStageRenamedInputs_PlainBasename(t *testing.T) {
	workDir := t.TempDir()
	src := filepath.Join(t.TempDir(), "orig.txt")
	if err := os.WriteFile(src, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	in := map[string]any{"class": "File", "path": src, "basename": "renamed.txt"}
	if err := StageRenamedInputs(map[string]any{"in": in}, workDir); err != nil {
		t.Fatal(err)
	}
	if in["path"] != filepath.Join(workDir, "renamed.txt") {
		t.Errorf("path = %v", in["path"])
	}
}
