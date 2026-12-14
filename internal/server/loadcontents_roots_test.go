package server

import (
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
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{fileUploadConfig: tt.cfg}
			if got := s.loadContentsRoots(); !slices.Equal(got, tt.want) {
				t.Errorf("loadContentsRoots() = %v, want %v", got, tt.want)
			}
		})
	}
}
