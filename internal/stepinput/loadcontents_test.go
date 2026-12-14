package stepinput

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/me/gowe/internal/cwlexpr"
	"github.com/me/gowe/internal/loadcontents"
	"github.com/me/gowe/internal/serverfs"
)

// A step input's loadContents reads only the files the policy allows. A File
// it cannot read (outside the roots, or not a local file) is passed on
// marked unavailable, without contents; a valueFrom reading its contents
// fails with cwlexpr.ErrContentsUnavailable, one not reading them works.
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
	file := func(p string) map[string]any {
		return map[string]any{"class": "File", "path": p, "basename": filepath.Base(p)}
	}
	remote := map[string]any{"class": "File", "location": "shock://h/node/1", "basename": "r.txt"}
	files := serverfs.Confined(root)

	tests := []struct {
		name         string
		inp          InputDef
		wfInputs     map[string]any
		stepOutputs  map[string]map[string]any
		wantErr      error
		wantContents any
		wantMarked   bool
		wantValue    any // when not a File
	}{
		{"workflow input below the root", InputDef{ID: "x", Sources: []string{"f"}, LoadContents: true},
			map[string]any{"f": file(inside)}, nil, nil, "inside-ok", false, nil},
		{"workflow input outside: marked", InputDef{ID: "x", Sources: []string{"f"}, LoadContents: true},
			map[string]any{"f": file(outside)}, nil, nil, nil, true, nil},
		{"step output outside: marked", InputDef{ID: "x", Sources: []string{"a/o"}, LoadContents: true},
			nil, map[string]map[string]any{"a": {"o": file(outside)}}, nil, nil, true, nil},
		{"remote location: marked", InputDef{ID: "x", Sources: []string{"f"}, LoadContents: true},
			map[string]any{"f": remote}, nil, nil, nil, true, nil},
		{"valueFrom reading contents: error", InputDef{ID: "x", Sources: []string{"f"}, LoadContents: true, ValueFrom: "$(self.contents)"},
			map[string]any{"f": file(outside)}, nil, cwlexpr.ErrContentsUnavailable, nil, false, nil},
		{"valueFrom reading contents in a caught block: error", InputDef{ID: "x", Sources: []string{"f"}, LoadContents: true,
			ValueFrom: "${try { return self.contents } catch (e) { return 'x' }}"},
			map[string]any{"f": file(outside)}, nil, cwlexpr.ErrContentsUnavailable, nil, false, nil},
		{"valueFrom not reading contents: works", InputDef{ID: "x", Sources: []string{"f"}, LoadContents: true, ValueFrom: "$(self.basename)"},
			map[string]any{"f": file(outside)}, nil, nil, nil, false, "secret.txt"},
		{"outside but contents already given: kept", InputDef{ID: "x", Sources: []string{"f"}, LoadContents: true, ValueFrom: "$(self)"},
			map[string]any{"f": map[string]any{"class": "File", "path": outside, "contents": "given"}}, nil, nil, "given", false, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ResolveInputs([]InputDef{tt.inp}, tt.wfInputs, tt.stepOutputs, Options{Files: files})
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.wantValue != nil {
				if got["x"] != tt.wantValue {
					t.Errorf("x = %v, want %v", got["x"], tt.wantValue)
				}
				return
			}
			f, _ := got["x"].(map[string]any)
			if f == nil || f["contents"] != tt.wantContents || loadcontents.IsUnavailable(f) != tt.wantMarked {
				t.Errorf("x = %v, want contents %v marked %v", got["x"], tt.wantContents, tt.wantMarked)
			}
		})
	}
}
