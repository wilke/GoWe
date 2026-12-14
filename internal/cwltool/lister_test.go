package cwltool

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/me/gowe/pkg/cwl"
)

// A Lister bounds a listing by depth and entry count and reports a
// directory it may not read; without one, listings are built as before.
func TestPopulateDirectoryListingsWith_Limits(t *testing.T) {
	root := t.TempDir()
	deep := filepath.Join(root, "a", "b", "c")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if err := os.WriteFile(filepath.Join(root, "f"+strings.Repeat("x", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	defs := map[string]cwl.ToolInputParam{"d": {LoadListing: "deep_listing"}}
	inputs := func() map[string]any {
		return map[string]any{"d": map[string]any{"class": "Directory", "path": root}}
	}
	refused := errors.New("refused")

	tests := []struct {
		name    string
		lister  *Lister
		wantErr error
	}{
		{"within limits", &Lister{ReadDir: os.ReadDir, MaxDepth: 10, MaxEntries: 100}, nil},
		{"too deep", &Lister{ReadDir: os.ReadDir, MaxDepth: 2, MaxEntries: 100}, ErrListingTooLarge},
		{"too many entries", &Lister{ReadDir: os.ReadDir, MaxDepth: 10, MaxEntries: 4}, ErrListingTooLarge},
		{"refused", &Lister{ReadDir: func(string) ([]os.DirEntry, error) { return nil, refused }, MaxDepth: 10, MaxEntries: 100}, refused},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := PopulateDirectoryListingsWith(defs, nil, inputs(), tt.lister)
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}

	in := inputs()
	PopulateDirectoryListingsFromDefs(defs, nil, in, false)
	if l, _ := in["d"].(map[string]any)["listing"].([]any); len(l) != 6 {
		t.Errorf("unbounded listing has %d entries, want 6", len(l))
	}
}
