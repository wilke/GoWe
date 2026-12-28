package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// queueServer answers the queue route with the bodies in turn (the last one
// again and again) and records the requests; "500" and "403" are error
// answers.
func queueServer(t *testing.T, bodies ...string) (*httptest.Server, func() []recordedReq) {
	t.Helper()
	old := queuePollInterval
	queuePollInterval = time.Millisecond
	t.Cleanup(func() { queuePollInterval = old })
	var mu sync.Mutex
	var reqs []recordedReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		defer mu.Unlock()
		reqs = append(reqs, recordedReq{r.Method, r.URL.RequestURI(), body})
		answer := bodies[min(len(reqs), len(bodies))-1]
		w.Header().Set("Content-Type", "application/json")
		var code int
		if _, err := fmt.Sscanf(answer, "%d", &code); err == nil {
			w.WriteHeader(code)
			_, _ = io.WriteString(w, `{"status":"error","error":{"code":"X","message":"answer `+answer+`"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"status":"ok","data":`+answer+`}`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []recordedReq {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedReq(nil), reqs...)
	}
}

func groupStatus(running int) string {
	return fmt.Sprintf(`{"server":{"paused":false},"submissions":{"paused":false},"groups":[{"group":"gpu","paused":true,"changed_by":"root","changed_at":"2026-01-01T00:00:00Z","running":%d}],"workers":[],"running":{"total":9,"groups":{},"other_executors":2}}`, running)
}

func TestAdminQueue_Requests(t *testing.T) {
	srv, reqs := queueServer(t, `{"server":{"paused":true,"changed_by":"root","changed_at":"2026-01-01T00:00:00Z"},"submissions":{"paused":false},
		"groups":[],"workers":[{"id":"wrk_1","name":"n1","group":"gpu","state":"online","paused":true,"running":3}],"running":{"total":4,"groups":{},"other_executors":2}}`)
	out, err := runBlessCLI(t, "", "--server", srv.URL, "admin", "queue", "status")
	for _, want := range []string{"PAUSED (by root, 2026-01-01T00:00:00Z)", "accepted", "Worker wrk_1 (n1, group gpu, online): PAUSED, 3 running", "Running batch tasks: 4 (and 2 of other executors"} {
		if err != nil || !strings.Contains(out, want) {
			t.Errorf("status lacks %q: %v\n%s", want, err, out)
		}
	}
	for _, c := range []struct {
		args []string
		body map[string]any
	}{
		{[]string{"pause"}, map[string]any{"scope": "server", "paused": true}},
		{[]string{"resume"}, map[string]any{"scope": "server", "paused": false}},
		{[]string{"pause", "--group", "gpu"}, map[string]any{"scope": "group", "name": "gpu", "paused": true}},
		{[]string{"resume", "--worker", "wrk_1"}, map[string]any{"scope": "worker", "name": "wrk_1", "paused": false}},
		{[]string{"resume", "--group", "gpu", "--force"}, map[string]any{"scope": "group", "name": "gpu", "paused": false, "force": true}},
		{[]string{"pause", "--submissions"}, map[string]any{"scope": "submissions", "paused": true}},
	} {
		if out, err := runBlessCLI(t, "", append([]string{"--server", srv.URL, "admin", "queue"}, c.args...)...); err != nil {
			t.Fatalf("%v: %v\n%s", c.args, err, out)
		}
		all := reqs()
		if last := all[len(all)-1]; last.Method != "PUT" || last.Path != queueAPIPath || fmt.Sprint(last.Body) != fmt.Sprint(c.body) {
			t.Errorf("%v sent %+v, want %v", c.args, last, c.body)
		}
	}
	n := len(reqs())
	for _, args := range [][]string{
		{"pause", "--group", "g", "--worker", "w"},
		{"pause", "--group", "g", "--submissions"},
		{"pause", "--group", ""},
		{"pause", "--group", "a b"},
		{"pause", "--worker", ""},
		{"pause", "--submissions", "--wait"},
		{"pause", "--timeout", "1m"},
		{"pause", "--wait", "--timeout", "-1m"},
		{"resume", "--wait"},
		{"pause", "--force"},
		{"pause", "gpu"},
	} {
		if _, err := runBlessCLI(t, "", append([]string{"--server", srv.URL, "admin", "queue"}, args...)...); err == nil {
			t.Errorf("%v: want an error", args)
		}
	}
	if len(reqs()) != n {
		t.Errorf("refused arguments made requests: %+v", reqs()[n:])
	}
}

func TestAdminQueue_ResumeWarnsWithoutWorkers(t *testing.T) {
	const status = `{"server":{"paused":false},"submissions":{"paused":false},"groups":[],"workers":[],"running":{"total":0},"online_batch_workers":%d}`
	for n, warn := range map[int]bool{0: true, 2: false} {
		srv, _ := queueServer(t, fmt.Sprintf(status, n))
		out, err := runBlessCLI(t, "", "--server", srv.URL, "admin", "queue", "resume", "--group", "gpu")
		if err != nil || strings.Contains(out, "Warning: no batch worker") != warn {
			t.Errorf("%d workers: warning wanted %v: %v\n%s", n, warn, err, out)
		}
	}
}

// --wait needs two zero reads in a row (the answer to the pause is the
// first), survives a server error, and ends on a refusal, a resume by
// someone else and the timeout.
func TestAdminQueue_Wait(t *testing.T) {
	resumed := `{"server":{"paused":false},"submissions":{"paused":false},"groups":[],"workers":[],"running":{"total":0}}`
	for _, c := range []struct {
		name    string
		answers []string
		args    []string
		reqs    int // 0: not checked
		wantErr string
	}{
		{"nothing runs", []string{groupStatus(0)}, nil, 2, ""},
		{"drains", []string{groupStatus(2), groupStatus(1), groupStatus(0), groupStatus(0)}, nil, 4, ""},
		{"a single zero is not enough", []string{groupStatus(0), groupStatus(1), groupStatus(0), groupStatus(0)}, nil, 4, ""},
		{"server error in between", []string{groupStatus(0), "500", groupStatus(0), groupStatus(0)}, nil, 4, ""},
		{"refused", []string{groupStatus(1), "403"}, nil, 2, "answer 403"},
		{"resumed by someone else", []string{groupStatus(1), resumed}, nil, 2, "no longer paused"},
		{"timeout", []string{groupStatus(1)}, []string{"--timeout", "20ms"}, 0, "not drained after 20ms; it stays paused"},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv, reqs := queueServer(t, c.answers...)
			out, err := runBlessCLI(t, "", append([]string{"--server", srv.URL, "admin", "queue", "pause", "--group", "gpu", "--wait"}, c.args...)...)
			if c.wantErr == "" && (err != nil || !strings.Contains(out, "Drained: worker group gpu")) {
				t.Errorf("err = %v\n%s", err, out)
			}
			if c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
				t.Errorf("err = %v, want %q", err, c.wantErr)
			}
			if n := len(reqs()); c.reqs != 0 && n != c.reqs {
				t.Errorf("%d requests, want %d", n, c.reqs)
			}
		})
	}
}
