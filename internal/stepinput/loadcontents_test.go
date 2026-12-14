package stepinput

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/me/gowe/internal/loadcontents"
)

// A step input's loadContents reads only the files the policy allows. A File
// it may not read is passed on without contents, unless the contents are
// needed where the inputs are resolved (valueFrom, ContentsNeeded).
func TestResolveInputs_LoadContentsPolicy(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "in.txt")
	if err := os.WriteFile(inside, []byte("inside-ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	file := func(p string) map[string]any { return map[string]any{"class": "File", "path": p} }
	files := loadcontents.Confined(root)

	tests := []struct {
		name         string
		inp          InputDef
		wfInputs     map[string]any
		stepOutputs  map[string]map[string]any
		needed       bool
		wantErr      bool
		wantContents any
	}{
		{"workflow input below the root", InputDef{ID: "x", Sources: []string{"f"}, LoadContents: true},
			map[string]any{"f": file(inside)}, nil, false, false, "inside-ok"},
		{"workflow input outside: passed on without contents", InputDef{ID: "x", Sources: []string{"f"}, LoadContents: true},
			map[string]any{"f": file(outside)}, nil, false, false, nil},
		{"step output outside: passed on without contents", InputDef{ID: "x", Sources: []string{"a/o"}, LoadContents: true},
			nil, map[string]map[string]any{"a": {"o": file(outside)}}, false, false, nil},
		{"outside with valueFrom: error", InputDef{ID: "x", Sources: []string{"f"}, LoadContents: true, ValueFrom: "$(self)"},
			map[string]any{"f": file(outside)}, nil, false, true, nil},
		{"step output outside, contents needed: error", InputDef{ID: "x", Sources: []string{"a/o"}, LoadContents: true},
			nil, map[string]map[string]any{"a": {"o": file(outside)}}, true, true, nil},
		{"outside but contents already given: kept", InputDef{ID: "x", Sources: []string{"f"}, LoadContents: true, ValueFrom: "$(self)"},
			map[string]any{"f": map[string]any{"class": "File", "path": outside, "contents": "given"}}, nil, true, false, "given"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ResolveInputs([]InputDef{tt.inp}, tt.wfInputs, tt.stepOutputs, Options{Files: files, ContentsNeeded: tt.needed})
			if tt.wantErr {
				if !errors.Is(err, loadcontents.ErrNotPermitted) {
					t.Fatalf("err = %v, want ErrNotPermitted", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			f, _ := got["x"].(map[string]any)
			if f == nil || f["contents"] != tt.wantContents {
				t.Errorf("x = %v, want contents %v", got["x"], tt.wantContents)
			}
		})
	}
}
