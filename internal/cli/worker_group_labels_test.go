package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLabelsColumn(t *testing.T) {
	tests := []struct {
		name        string
		route, excl []string
		want        string
	}{
		{"none", nil, nil, "-"},
		{"empty lists", []string{}, []string{}, "-"},
		{"route only", []string{"role=a", "tier=b"}, nil, "role=a,tier=b"},
		{"exclusive marked", []string{"role=a", "tier=b"}, []string{"role=a"}, "role=a*,tier=b"},
		{"all exclusive", []string{"role=a"}, []string{"role=a"}, "role=a*"},
		{"control characters neutralised", []string{"a=\x1b[31mb"}, nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := labelsColumn(tt.route, tt.excl)
			if tt.want == "" {
				if strings.ContainsRune(got, 0x1b) {
					t.Errorf("labelsColumn = %q contains ESC", got)
				}
				return
			}
			if got != tt.want {
				t.Errorf("labelsColumn = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestWorkerGroups_Workers_LabelsColumn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == "GET" && r.URL.Path == "/api/v1/worker-groups/gpu/workers" {
			_, _ = io.WriteString(w, `{"status":"ok","request_id":"r","timestamp":"2026-01-01T00:00:00Z","data":{"total":2,"workers":[
			 {"id":"wrk_1","name":"node-a","hostname":"a","peer_addr":"","state":"online","last_seen":"2026-01-02T03:04:05Z","version":"v1","route_labels":["role=a","tier=b"],"exclusive_labels":["role=a"]},
			 {"id":"wrk_2","name":"node-b","hostname":"b","peer_addr":"","state":"online","last_seen":"2026-01-02T03:04:05Z","version":"v1"}]}}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"status":"error","request_id":"r","timestamp":"2026-01-01T00:00:00Z","error":{"code":"NOT_FOUND","message":"no route"}}`)
	}))
	defer srv.Close()

	out, err := runBlessCLI(t, "", "--server", srv.URL, "worker-groups", "workers", "gpu")
	if err != nil {
		t.Fatalf("workers: %v\n%s", err, out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 {
		t.Fatalf("want a header and 2 rows:\n%s", out)
	}
	if !strings.Contains(lines[0], "LABELS") {
		t.Errorf("header lacks LABELS: %s", lines[0])
	}
	if !strings.Contains(lines[1], "role=a*,tier=b") {
		t.Errorf("row 1 lacks the exclusive-marked labels: %s", lines[1])
	}
	f := strings.Fields(lines[2])
	if len(f) == 0 || f[len(f)-1] != "-" {
		t.Errorf("row 2 should end with the no-labels dash: %s", lines[2])
	}
}
