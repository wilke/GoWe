package model

import "testing"

func TestJobHasShockLocation(t *testing.T) {
	file := func(key, v string) map[string]any { return map[string]any{"class": "File", key: v} }
	tests := []struct {
		name string
		v    any
		want bool
	}{
		{"nil", nil, false},
		{"plain values", map[string]any{"port": 8000, "s": "shock://h/node/x"}, false},
		{"file location", map[string]any{"in": file("location", "shock://h/node/x")}, true},
		{"file path, upper case", map[string]any{"in": file("path", "SHOCK://h/node/x")}, true},
		{"directory", map[string]any{"in": map[string]any{"class": "Directory", "location": "Shock://h/node/x"}}, true},
		{"array in a record", map[string]any{"r": map[string]any{"a": []any{file("location", "file:///x"), file("location", "shock://h")}}}, true},
		{"secondaryFiles", map[string]any{"in": map[string]any{"class": "File", "location": "file:///x", "secondaryFiles": []any{file("location", "shock://h/node/y")}}}, true},
		{"listing", map[string]any{"in": map[string]any{"class": "Directory", "listing": []any{file("path", "shock://h/node/y")}}}, true},
		{"no class", map[string]any{"in": map[string]any{"location": "shock://h/node/x"}}, false},
		{"shock:/ single slash", map[string]any{"in": file("location", "shock:/h/node/x")}, true},
		{"shock: without slashes, mixed case", map[string]any{"in": file("path", "ShOcK:h/node/x")}, true},
		{"other schemes", map[string]any{"a": file("location", "ws:///x"), "b": file("location", "https://h/x"), "c": file("location", "file:///shock:x"), "d": file("location", "shockx://h")}, false},
		{"plain names with a colon", map[string]any{"a": file("path", "data/shock:1.txt"), "b": file("location", "sample:shock.fa"), "c": file("path", "shock")}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := JobHasShockLocation(tt.v); got != tt.want {
				t.Errorf("JobHasShockLocation = %v, want %v", got, tt.want)
			}
		})
	}
}

// ScrubStorageCredential removes the storage credential and its host only.
func TestScrubStorageCredential(t *testing.T) {
	(*RuntimeHints)(nil).ScrubStorageCredential()
	(&RuntimeHints{}).ScrubStorageCredential()
	h := &RuntimeHints{
		Secrets: map[string]string{"A": "a"},
		StagerOverrides: &StagerOverrides{
			HTTPCredential:        &HTTPCredential{Type: "bearer", Token: "tok"},
			StorageCredential:     "storage-secret",
			StorageCredentialHost: "shock.example.org",
		},
	}
	h.ScrubStorageCredential()
	if so := h.StagerOverrides; so.StorageCredential != "" || so.StorageCredentialHost != "" {
		t.Errorf("storage credential kept: %+v", so)
	}
	if h.StagerOverrides.HTTPCredential == nil || h.Secrets["A"] != "a" {
		t.Errorf("other credentials removed: %+v", h)
	}
}
