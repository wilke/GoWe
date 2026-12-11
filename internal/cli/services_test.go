package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// servicesServer fakes GET /api/v1/services and records the request URIs.
func servicesServer(t *testing.T, data string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var uris []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		uris = append(uris, r.URL.RequestURI())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Method != "GET" || r.URL.Path != "/api/v1/services" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"status":"error","request_id":"r","timestamp":"2026-01-01T00:00:00Z","error":{"code":"NOT_FOUND","message":"no route"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"status":"ok","request_id":"r","timestamp":"2026-01-01T00:00:00Z","data":`+data+`}`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), uris...)
	}
}

const servicesData = `{"services":[
 {"submission_id":"sub_1","task_id":"task_ready","workflow_id":"wf_1","workflow_name":"llm","owner":"alice","worker_group":"gpu",
  "task_state":"RUNNING","service_state":"ready","host":"node1","port":20000,"scheme":"http","url":"http://node1:20000",
  "gpus":[{"uuid":"GPU-a","index":3},{"uuid":"GPU-b","index":5}],"worker_id":"wrk_1","worker_name":"node-a",
  "charged_cores":8,"charged_ram_mb":32768,"charged_gpus":2,"queued_since":"2026-01-02T03:00:00Z",
  "ready_at":"2026-01-02T03:04:05Z","stop_requested":false},
 {"submission_id":"sub_2","task_id":"task_q","workflow_id":"wf_2","workflow_name":"evil\u001b[31m","owner":"bob","worker_group":"gpu",
  "task_state":"QUEUED","service_state":"","queued_since":"2026-01-02T04:00:00Z","stop_requested":false,"reason":"line\u0085x"},
 {"submission_id":"sub_3","task_id":"task_share","workflow_id":"wf_3","workflow_name":"emb","owner":"alice","worker_group":"gpu",
  "task_state":"RUNNING","service_state":"ready","gpus":[{"uuid":"GPU-c","index":7,"mem_budget_mb":8192}],
  "queued_since":"2026-01-02T05:00:00Z","stop_requested":false}]}`

func TestServicesCmd_Table(t *testing.T) {
	srv, uris := servicesServer(t, servicesData)
	out, err := runBlessCLI(t, "", "--server", srv.URL, "services", "--all", "--label", "project=alpha", "--limit", "5")
	if err != nil {
		t.Fatalf("services: %v\n%s", err, out)
	}
	got := uris()
	if len(got) != 1 || got[0] != "/api/v1/services?all=true&label=project%3Aalpha&limit=5" {
		t.Errorf("requests = %v", got)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 4 {
		t.Fatalf("want a header and 3 rows:\n%s", out)
	}
	for _, want := range []string{"TASK", "STATE", "WORKFLOW", "OWNER", "GROUP", "ENDPOINT", "GPUS", "CORES/RAM", "WORKER", "SINCE", "REASON"} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("header lacks %q: %s", want, lines[0])
		}
	}
	for _, want := range []string{"task_ready", "ready", "llm", "alice", "gpu", "http://node1:20000", "3,5", "8/32768 MiB", "node-a", "ready 2026-01-02T03:04:05Z"} {
		if !strings.Contains(lines[1], want) {
			t.Errorf("row 1 lacks %q: %s", want, lines[1])
		}
	}
	for _, want := range []string{"task_q", "QUEUED", "queued 2026-01-02T04:00:00Z", "-/-"} {
		if !strings.Contains(lines[2], want) {
			t.Errorf("row 2 lacks %q: %s", want, lines[2])
		}
	}
	if !strings.Contains(lines[3], "7 (8192 MiB each)") {
		t.Errorf("row 3 lacks the GPU share: %s", lines[3])
	}
	if strings.ContainsAny(out, "\x1b\u0085") {
		t.Errorf("control characters reached the terminal: %q", out)
	}
}

func TestServicesCmd_JSON(t *testing.T) {
	srv, uris := servicesServer(t, servicesData)
	out, err := runBlessCLI(t, "", "--server", srv.URL, "services", "--json")
	if err != nil {
		t.Fatalf("services --json: %v\n%s", err, out)
	}
	if got := uris(); len(got) != 1 || got[0] != "/api/v1/services" {
		t.Errorf("requests = %v", got)
	}
	var body struct {
		Services []map[string]any `json:"services"`
	}
	if err := json.Unmarshal([]byte(out), &body); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out)
	}
	if len(body.Services) != 3 || body.Services[0]["task_id"] != "task_ready" || body.Services[0]["charged_gpus"] != float64(2) {
		t.Errorf("JSON = %+v", body.Services)
	}
}

func TestServicesCmd_EmptyAndBadLabel(t *testing.T) {
	srv, uris := servicesServer(t, `{"services":[]}`)
	out, err := runBlessCLI(t, "", "--server", srv.URL, "services")
	if err != nil || !strings.Contains(out, "No services found.") {
		t.Errorf("empty list: %v %q", err, out)
	}
	n := len(uris())
	for _, bad := range []string{"project", "=x", "project="} {
		if _, err := runBlessCLI(t, "", "--server", srv.URL, "services", "--label", bad); err == nil {
			t.Errorf("--label %q must be refused", bad)
		}
	}
	if len(uris()) != n {
		t.Error("a refused --label must not send a request")
	}
}
