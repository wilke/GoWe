package execution

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/pkg/staging"
)

func TestAddrRefusal(t *testing.T) {
	tests := []struct {
		addr        string
		denyPrivate bool
		want        string
	}{
		{"169.254.169.254", false, "link-local address"},
		{"169.254.1.1", false, "link-local address"},
		{"fe80::1", false, "link-local address"},
		{"::ffff:169.254.169.254", false, "link-local address"},
		{"100.100.100.200", false, "cloud metadata address"},
		{"fd00:ec2::254", false, "cloud metadata address"},
		{"127.0.0.1", false, ""},
		{"10.1.2.3", false, ""},
		{"8.8.8.8", false, ""},
		{"127.0.0.1", true, "loopback address"},
		{"::1", true, "loopback address"},
		{"::ffff:127.0.0.1", true, "loopback address"},
		{"10.1.2.3", true, "private address"},
		{"172.16.0.1", true, "private address"},
		{"192.168.1.1", true, "private address"},
		{"fd12::1", true, "private address"},
		{"0.0.0.0", true, "unspecified address"},
		{"::", true, "unspecified address"},
		{"8.8.8.8", true, ""},
		{"2001:4860::8888", true, ""},
		{"169.254.169.254", true, "link-local address"},
	}
	for _, tc := range tests {
		got := addrRefusal(netip.MustParseAddr(tc.addr), tc.denyPrivate)
		if got != tc.want {
			t.Errorf("addrRefusal(%s, denyPrivate=%v) = %q, want %q", tc.addr, tc.denyPrivate, got, tc.want)
		}
	}
}

// Link-local and cloud metadata addresses are refused by default, before a
// connection is made, and the refusal is final (no retry).
func TestHTTPStager_NetworkRule_DefaultRefusals(t *testing.T) {
	stager := NewHTTPStager(HTTPStagerConfig{
		Timeout:    5 * time.Second,
		MaxRetries: 3,
		RetryDelay: time.Millisecond,
	}, nil)
	for _, loc := range []string{
		"http://169.254.169.254/latest/meta-data/?q=1",
		"http://[fe80::1]/x",
		"http://[::ffff:169.254.169.254]/x",
		"https://100.100.100.200/x",
	} {
		t.Run(loc, func(t *testing.T) {
			err := stager.StageIn(context.Background(), loc, filepath.Join(t.TempDir(), "f"), staging.StageOptions{})
			if !errors.Is(err, errStageInAddressRefused) {
				t.Fatalf("err = %v, want errStageInAddressRefused", err)
			}
			msg := err.Error()
			if strings.Contains(msg, "attempts") {
				t.Errorf("error %q: refusal was retried", msg)
			}
			if strings.Contains(msg, "meta-data") || strings.Contains(msg, "q=1") {
				t.Errorf("error %q contains the URL's path or query", msg)
			}
		})
	}
}

// With DenyPrivate, loopback and private targets are refused (checked on the
// resolved address, so also through a name), except for hosts the operator
// listed.
func TestHTTPStager_NetworkRule_DenyPrivate(t *testing.T) {
	var hits int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		io.Copy(io.Discard, r.Body)
		w.Write([]byte("ok"))
	}))
	defer server.Close()
	u, _ := url.Parse(server.URL)
	hostPort := u.Host // 127.0.0.1:port
	port := u.Port()

	tests := []struct {
		name    string
		cfg     HTTPStagerConfig
		loc     string
		wantErr bool
	}{
		{"off: loopback allowed", HTTPStagerConfig{}, server.URL + "/f", false},
		{"on: loopback IP refused", HTTPStagerConfig{DenyPrivate: true}, server.URL + "/f", true},
		{"on: name resolving to loopback refused", HTTPStagerConfig{DenyPrivate: true}, "http://localhost:" + port + "/f", true},
		{"on: approved host", HTTPStagerConfig{DenyPrivate: true, ApprovedHosts: []string{hostPort}}, server.URL + "/f", false},
		{"on: approved host of another port refused", HTTPStagerConfig{DenyPrivate: true, ApprovedHosts: []string{"127.0.0.1:1"}}, server.URL + "/f", true},
		{"on: staging token host", HTTPStagerConfig{DenyPrivate: true, StagingTokenHosts: []string{hostPort}}, server.URL + "/f", false},
		{"on: credential host:port", HTTPStagerConfig{DenyPrivate: true, Credentials: map[string]CredentialSet{hostPort: {Type: "bearer", Token: "w"}}}, server.URL + "/f", false},
		{"on: credential host", HTTPStagerConfig{DenyPrivate: true, Credentials: map[string]CredentialSet{"127.0.0.1": {Type: "bearer", Token: "w"}}}, server.URL + "/f", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hits = 0
			tc.cfg.Timeout = 5 * time.Second
			tc.cfg.MaxRetries = 1
			err := NewHTTPStager(tc.cfg, nil).StageIn(context.Background(), tc.loc, filepath.Join(t.TempDir(), "f"), staging.StageOptions{})
			if tc.wantErr {
				if !errors.Is(err, errStageInAddressRefused) {
					t.Fatalf("err = %v, want errStageInAddressRefused", err)
				}
				if hits != 0 {
					t.Errorf("hits = %d, want 0", hits)
				}
				return
			}
			if err != nil {
				t.Fatalf("StageIn failed: %v", err)
			}
			if hits != 1 {
				t.Errorf("hits = %d, want 1", hits)
			}
		})
	}

	t.Run("on: upload host of --http-upload-url", func(t *testing.T) {
		src := filepath.Join(t.TempDir(), "out.txt")
		if err := os.WriteFile(src, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		stager := NewHTTPStager(HTTPStagerConfig{
			Timeout:     5 * time.Second,
			MaxRetries:  1,
			DenyPrivate: true,
			UploadPath:  server.URL + "/o/{taskID}/{filename}",
		}, nil)
		if _, err := stager.StageOut(context.Background(), src, "t1", staging.StageOptions{}); err != nil {
			t.Fatalf("StageOut failed: %v", err)
		}
	})
}

// A redirect from an approved host to a refused one is refused too: the rule
// sits in the dialer.
func TestHTTPStager_NetworkRule_Redirect(t *testing.T) {
	var targetHits int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits++
		w.Write([]byte("internal"))
	}))
	defer target.Close()
	tu, _ := url.Parse(target.URL)

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://localhost:"+tu.Port()+"/secret/path?sig=query-secret", http.StatusFound)
	}))
	defer origin.Close()
	ou, _ := url.Parse(origin.URL)

	stager := NewHTTPStager(HTTPStagerConfig{
		Timeout:       5 * time.Second,
		MaxRetries:    3,
		RetryDelay:    time.Millisecond,
		DenyPrivate:   true,
		ApprovedHosts: []string{ou.Host},
	}, nil)
	err := stager.StageIn(context.Background(), origin.URL+"/a", filepath.Join(t.TempDir(), "f"), staging.StageOptions{})
	if !errors.Is(err, errStageInAddressRefused) {
		t.Fatalf("err = %v, want errStageInAddressRefused", err)
	}
	if targetHits != 0 {
		t.Errorf("target hits = %d, want 0", targetHits)
	}
	for _, leak := range []string{"/secret/path", "query-secret"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("error %q contains %q", err.Error(), leak)
		}
	}
}

// A request carrying a worker credential (--http-credentials) does not follow
// a redirect to another scheme, host or port and is not retried; without a
// credential the redirect is followed as before.
func TestHTTPStager_WorkerCredential_Redirect(t *testing.T) {
	routes := map[string]string{
		"https://data.example.org/a": "https://other.example/secret?sig=query-secret",
		"https://data.example.org/b": "/c",
	}
	header := CredentialSet{Type: "header", HeaderName: "X-Api-Key", HeaderValue: "worker-key"}
	bearer := CredentialSet{Type: "bearer", Token: "worker-token"}

	for _, cred := range []CredentialSet{header, bearer} {
		t.Run(cred.Type+": cross-origin refused", func(t *testing.T) {
			var urls []string
			var headers []http.Header
			stager := NewHTTPStager(HTTPStagerConfig{
				Timeout:     5 * time.Second,
				MaxRetries:  3,
				RetryDelay:  time.Millisecond,
				Credentials: map[string]CredentialSet{"data.example.org": cred},
			}, nil)
			stager.client.Transport = redirectingTransport(routes, &urls, &headers)
			err := stager.StageIn(context.Background(), "https://data.example.org/a", filepath.Join(t.TempDir(), "f"), staging.StageOptions{})
			if !errors.Is(err, errCredentialRedirect) {
				t.Fatalf("err = %v, want errCredentialRedirect", err)
			}
			if len(urls) != 1 {
				t.Errorf("requests = %q, want exactly 1", urls)
			}
			if strings.Contains(err.Error(), "query-secret") || strings.Contains(err.Error(), "worker-") {
				t.Errorf("error %q leaks the target's query or the credential", err.Error())
			}
		})
	}

	t.Run("same origin followed", func(t *testing.T) {
		var urls []string
		var headers []http.Header
		stager := NewHTTPStager(HTTPStagerConfig{
			Timeout:     5 * time.Second,
			MaxRetries:  1,
			Credentials: map[string]CredentialSet{"data.example.org": header},
		}, nil)
		stager.client.Transport = redirectingTransport(routes, &urls, &headers)
		if err := stager.StageIn(context.Background(), "https://data.example.org/b", filepath.Join(t.TempDir(), "f"), staging.StageOptions{}); err != nil {
			t.Fatalf("StageIn failed: %v", err)
		}
		if len(urls) != 2 {
			t.Errorf("requests = %q, want 2", urls)
		}
	})

	t.Run("no credential: followed", func(t *testing.T) {
		var urls []string
		var headers []http.Header
		stager := NewHTTPStager(HTTPStagerConfig{
			Timeout:     5 * time.Second,
			MaxRetries:  1,
			Credentials: map[string]CredentialSet{"files.example.org": header},
		}, nil)
		stager.client.Transport = redirectingTransport(routes, &urls, &headers)
		if err := stager.StageIn(context.Background(), "https://data.example.org/a", filepath.Join(t.TempDir(), "f"), staging.StageOptions{}); err != nil {
			t.Fatalf("StageIn failed: %v", err)
		}
		if len(urls) != 2 {
			t.Errorf("requests = %q, want 2", urls)
		}
	})
}
