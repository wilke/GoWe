package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestResolveReferenceDirs(t *testing.T) {
	base := t.TempDir()
	real, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	mk := func(rel string) string {
		p := filepath.Join(base, rel)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	refs := mk("refs")
	up := mk("up")
	stage := mk("stage/out")
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(refs, link); err != nil {
		t.Fatal(err)
	}
	// A directory reached through a symlinked parent is fine: its real path
	// is stored.
	viaParent := filepath.Join(base, "parentlink")
	if err := os.Symlink(base, viaParent); err != nil {
		t.Fatal(err)
	}
	writable := []string{up, stage, ""}

	tests := []struct {
		name    string
		entries []string
		want    []string
		wantErr string
	}{
		{"none", nil, nil, ""},
		{"one, twice, through a symlinked parent", []string{refs, " ", filepath.Join(viaParent, "refs")}, []string{filepath.Join(real, "refs")}, ""},
		{"relative", []string{"refs"}, nil, "not an absolute path"},
		{"missing", []string{filepath.Join(base, "nope")}, nil, "no such file"},
		{"a file", []string{file}, nil, "not a directory"},
		{"a symlink", []string{link}, nil, "symbolic link"},
		{"root", []string{"/"}, nil, "root directory"},
		{"the upload dir", []string{up}, nil, "overlaps"},
		{"inside a download dir", []string{mk("stage/out/x")}, nil, "overlaps"},
		{"containing a download dir", []string{filepath.Join(base, "stage")}, nil, "overlaps"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ResolveReferenceDirs(tt.entries, writable, nil, nil)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want one with %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

// A reference dir must not contain a server secret file (by real path,
// also one that does not exist yet such as a database's -wal file); one
// next to it, or above it, is fine.
func TestResolveReferenceDirs_SensitiveFiles(t *testing.T) {
	base := t.TempDir()
	refs := filepath.Join(base, "refs")
	if err := os.MkdirAll(filepath.Join(refs, "keys"), 0o755); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(refs, "keys", "token.key")
	if err := os.WriteFile(key, []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "token.key")
	if err := os.WriteFile(outside, []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A secret reached through a symlink that leads into the reference dir.
	linkDir := filepath.Join(base, "etc")
	if err := os.Symlink(filepath.Join(refs, "keys"), linkDir); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name      string
		sensitive []string
		wantErr   bool
	}{
		{"secret inside", []string{key}, true},
		{"secret through a symlink into it", []string{filepath.Join(linkDir, "token.key")}, true},
		{"database -wal not created yet", []string{filepath.Join(refs, "gowe.db-wal")}, true},
		{"secret elsewhere", []string{outside, ""}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ResolveReferenceDirs([]string{refs}, nil, tt.sensitive, nil)
			if tt.wantErr != (err != nil) {
				t.Fatalf("err = %v, want error %v", err, tt.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), refs) {
				t.Errorf("err = %v, want it to name the reference dir", err)
			}
		})
	}
}

// Reference directories are not download directories, nor roots the
// server hands out as its own file roots.
func TestReferenceDirs_NotDownloadable(t *testing.T) {
	up := t.TempDir()
	refs := t.TempDir()
	data := filepath.Join(refs, "genome.fa")
	if err := os.WriteFile(data, []byte(">x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := testServer(
		WithFileUploadConfig(&FileUploadConfig{Enabled: true, Backend: "local", Local: LocalUploadConfig{Dir: up}, AllowedDownloadDirs: []string{up}}),
		WithReferenceDirs([]string{refs}),
	)
	if slices.Contains(srv.serverFileRoots(), refs) {
		t.Errorf("serverFileRoots() = %v, must not hold the reference dir", srv.serverFileRoots())
	}
	req := httptest.NewRequest("GET", "/api/v1/files/download?location="+url.QueryEscape("file://"+data), nil)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "DOWNLOAD_FORBIDDEN") {
		t.Errorf("download of a reference file: status %d, want 403 (%s)", w.Code, w.Body.String())
	}
}
