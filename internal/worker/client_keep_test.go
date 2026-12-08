package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/me/gowe/internal/server"
	"github.com/me/gowe/pkg/model"
)

// The worker copies the server's texts instead of importing the server
// package: they must stay equal.
func TestWorkerRowTakenOver_MatchesServer(t *testing.T) {
	if WorkerRowTakenOver != server.WorkerRowTakenOver {
		t.Errorf("WorkerRowTakenOver = %q, server's = %q", WorkerRowTakenOver, server.WorkerRowTakenOver)
	}
	if WorkerIncarnationHeader != server.WorkerIncarnationHeader {
		t.Errorf("WorkerIncarnationHeader = %q, server's = %q", WorkerIncarnationHeader, server.WorkerIncarnationHeader)
	}
}

func TestIsWorkerRowTakenOver(t *testing.T) {
	body := `{"status":"error","error":{"code":"CONFLICT","message":"` + WorkerRowTakenOver + `"}}`
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"409 taken over", &StatusError{StatusCode: http.StatusConflict, Body: body}, true},
		{"wrapped", fmt.Errorf("heartbeat: %w", &StatusError{StatusCode: http.StatusConflict, Body: body}), true},
		{"409 of another kind", &StatusError{StatusCode: http.StatusConflict, Body: `{"error":{"message":"task already terminal"}}`}, false},
		{"other status with the text", &StatusError{StatusCode: http.StatusForbidden, Body: body}, false},
		{"plain error with the text", errors.New(WorkerRowTakenOver), false},
		{"nil", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsWorkerRowTakenOver(tt.err); got != tt.want {
				t.Errorf("IsWorkerRowTakenOver = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestClientRegister_Resumable(t *testing.T) {
	tests := []struct {
		name            string
		opts            RegisterOptions
		answer          string
		wantResumable   any // nil = absent
		wantWorkerID    any
		wantResumed     bool
		wantIncarnation string
	}{
		{"plain: nothing new sent", RegisterOptions{ServiceMode: true},
			`{"id":"wrk_1","name":"n","service_mode":true}`, nil, nil, false, ""},
		{"resumable without a worker id", RegisterOptions{ServiceMode: true, Resumable: true},
			`{"id":"wrk_2","name":"n","service_mode":true,"incarnation":"inc-a"}`, true, nil, false, "inc-a"},
		{"resumable with a worker id, resumed", RegisterOptions{ServiceMode: true, Resumable: true, WorkerID: "wrk_1"},
			`{"id":"wrk_1","name":"n","service_mode":true,"resumed":true,"incarnation":"inc-b"}`, true, "wrk_1", true, "inc-b"},
		{"old server ignores the fields", RegisterOptions{ServiceMode: true, Resumable: true, WorkerID: "wrk_1"},
			`{"id":"wrk_3","name":"n","service_mode":true}`, true, "wrk_1", false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var body map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(raw, &body)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"status":"ok","data":` + tt.answer + `}`))
			}))
			defer srv.Close()

			c := NewClient(srv.URL, nil)
			wk, err := c.Register(context.Background(), "n", "h", "g", "apptainer", tt.opts)
			if err != nil {
				t.Fatalf("Register: %v", err)
			}
			for key, want := range map[string]any{"resumable": tt.wantResumable, "worker_id": tt.wantWorkerID} {
				got, present := body[key]
				if want == nil && present {
					t.Errorf("%s = %v, want absent", key, got)
				}
				if want != nil && got != want {
					t.Errorf("%s = %v, want %v", key, got, want)
				}
			}
			if c.Resumed() != tt.wantResumed || c.Incarnation() != tt.wantIncarnation {
				t.Errorf("resumed %v incarnation %q, want %v %q", c.Resumed(), c.Incarnation(), tt.wantResumed, tt.wantIncarnation)
			}
			if wk.Incarnation != "" {
				t.Errorf("model.Worker.Incarnation = %q, want it never decoded", wk.Incarnation)
			}
			if c.WorkerID() != wk.ID {
				t.Errorf("worker id %q, want %q", c.WorkerID(), wk.ID)
			}
		})
	}
}

// Every request after a resumable registration carries the incarnation; a
// client without one sends no such header.
func TestClient_IncarnationHeaderOnEveryCall(t *testing.T) {
	for _, inc := range []string{"inc-secret-1", ""} {
		t.Run(fmt.Sprintf("incarnation %q", inc), func(t *testing.T) {
			var mu sync.Mutex
			seen := map[string]string{} // "<method> <last path element>" -> header
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/v1/workers" {
					w.WriteHeader(http.StatusCreated)
					ans := `{"id":"wrk_1","name":"n","service_mode":true}`
					if inc != "" {
						ans = `{"id":"wrk_1","name":"n","service_mode":true,"incarnation":"` + inc + `"}`
					}
					_, _ = w.Write([]byte(`{"status":"ok","data":` + ans + `}`))
					return
				}
				parts := strings.Split(r.URL.Path, "/")
				mu.Lock()
				seen[r.Method+" "+parts[len(parts)-1]] = r.Header.Get(WorkerIncarnationHeader)
				mu.Unlock()
				switch {
				case strings.HasSuffix(r.URL.Path, "/work"):
					w.WriteHeader(http.StatusNoContent)
				case strings.HasSuffix(r.URL.Path, "/services"):
					_, _ = w.Write([]byte(`{"status":"ok","data":[{"task":{"id":"svc_1"},"stop_requested":true,"submission_live":false}]}`))
				default:
					_, _ = w.Write([]byte(`{"status":"ok","data":{}}`))
				}
			}))
			defer srv.Close()

			c := NewClient(srv.URL, nil)
			c.SetWorkerKey("gwk_test")
			if _, err := c.Register(context.Background(), "n", "h", "g", "apptainer", RegisterOptions{ServiceMode: true, Resumable: true}); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if _, err := c.Heartbeat(ctx, []string{"t"}, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Checkout(ctx); err != nil {
				t.Fatal(err)
			}
			if err := c.ReportStatus(ctx, "t", model.TaskStateRunning); err != nil {
				t.Fatal(err)
			}
			if err := c.ReportComplete(ctx, "t", TaskResult{State: model.TaskStateFailed}); err != nil {
				t.Fatal(err)
			}
			got, err := c.AssignedServices(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || got[0].Task == nil || got[0].Task.ID != "svc_1" || !got[0].StopRequested || got[0].SubmissionLive {
				t.Errorf("AssignedServices = %+v", got)
			}
			if err := c.Deregister(ctx); err != nil {
				t.Fatal(err)
			}
			// PUT heartbeat, GET work, PUT status, PUT complete, GET services,
			// DELETE wrk_1.
			want := []string{"PUT heartbeat", "GET work", "PUT status", "PUT complete", "GET services", "DELETE wrk_1"}
			mu.Lock()
			defer mu.Unlock()
			for _, k := range want {
				h, ok := seen[k]
				if !ok {
					t.Errorf("no %s request", k)
					continue
				}
				if h != inc {
					t.Errorf("%s: %s = %q, want %q", k, WorkerIncarnationHeader, h, inc)
				}
			}
		})
	}
}

// A 409 WorkerRowTakenOver to a checkout is recognised (the checkout error
// keeps its status).
func TestClientCheckout_TakenOverRecognised(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"status":"error","error":{"code":"CONFLICT","message":"` + WorkerRowTakenOver + `"}}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, nil)
	_, err := c.Checkout(context.Background())
	if !IsWorkerRowTakenOver(err) {
		t.Errorf("Checkout error %v not recognised as taken over", err)
	}
	if err == nil || !strings.HasPrefix(err.Error(), "checkout: HTTP 409: ") {
		t.Errorf("Checkout error = %v, want the text as before (checkout: HTTP 409: <body>)", err)
	}
}
