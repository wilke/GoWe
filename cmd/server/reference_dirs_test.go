package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/me/gowe/internal/server"
)

// The download directories checked against --reference-dirs are the ones
// the file proxy uses: trimmed, defaulting to the upload directory.
func TestParseDownloadDirs_ReferenceOverlap(t *testing.T) {
	ref := t.TempDir()
	if got := parseDownloadDirs(" "+ref+" , ,/b", ""); !slices.Equal(got, []string{ref, "/b"}) {
		t.Errorf("parseDownloadDirs = %q", got)
	}
	if got := parseDownloadDirs("", "/up"); !slices.Equal(got, []string{"/up"}) {
		t.Errorf("default = %q, want the upload dir", got)
	}
	_, err := server.ResolveReferenceDirs([]string{ref}, parseDownloadDirs(" "+ref, ""), nil, nil)
	if err == nil || !strings.Contains(err.Error(), "overlaps") {
		t.Errorf("err = %v, want an overlap with the space-padded download dir", err)
	}
}
