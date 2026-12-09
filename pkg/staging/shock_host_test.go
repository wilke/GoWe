package staging

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeShockHost(t *testing.T) {
	tests := []struct {
		in, want string
		wantErr  bool
	}{
		{in: "shock.example.org", want: "shock.example.org"},
		{in: "Shock.Example.ORG", want: "shock.example.org"},
		{in: "shock.example.org:443", want: "shock.example.org"},
		{in: "shock.example.org:7445", want: "shock.example.org:7445"},
		{in: "SHOCK.example.org:80", want: "shock.example.org:80"},
		{in: "10.0.0.1", want: "10.0.0.1"},
		{in: "[::1]:443", want: "[::1]"},
		{in: "[::1]:8080", want: "[::1]:8080"},
		{in: "", wantErr: true},
		{in: "shock.example.org:", wantErr: true},
		{in: "shock.example.org:99999", wantErr: true},
		{in: "shöck.example.org", wantErr: true},
		{in: "shock.example.org/node", wantErr: true},
		{in: "user@shock.example.org", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := NormalizeShockHost(tt.in)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("NormalizeShockHost(%q) = %q, want an error", tt.in, got)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("NormalizeShockHost(%q) = %q, %v; want %q", tt.in, got, err, tt.want)
			}
		})
	}
	if !SameShockHost("shock.example.org", "SHOCK.example.org:443") {
		t.Error("the default port and the letter case make a different host")
	}
	if SameShockHost("shock.example.org", "shock.example.org:7445") || SameShockHost("a.example.org", "b.example.org") {
		t.Error("different hosts compare equal")
	}
	if SameShockHost("", "") || SameShockHost("bad host", "bad host") {
		t.Error("an invalid host matches")
	}
}

// A stager whose credential is bound to one host (WithTokenForHost) sends
// no request to another host, even one on the allow-list, for every
// operation, and sends the credential to its own host only.
func TestShockStager_WithTokenForHost(t *testing.T) {
	bound, _, boundHost := newFakeShock(t)
	bound.content = []byte("x")
	other, _, otherHost := newFakeShock(t)
	other.content = []byte("y")
	ctx := context.Background()
	base := NewShockStager(ShockConfig{Hosts: []string{boundHost, otherHost}, DefaultHost: otherHost, UseHTTP: true})
	stager := base.WithTokenForHost("storage-secret", strings.ToUpper(boundHost))
	src := writeTestFile(t, "a.txt", []byte("a"))

	if err := stager.StageIn(ctx, "shock://"+boundHost+"/node/"+testNodeID, filepath.Join(t.TempDir(), "in"), StageOptions{}); err != nil {
		t.Fatalf("StageIn from the bound host: %v", err)
	}
	for _, a := range bound.auth {
		if a != "OAuth storage-secret" {
			t.Errorf("bound host saw Authorization %q", a)
		}
	}

	ops := map[string]func() error{
		"StageIn": func() error {
			return stager.StageIn(ctx, "shock://"+otherHost+"/node/"+testNodeID, filepath.Join(t.TempDir(), "f"), StageOptions{})
		},
		"StageIn, default host": func() error {
			return stager.StageIn(ctx, "shock://"+testNodeID, filepath.Join(t.TempDir(), "f"), StageOptions{})
		},
		"StageIn, explicit token option": func() error {
			return stager.StageIn(ctx, "shock://"+otherHost+"/node/"+testNodeID, filepath.Join(t.TempDir(), "f"), StageOptions{Token: "other"})
		},
		"StageOut": func() error {
			_, err := stager.StageOut(ctx, src, "task_1", StageOptions{Metadata: map[string]string{"destination": "shock://" + otherHost}})
			return err
		},
		"GetNode":    func() error { _, err := stager.GetNode(ctx, otherHost, testNodeID, StageOptions{}); return err },
		"DeleteNode": func() error { return stager.DeleteNode(ctx, otherHost, testNodeID, StageOptions{}) },
		"SetACL": func() error {
			return stager.SetACL(ctx, otherHost, testNodeID, ShockACL{Read: []string{"bob"}}, StageOptions{})
		},
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			err := op()
			var he *ShockCredentialHostError
			if !errors.As(err, &he) {
				t.Fatalf("err = %v, want a ShockCredentialHostError", err)
			}
			if strings.Contains(err.Error(), "storage-secret") {
				t.Errorf("error contains the credential: %v", err)
			}
		})
	}
	if other.requests != 0 {
		t.Errorf("the other host got %d requests, want 0", other.requests)
	}

	// An invalid bound host matches nothing.
	if err := base.WithTokenForHost("storage-secret", "not a host").StageIn(ctx, "shock://"+boundHost+"/node/"+testNodeID,
		filepath.Join(t.TempDir(), "g"), StageOptions{}); err == nil {
		t.Error("a stager bound to an invalid host sent a request")
	}

	// WithToken (the provider-token path) is unchanged: every allowed host.
	if err := base.WithToken("task-token").StageIn(ctx, "shock://"+otherHost+"/node/"+testNodeID, filepath.Join(t.TempDir(), "h"), StageOptions{}); err != nil {
		t.Fatalf("WithToken StageIn from another allowed host: %v", err)
	}
}
