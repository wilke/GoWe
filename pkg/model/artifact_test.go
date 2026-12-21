package model

import (
	"slices"
	"testing"
)

// EffectiveArtifactFormats: the reported list, else [sif] for a fetching
// worker that reported none (older than the field), else none;
// CanFetchArtifact needs artifact_fetch, the host and the format;
// CanFetchImageFrom is CanFetchArtifact(sif, host).
func TestWorker_CanFetchArtifact(t *testing.T) {
	yes, no := true, false
	const host = "shock.example.org"
	tests := []struct {
		name          string
		w             Worker
		wantFormats   []string
		sif, squashfs bool
	}{
		{"not reported", Worker{}, nil, false, false},
		{"older fetching worker", Worker{ArtifactFetch: &yes, ShockHosts: []string{host}}, []string{"sif"}, true, false},
		{"sif and squashfs", Worker{ArtifactFetch: &yes, ShockHosts: []string{host}, ArtifactFormats: []string{"sif", "squashfs"}}, []string{"sif", "squashfs"}, true, true},
		{"squashfs only", Worker{ArtifactFetch: &yes, ShockHosts: []string{host}, ArtifactFormats: []string{"squashfs"}}, []string{"squashfs"}, false, true},
		{"empty list", Worker{ArtifactFetch: &yes, ShockHosts: []string{host}, ArtifactFormats: []string{}}, []string{}, false, false},
		{"artifact_fetch false", Worker{ArtifactFetch: &no, ShockHosts: []string{host}, ArtifactFormats: []string{"sif", "squashfs"}}, []string{"sif", "squashfs"}, false, false},
		{"another host", Worker{ArtifactFetch: &yes, ShockHosts: []string{"other"}, ArtifactFormats: []string{"sif", "squashfs"}}, []string{"sif", "squashfs"}, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.w.EffectiveArtifactFormats(); !slices.Equal(got, tt.wantFormats) {
				t.Errorf("EffectiveArtifactFormats = %v, want %v", got, tt.wantFormats)
			}
			if got := tt.w.CanFetchImageFrom(host); got != tt.sif {
				t.Errorf("CanFetchImageFrom = %v, want %v", got, tt.sif)
			}
			if got := tt.w.CanFetchArtifact(ArtifactFormatSquashFS, host); got != tt.squashfs {
				t.Errorf("CanFetchArtifact(squashfs) = %v, want %v", got, tt.squashfs)
			}
		})
	}
}

// FetchDatasets returns the fetch entries only, in order; nil-safe.
func TestRuntimeHints_FetchDatasets(t *testing.T) {
	var nilHints *RuntimeHints
	if nilHints.FetchDatasets() != nil {
		t.Error("nil hints have fetch datasets")
	}
	h := &RuntimeHints{RequiredDatasets: []DatasetRequirement{{ID: "a", Mode: "prestage"}, {ID: "b", Mode: "fetch"}, {ID: "c", Mode: "cache"}, {ID: "d", Mode: "fetch"}}}
	got := h.FetchDatasets()
	if len(got) != 2 || got[0].ID != "b" || got[1].ID != "d" {
		t.Errorf("FetchDatasets = %+v, want b, d", got)
	}
}
