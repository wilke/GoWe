package server

import (
	"context"
	"net/http"
	"reflect"
	"testing"

	"github.com/me/gowe/internal/store"
)

// labelBody is the registration body of batch worker "lw" of group g1 with
// extra fields added.
func labelBody(extra map[string]any) string {
	return resumeBody(withFields(map[string]any{
		"service_mode": nil, "host_id": nil, "gpu_enabled": nil, "gpus": nil, "runtime": "none",
	}, extra))
}

// labelServer returns a server with static worker keys, or, for secret "",
// one with worker authentication off.
func labelServer(t *testing.T, secret string) (*Server, store.Store) {
	t.Helper()
	if secret == "" {
		return testServerWithStore()
	}
	srv, st, _ := newResumeServer(t, nil)
	return srv, st
}

func TestRegisterWorker_Labels_Rejected(t *testing.T) {
	tests := []struct {
		name   string
		secret string
		extra  map[string]any
		want   int
	}{
		{"bad grammar", "secretG1", map[string]any{"route_labels": []string{"Role=A"}}, http.StatusBadRequest},
		{"no equals sign", "secretG1", map[string]any{"route_labels": []string{"role"}}, http.StatusBadRequest},
		{"reserved host key", "secretG1", map[string]any{"route_labels": []string{"host=a"}}, http.StatusBadRequest},
		{"reserved gowe prefix", "secretG1", map[string]any{"route_labels": []string{"gowe.x=1"}}, http.StatusBadRequest},
		{"duplicate key", "secretG1", map[string]any{"route_labels": []string{"role=a", "role=b"}}, http.StatusBadRequest},
		{"seven labels", "secretG1", map[string]any{"route_labels": []string{"a=1", "b=1", "c=1", "d=1", "e=1", "f=1", "g=1"}}, http.StatusBadRequest},
		{"exclusive not in route", "secretG1", map[string]any{"route_labels": []string{"role=a"}, "exclusive_labels": []string{"role=b"}}, http.StatusBadRequest},
		{"exclusive without route", "secretG1", map[string]any{"exclusive_labels": []string{"role=b"}}, http.StatusBadRequest},
		{"service mode", "secretG1", map[string]any{"route_labels": []string{"role=a"}, "service_mode": true, "host_id": "host-1", "gpu_enabled": true,
			"gpus": []map[string]any{{"index": 0, "uuid": "GPU-0", "name": "H200", "mem_total_mb": 1000}}, "runtime": "apptainer"}, http.StatusBadRequest},
		{"anonymous (worker auth off)", "", map[string]any{"route_labels": []string{"role=a"}}, http.StatusForbidden},
		{"key with empty group list", "secretA", map[string]any{"route_labels": []string{"role=a"}}, http.StatusForbidden},
		{"exclusive only, key with empty group list", "secretA", map[string]any{"route_labels": []string{"role=a"}, "exclusive_labels": []string{"role=a"}}, http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, st := labelServer(t, tt.secret)
			code, _, env := registerWith(t, srv, tt.secret, labelBody(tt.extra))
			if code != tt.want {
				t.Fatalf("register = %d %+v, want %d", code, env.Error, tt.want)
			}
			if n := countWorkers(t, st); n != 0 {
				t.Errorf("%d worker rows stored by a refused registration", n)
			}
		})
	}
}

func TestRegisterWorker_Labels_Accepted(t *testing.T) {
	srv, st, _ := newResumeServer(t, nil)
	code, data, env := registerWith(t, srv, "secretG1", labelBody(map[string]any{
		"route_labels":     []string{"role=b", "tier=fast", "role2=x"},
		"exclusive_labels": []string{"tier=fast"},
	}))
	if code != http.StatusCreated {
		t.Fatalf("register = %d %+v, want 201", code, env.Error)
	}
	asStrings := func(v any) []string {
		var out []string
		l, _ := v.([]any)
		for _, e := range l {
			out = append(out, e.(string))
		}
		return out
	}
	route, excl := []string{"role2=x", "role=b", "tier=fast"}, []string{"tier=fast"}
	if got := asStrings(data["route_labels"]); !reflect.DeepEqual(got, route) {
		t.Errorf("answer route_labels = %v, want %v", got, route)
	}
	if got := asStrings(data["exclusive_labels"]); !reflect.DeepEqual(got, excl) {
		t.Errorf("answer exclusive_labels = %v, want %v", got, excl)
	}
	row, err := st.GetWorker(context.Background(), data["id"].(string))
	if err != nil || row == nil {
		t.Fatalf("GetWorker = (%v, %v)", row, err)
	}
	if !reflect.DeepEqual(row.RouteLabels, route) || !reflect.DeepEqual(row.ExclusiveLabels, excl) {
		t.Errorf("stored labels = %v / %v, want %v / %v", row.RouteLabels, row.ExclusiveLabels, route, excl)
	}
}

func TestRegisterWorker_NoLabels_Unchanged(t *testing.T) {
	tests := []struct {
		name   string
		secret string
	}{
		{"anonymous", ""},
		{"key with empty group list", "secretA"},
		{"key naming the group", "secretG1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, st := labelServer(t, tt.secret)
			code, data, env := registerWith(t, srv, tt.secret, labelBody(nil))
			if code != http.StatusCreated {
				t.Fatalf("register = %d %+v, want 201", code, env.Error)
			}
			for _, k := range []string{"route_labels", "exclusive_labels"} {
				if _, ok := data[k]; ok {
					t.Errorf("answer has %q without labels: %v", k, data[k])
				}
			}
			row, err := st.GetWorker(context.Background(), data["id"].(string))
			if err != nil || row == nil {
				t.Fatalf("GetWorker = (%v, %v)", row, err)
			}
			if len(row.RouteLabels) != 0 || len(row.ExclusiveLabels) != 0 {
				t.Errorf("stored labels = %v / %v, want none", row.RouteLabels, row.ExclusiveLabels)
			}
		})
	}
}
