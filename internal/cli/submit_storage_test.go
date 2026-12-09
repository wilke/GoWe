//go:build unix

package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const cliStorageToken = "shocksvc_cli-test-secret-77"

// --storage-token-file is read with the checks of --token-file and the
// server's form check; errors never quote the content.
func TestReadStorageTokenFile(t *testing.T) {
	tests := []struct {
		name    string
		content string
		mode    os.FileMode
		setup   string // "", "symlink", "missing", "none"
		want    string
		wantErr string
	}{
		{name: "no flag", setup: "none"},
		{name: "valid, surrounding white space trimmed", content: "  " + cliStorageToken + "\n", mode: 0o600, want: cliStorageToken},
		{name: "mode 0400", content: cliStorageToken, mode: 0o400, want: cliStorageToken},
		{name: "group-readable", content: cliStorageToken, mode: 0o640, wantErr: "0600 or stricter"},
		{name: "world-readable", content: cliStorageToken, mode: 0o644, wantErr: "0600 or stricter"},
		{name: "symbolic link", content: cliStorageToken, mode: 0o600, setup: "symlink", wantErr: "symbolic link"},
		{name: "missing", setup: "missing", wantErr: "--storage-token-file"},
		{name: "empty", content: "  \n", mode: 0o600, wantErr: "is empty"},
		{name: "a 4096-byte token and a trailing newline", content: strings.Repeat("a", 4096) + "\n", mode: 0o600, want: strings.Repeat("a", 4096)},
		{name: "a 4097-byte token", content: strings.Repeat("a", 4097), mode: 0o600, wantErr: "8 to 4096"},
		{name: "larger than 4097 bytes", content: strings.Repeat("a", 4098), mode: 0o600, wantErr: "larger than 4097 bytes"},
		{name: "looks encrypted", content: "enc:v2:QUFBQUFBQUFBQUFB", mode: 0o600, wantErr: "must not start with"},
		{name: "too short", content: "short", mode: 0o600, wantErr: "8 to 4096"},
		{name: "white space inside", content: "shocksvc_has a-space-inside", mode: 0o600, wantErr: "printable ASCII"},
		{name: "a GoWe service token", content: "gowe_svc_" + strings.Repeat("k", 43), mode: 0o600, wantErr: "GoWe service token"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "storage.token")
			switch tt.setup {
			case "none":
				path = ""
			case "missing":
			case "symlink":
				target := filepath.Join(dir, "target")
				if err := os.WriteFile(target, []byte(tt.content), tt.mode); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			default:
				if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, tt.mode); err != nil {
					t.Fatal(err)
				}
			}
			got, err := readStorageTokenFile(path)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
				}
				if c := strings.TrimSpace(tt.content); len(c) >= 8 && strings.Contains(err.Error(), c) {
					t.Errorf("error quotes the file content: %v", err)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("readStorageTokenFile = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

func TestCheckStorageCredentialEcho(t *testing.T) {
	tests := []struct {
		name    string
		sent    bool
		data    map[string]any
		wantErr bool
	}{
		{"not sent, no echo", false, map[string]any{"id": "sub_1"}, false},
		{"sent, echoed", true, map[string]any{"id": "sub_1", "storage_credential": true}, false},
		{"sent, older server (no echo)", true, map[string]any{"id": "sub_1"}, true},
		{"sent, echo false", true, map[string]any{"id": "sub_1", "storage_credential": false}, true},
		{"sent, echo not a bool", true, map[string]any{"id": "sub_1", "storage_credential": "true"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkStorageCredentialEcho(tt.sent, tt.data, "sub_1")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want error %v", err, tt.wantErr)
			}
			if err != nil && (!strings.Contains(err.Error(), "sub_1") || !strings.Contains(err.Error(), "storage credential")) {
				t.Errorf("message does not say what happened: %v", err)
			}
		})
	}
}

// gowe submit --storage-token-file sends storage_token in the body (never
// on the command line or in the environment), and fails when the answer
// does not confirm it.
func TestSubmit_StorageTokenFile(t *testing.T) {
	for _, echo := range []bool{true, false} {
		name := "server confirms"
		if !echo {
			name = "older server"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir()) // no stored credentials
			var mu sync.Mutex
			var subBody map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				rw.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/workflows/"):
					_, _ = io.WriteString(rw, `{"status":"ok","data":{"id":"wf_x","name":"x"}}`)
				case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/submissions"):
					b, _ := io.ReadAll(r.Body)
					mu.Lock()
					_ = json.Unmarshal(b, &subBody)
					mu.Unlock()
					data := `{"id":"sub_x","state":"PENDING"}`
					if echo {
						data = `{"id":"sub_x","state":"PENDING","storage_credential":true}`
					}
					rw.WriteHeader(http.StatusCreated)
					_, _ = io.WriteString(rw, `{"status":"ok","data":`+data+`}`)
				default:
					http.NotFound(rw, r)
				}
			}))
			defer srv.Close()

			path := filepath.Join(t.TempDir(), "storage.token")
			if err := os.WriteFile(path, []byte(cliStorageToken+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := runBlessCLI(t, "", "--server", srv.URL, "submit", "--workflow", "wf_x",
				"--output-destination", "shock://shock.example.org", "--storage-token-file", path, "--storage-host", "shock.example.org")
			mu.Lock()
			got, _ := subBody["storage_token"].(string)
			gotHost, _ := subBody["storage_host"].(string)
			mu.Unlock()
			if got != cliStorageToken {
				t.Errorf("storage_token sent = set %v, want the file content", got != "")
			}
			if gotHost != "shock.example.org" {
				t.Errorf("storage_host sent = %q, want shock.example.org", gotHost)
			}
			if strings.Contains(out, cliStorageToken) {
				t.Errorf("the CLI output contains the storage token: %s", out)
			}
			if echo {
				if err != nil {
					t.Fatalf("submit: %v\n%s", err, out)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "did not confirm the storage credential") {
				t.Fatalf("err = %v, want the missing-echo failure", err)
			}
			if strings.Contains(err.Error(), cliStorageToken) {
				t.Errorf("the error contains the storage token: %v", err)
			}
		})
	}

	t.Run("unsafe file: nothing is sent", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		var requests int
		var mu sync.Mutex
		srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			mu.Lock()
			requests++
			mu.Unlock()
			http.NotFound(rw, r)
		}))
		defer srv.Close()
		path := filepath.Join(t.TempDir(), "storage.token")
		if err := os.WriteFile(path, []byte(cliStorageToken), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := runBlessCLI(t, "", "--server", srv.URL, "submit", "--workflow", "wf_x", "--storage-token-file", path, "--storage-host", "shock.example.org")
		if err == nil || !strings.Contains(err.Error(), "0600 or stricter") {
			t.Fatalf("err = %v, want the mode refusal", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if requests != 0 {
			t.Errorf("%d request(s) sent before the file was checked", requests)
		}
	})

	// --storage-host is required with --storage-token-file and refused
	// without it, before anything is sent.
	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"token file without host", []string{"--storage-token-file", "/nonexistent/storage.token"}, "requires --storage-host"},
		{"host without token file", []string{"--storage-host", "shock.example.org"}, "only together with --storage-token-file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			var requests int
			var mu sync.Mutex
			srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				mu.Lock()
				requests++
				mu.Unlock()
				http.NotFound(rw, r)
			}))
			defer srv.Close()
			args := append([]string{"--server", srv.URL, "submit", "--workflow", "wf_x"}, tc.args...)
			_, err := runBlessCLI(t, "", args...)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.wantErr)
			}
			mu.Lock()
			defer mu.Unlock()
			if requests != 0 {
				t.Errorf("%d request(s) sent", requests)
			}
		})
	}
}

// A submission body that carries secrets or a storage token goes through
// PostSensitive (never logged).
func TestSubmissionBodyIsSensitive(t *testing.T) {
	for _, tc := range []struct {
		body map[string]any
		want bool
	}{
		{map[string]any{"workflow_id": "wf_x", "inputs": map[string]any{}}, false},
		{map[string]any{"workflow_id": "wf_x", "secrets": map[string]string{"A": "v"}}, true},
		{map[string]any{"workflow_id": "wf_x", "storage_token": cliStorageToken, "storage_host": "shock.example.org"}, true},
	} {
		if got := submissionBodyIsSensitive(tc.body); got != tc.want {
			t.Errorf("submissionBodyIsSensitive(%v keys) = %v, want %v", len(tc.body), got, tc.want)
		}
	}
}
