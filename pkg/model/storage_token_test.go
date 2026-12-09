package model

import (
	"strings"
	"testing"
)

func TestValidateStorageToken(t *testing.T) {
	tests := []struct {
		name    string
		tok     string
		wantErr string // "" = valid
	}{
		{"shock service secret", "shocksvc_0123456789abcdef", ""},
		{"exactly 8 bytes", "abcdefgh", ""},
		{"exactly 4096 bytes", strings.Repeat("a", MaxStorageTokenLen), ""},
		{"all printable punctuation", "!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~", ""},
		{"empty", "", "8 to 4096"},
		{"7 bytes", "abcdefg", "8 to 4096"},
		{"4097 bytes", strings.Repeat("a", MaxStorageTokenLen+1), "8 to 4096"},
		{"space", "shocksvc 0123456789", "printable ASCII"},
		{"tab", "shocksvc\t0123456789", "printable ASCII"},
		{"newline", "shocksvc_0123456789\n", "printable ASCII"},
		{"DEL", "shocksvc_0123456789\x7f", "printable ASCII"},
		{"non-ASCII", "shocksvc_0123456789é", "printable ASCII"},
		{"a GoWe service token", "gowe_svc_" + strings.Repeat("k", 43), "GoWe service token"},
		{"an enc:v2: value", "enc:v2:QUFBQUFBQUFBQUFB", "must not start with"},
		{"an enc:v1: value", "enc:v1:QUFBQUFBQUFBQUFB", "must not start with"},
		{"an unknown enc: version", "enc:v9:whatever", "must not start with"},
		{"enc in the middle", "shocksvc_enc:v2:abc", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateStorageToken(tt.tok)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
			}
			if len(tt.tok) >= MinStorageTokenLen && strings.Contains(err.Error(), tt.tok) {
				t.Errorf("error repeats the value: %v", err)
			}
			if !strings.Contains(err.Error(), "storage_token") {
				t.Errorf("error does not name storage_token: %v", err)
			}
		})
	}
}

func TestScrubSecrets_ClearsStorageCredential(t *testing.T) {
	h := &RuntimeHints{
		OutputDestination: "shock://shock.example.org",
		StagerOverrides: &StagerOverrides{
			HTTPCredential:        &HTTPCredential{Type: "bearer", Token: "t"},
			StorageCredential:     "shocksvc_secret-value",
			StorageCredentialHost: "shock.example.org",
			HTTPHeaders:           map[string]string{"X-A": "b"},
		},
	}
	h.ScrubSecrets()
	if h.StagerOverrides.StorageCredential != "" || h.StagerOverrides.StorageCredentialHost != "" || h.StagerOverrides.HTTPCredential != nil {
		t.Errorf("credentials survive ScrubSecrets: %+v", h.StagerOverrides)
	}
	if h.OutputDestination == "" || len(h.StagerOverrides.HTTPHeaders) != 1 {
		t.Errorf("non-secret fields lost: %+v", h)
	}
}
