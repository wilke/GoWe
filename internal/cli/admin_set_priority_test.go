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

// gowe admin set-priority sends PUT /api/v1/admin/submissions/{id}/priority
// with {"priority": n} and prints the old and new value; the server's
// refusal reaches the user; invalid arguments make no request.
func TestAdminSetPriority(t *testing.T) {
	var mu sync.Mutex
	var reqs []recordedReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		reqs = append(reqs, recordedReq{r.Method, r.URL.RequestURI(), body})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "sub_child") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"status":"error","request_id":"r","timestamp":"2026-01-01T00:00:00Z","error":{"code":"VALIDATION_ERROR","message":"submission sub_child is a sub-workflow submission: set the priority of its top-level submission sub_top"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"status":"ok","request_id":"r","timestamp":"2026-01-01T00:00:00Z","data":{"submission_id":"sub_top","old_priority":0,"priority":-5}}`)
	}))
	t.Cleanup(srv.Close)

	out, err := runBlessCLI(t, "", "--server", srv.URL, "admin", "set-priority", "sub_top", "--", "-5")
	if err != nil || !strings.Contains(out, "Priority of submission sub_top: -5 (was 0)") {
		t.Fatalf("set-priority: %v\n%s", err, out)
	}
	if last := reqs[len(reqs)-1]; last.Method != "PUT" || last.Path != "/api/v1/admin/submissions/sub_top/priority" ||
		last.Body["priority"] != float64(-5) {
		t.Errorf("request = %+v", last)
	}

	if _, err := runBlessCLI(t, "", "--server", srv.URL, "admin", "set-priority", "sub_child", "3"); err == nil ||
		!strings.Contains(err.Error(), "top-level submission sub_top") {
		t.Errorf("child: %v, want the server's 400 message", err)
	}

	n := len(reqs)
	for _, args := range [][]string{{"sub_top"}, {"sub_top", "high"}, {"", "3"}, {"a", "1", "2"}} {
		if _, err := runBlessCLI(t, "", append([]string{"--server", srv.URL, "admin", "set-priority"}, args...)...); err == nil {
			t.Errorf("%v: want an error", args)
		}
	}
	if len(reqs) != n {
		t.Errorf("refused arguments made requests: %+v", reqs[n:])
	}
}
