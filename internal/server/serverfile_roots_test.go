package server

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestLoadContentsRoots(t *testing.T) {
	tests := []struct {
		name string
		cfg  *FileUploadConfig
		want []string
	}{
		{"no file proxy", nil, nil},
		{"file proxy disabled", &FileUploadConfig{Enabled: false, Backend: "local", Local: LocalUploadConfig{Dir: "/up"}}, nil},
		{"local uploads and download dirs", &FileUploadConfig{Enabled: true, Backend: "local", Local: LocalUploadConfig{Dir: "/up"},
			AllowedDownloadDirs: []string{"/up", "/stage-out"}}, []string{"/up", "/up", "/stage-out"}},
		{"shock uploads: download dirs only", &FileUploadConfig{Enabled: true, Backend: "shock", Local: LocalUploadConfig{Dir: "/up"},
			AllowedDownloadDirs: []string{"/stage-out"}}, []string{"/stage-out"}},
		{"relative download dir: made absolute", &FileUploadConfig{Enabled: true, Backend: "shock",
			AllowedDownloadDirs: []string{"rel/out"}}, []string{mustAbs(t, "rel/out")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{fileUploadConfig: tt.cfg}
			if got := s.serverFileRoots(); !slices.Equal(got, tt.want) {
				t.Errorf("serverFileRoots() = %v, want %v", got, tt.want)
			}
		})
	}
}

func mustAbs(t *testing.T, p string) string {
	t.Helper()
	abs, err := filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	return abs
}
