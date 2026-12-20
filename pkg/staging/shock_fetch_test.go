package staging

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fetchFake is a Shock server for FetchVerified: GET /node/<id>?download
// answers the content; failures and delays are configurable.
type fetchFake struct {
	mu        sync.Mutex
	content   []byte
	downloads int
	auth      []string
	status    int           // != 0: every download answers this status
	truncate  int           // the first truncate downloads send half the bytes, then close
	delay     time.Duration // wait before the answer's headers
	bodyDelay time.Duration // wait after the headers, before the first byte
}

func (f *fetchFake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.downloads++
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	content, status, truncate, delay, bodyDelay := f.content, f.status, f.truncate > 0, f.delay, f.bodyDelay
	if f.truncate > 0 {
		f.truncate--
	}
	f.mu.Unlock()
	if !strings.HasPrefix(r.URL.Path, "/node/") || r.URL.RawQuery != "download" {
		http.Error(w, "unexpected request", http.StatusBadRequest)
		return
	}
	if delay > 0 {
		time.Sleep(delay)
	}
	if status != 0 {
		http.Error(w, `{"status":`+strconv.Itoa(status)+`,"error":["no"]}`, status)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(content)))
	w.WriteHeader(http.StatusOK)
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	if bodyDelay > 0 {
		time.Sleep(bodyDelay)
	}
	if truncate {
		_, _ = w.Write(content[:len(content)/2])
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				conn.Close()
			}
		}
		return
	}
	_, _ = w.Write(content)
}

func newFetchFake(t *testing.T, content []byte) (*fetchFake, string) {
	t.Helper()
	f := &fetchFake{content: content}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, strings.TrimPrefix(srv.URL, "http://")
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func newFetchStager(host string, stall time.Duration) *ShockStager {
	return NewShockStager(ShockConfig{DefaultHost: host, Hosts: []string{host}, UseHTTP: true, Timeout: stall, MaxRetries: 3})
}

func tempFetchFile(t *testing.T) *os.File {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(t.TempDir(), "part"), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestFetchVerified(t *testing.T) {
	old := shockRetryDelay
	shockRetryDelay = time.Millisecond
	t.Cleanup(func() { shockRetryDelay = old })

	content := []byte(strings.Repeat("image-bytes-", 1000))
	good := sha256Hex(content)
	wrong := strings.Repeat("0", 64)

	tests := []struct {
		name      string
		setup     func(f *fetchFake)
		stager    func(s *ShockStager, host string) *ShockStager
		want      func(host string) VerifiedFetch
		stall     time.Duration
		wantErr   string
		wantIs    error
		status    int
		downloads int
	}{
		{
			name:      "ok",
			downloads: 1,
		},
		{
			name:      "checksum mismatch names only the expected value",
			want:      func(string) VerifiedFetch { return VerifiedFetch{Size: int64(len(content)), SHA256: wrong} },
			wantIs:    ErrShockChecksumMismatch,
			wantErr:   wrong,
			downloads: 1,
		},
		{
			name:      "broken transfer restarts from zero",
			setup:     func(f *fetchFake) { f.truncate = 1 },
			downloads: 2,
		},
		{
			name:      "404 is final",
			setup:     func(f *fetchFake) { f.status = http.StatusNotFound },
			status:    http.StatusNotFound,
			wantErr:   "HTTP 404",
			downloads: 1,
		},
		{
			name:      "403 is final",
			setup:     func(f *fetchFake) { f.status = http.StatusForbidden },
			status:    http.StatusForbidden,
			wantErr:   "HTTP 403",
			downloads: 1,
		},
		{
			name:      "size differs from Content-Length",
			want:      func(string) VerifiedFetch { return VerifiedFetch{Size: int64(len(content)) + 1, SHA256: good} },
			wantErr:   "Content-Length",
			downloads: 1,
		},
		{
			name:    "unbound stager refused before any request",
			stager:  func(s *ShockStager, host string) *ShockStager { return s.WithToken("tok-123456789") },
			wantErr: "bound",
		},
		{
			name: "credential bound to another host: no request",
			stager: func(s *ShockStager, host string) *ShockStager {
				return s.WithTokenForHost("tok-123456789", "other.example:1")
			},
			wantErr: "other.example",
		},
		{
			name:    "anonymous refused",
			stager:  func(s *ShockStager, host string) *ShockStager { return s.WithTokenForHost("", host) },
			wantErr: "anonymously",
		},
		{
			name:  "first byte may take longer than the stall timeout",
			setup: func(f *fetchFake) { f.delay = 300 * time.Millisecond },
			stall: 100 * time.Millisecond,
			want: func(string) VerifiedFetch {
				return VerifiedFetch{Size: int64(len(content)), SHA256: good, FirstByteTimeout: 5 * time.Second}
			},
			downloads: 1,
		},
		{
			name:  "first byte timeout",
			setup: func(f *fetchFake) { f.bodyDelay = 500 * time.Millisecond },
			stall: 5 * time.Second,
			want: func(string) VerifiedFetch {
				return VerifiedFetch{Size: int64(len(content)), SHA256: good, FirstByteTimeout: 50 * time.Millisecond}
			},
			wantErr:   "no first byte within",
			downloads: 3,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake, host := newFetchFake(t, content)
			if tc.setup != nil {
				tc.setup(fake)
			}
			stall := tc.stall
			if stall == 0 {
				stall = 5 * time.Second
			}
			base := newFetchStager(host, stall)
			st := base.WithTokenForHost("tok-123456789", host)
			if tc.stager != nil {
				st = tc.stager(base, host)
			}
			want := VerifiedFetch{Size: int64(len(content)), SHA256: good}
			if tc.want != nil {
				want = tc.want(host)
			}
			f := tempFetchFile(t)
			got, err := st.FetchVerified(context.Background(), host, testNodeID, f, want, StageOptions{})
			fake.mu.Lock()
			downloads, auth := fake.downloads, append([]string(nil), fake.auth...)
			fake.mu.Unlock()
			if downloads != tc.downloads {
				t.Errorf("downloads = %d, want %d", downloads, tc.downloads)
			}
			for _, a := range auth {
				if a != "OAuth tok-123456789" {
					t.Errorf("Authorization = %q", a)
				}
			}
			if tc.wantErr != "" || tc.wantIs != nil {
				if err == nil {
					t.Fatalf("err = nil, want %q", tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("err = %v, want it to contain %q", err, tc.wantErr)
				}
				if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
					t.Errorf("err = %v, want errors.Is %v", err, tc.wantIs)
				}
				if errors.Is(err, ErrShockChecksumMismatch) && strings.Contains(err.Error(), good) {
					t.Errorf("mismatch error names the actual checksum: %v", err)
				}
				if tc.status != 0 && ShockHTTPStatus(err) != tc.status {
					t.Errorf("ShockHTTPStatus = %d, want %d", ShockHTTPStatus(err), tc.status)
				}
				return
			}
			if err != nil {
				t.Fatalf("FetchVerified: %v", err)
			}
			if got.SHA256 != good || got.Size != int64(len(content)) || got.MD5 == "" {
				t.Errorf("got %+v", got)
			}
			data, err := os.ReadFile(f.Name())
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != string(content) {
				t.Errorf("file content differs (%d bytes, want %d)", len(data), len(content))
			}
		})
	}
}

func TestGetNodeRetry(t *testing.T) {
	old := shockRetryDelay
	shockRetryDelay = time.Millisecond
	t.Cleanup(func() { shockRetryDelay = old })
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		writeNode(w, &ShockNode{ID: testNodeID, File: ShockFile{Size: 3}})
	}))
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	st := newFetchStager(host, time.Second).WithTokenForHost("tok-123456789", host)
	node, err := st.GetNodeRetry(context.Background(), host, testNodeID, StageOptions{})
	if err != nil || node.File.Size != 3 || calls != 2 {
		t.Fatalf("node=%+v err=%v calls=%d", node, err, calls)
	}
}

// A local write error (a full disk) is final: the download is not repeated
// as if the network had failed.
func TestFetchVerified_LocalWriteErrorFinal(t *testing.T) {
	old := shockRetryDelay
	shockRetryDelay = time.Millisecond
	t.Cleanup(func() { shockRetryDelay = old })
	oldDest := fetchDest
	fetchDest = func(*os.File) io.Writer { return failingWriter{} }
	t.Cleanup(func() { fetchDest = oldDest })

	content := []byte(strings.Repeat("x", 4096))
	fake, host := newFetchFake(t, content)
	st := newFetchStager(host, time.Second).WithTokenForHost("tok-123456789", host)
	_, err := st.FetchVerified(context.Background(), host, testNodeID, tempFetchFile(t), VerifiedFetch{Size: int64(len(content)), SHA256: sha256Hex(content)}, StageOptions{})
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("err = %v, want ENOSPC", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.downloads != 1 {
		t.Errorf("downloads = %d, want 1 (a local write error is final)", fake.downloads)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, syscall.ENOSPC }

// A redirect to another host is refused by FetchVerified itself, and the
// other host never sees the credential, even when it is on the allow-list.
func TestFetchVerified_CrossHostRedirectRefused(t *testing.T) {
	var mu sync.Mutex
	var otherAuth []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		otherAuth = append(otherAuth, r.Header.Get("Authorization"))
		mu.Unlock()
		_, _ = w.Write([]byte("image"))
	}))
	t.Cleanup(other.Close)
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	t.Cleanup(first.Close)
	host := strings.TrimPrefix(first.URL, "http://")
	otherHost := strings.TrimPrefix(other.URL, "http://")
	st := NewShockStager(ShockConfig{DefaultHost: host, Hosts: []string{host, otherHost}, UseHTTP: true, Timeout: time.Second, MaxRetries: 1}).
		WithTokenForHost("tok-123456789", host)
	_, err := st.FetchVerified(context.Background(), host, testNodeID, tempFetchFile(t), VerifiedFetch{Size: 5, SHA256: sha256Hex([]byte("image"))}, StageOptions{})
	if !errors.Is(err, errShockRedirect) {
		t.Fatalf("err = %v, want a refused redirect", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(otherAuth) != 0 {
		t.Errorf("the other host was contacted (authorization %q)", otherAuth)
	}
}
