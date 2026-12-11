package model

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestServiceReason(t *testing.T) {
	long := strings.Repeat("é", 400)
	tests := []struct {
		name, detail, stderr string
		secrets              []string
		want                 string
	}{
		{"detail wins", " health check failed ", "boom", nil, "health check failed"},
		{"first stderr line", "", "\n \nexit 1\nmore", nil, "exit 1"},
		{"nothing", "", "\n\n", nil, ""},
		{"masked", "", "token abcdefgh1234 used", []string{"abcdefgh1234"}, "token [REDACTED] used"},
		{"short value not masked", "", "pw abc used", []string{"abc"}, "pw abc used"},
		{"control characters", "a\tb‮c", "", nil, "a b c"},
		{"cut", long, "", nil, strings.Repeat("é", MaxServiceReasonRunes-3) + "..."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ServiceReason(tt.detail, tt.stderr, tt.secrets)
			if got != tt.want {
				t.Errorf("ServiceReason = %q, want %q", got, tt.want)
			}
			if utf8.RuneCountInString(got) > MaxServiceReasonRunes {
				t.Errorf("reason longer than %d runes", MaxServiceReasonRunes)
			}
		})
	}
}

func TestServiceURL(t *testing.T) {
	tests := []struct {
		scheme, host string
		port         int
		want         string
	}{
		{"https", "node1", 443, "https://node1:443"},
		{"", "node1", 8000, "http://node1:8000"},
		{"http", "2001:db8::1", 8000, "http://[2001:db8::1]:8000"},
		{"http", "", 8000, ""},
		{"http", "node1", 0, ""},
	}
	for _, tt := range tests {
		if got := ServiceURL(tt.scheme, tt.host, tt.port); got != tt.want {
			t.Errorf("ServiceURL(%q, %q, %d) = %q, want %q", tt.scheme, tt.host, tt.port, got, tt.want)
		}
	}
}

func TestRuntimeHintsSecretValues(t *testing.T) {
	h := &RuntimeHints{
		Secrets: map[string]string{"A": "secret-a-value"},
		StagerOverrides: &StagerOverrides{
			HTTPCredential:    &HTTPCredential{Token: "tok", Password: "pw", HeaderValue: "hv"},
			StorageCredential: "storage",
		},
	}
	got := strings.Join(h.SecretValues(), ",")
	if got != "secret-a-value,tok,pw,hv,storage" {
		t.Errorf("SecretValues = %q", got)
	}
	if (*RuntimeHints)(nil).SecretValues() != nil {
		t.Error("nil hints must give nil")
	}
	// Exactly what ScrubSecrets removes.
	h.ScrubSecrets()
	if v := h.SecretValues(); len(v) != 0 {
		t.Errorf("after ScrubSecrets: %v", v)
	}
}
