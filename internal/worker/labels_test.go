package worker

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/me/gowe/pkg/model"
)

func TestCheckWorkerLabels(t *testing.T) {
	tests := []struct {
		name        string
		route, excl []string
		serviceMode bool
		wantRoute   []string
		wantExcl    []string
		wantErr     string
	}{
		{name: "none"},
		{name: "route sorted", route: []string{"tier=b", "role=a"}, wantRoute: []string{"role=a", "tier=b"}},
		{name: "exclusive implies route", excl: []string{"role=a"}, wantRoute: []string{"role=a"}, wantExcl: []string{"role=a"}},
		{name: "exclusive added to route and sorted", route: []string{"tier=b"}, excl: []string{"role=a"},
			wantRoute: []string{"role=a", "tier=b"}, wantExcl: []string{"role=a"}},
		{name: "exclusive also listed as route", route: []string{"role=a"}, excl: []string{"role=a"},
			wantRoute: []string{"role=a"}, wantExcl: []string{"role=a"}},
		{name: "bad grammar", route: []string{"Role=A"}, wantErr: "worker labels"},
		{name: "reserved key", route: []string{"host=a"}, wantErr: "reserved"},
		{name: "duplicate key", route: []string{"role=a", "role=b"}, wantErr: "worker labels"},
		{name: "service mode with labels", route: []string{"role=a"}, serviceMode: true, wantErr: "service-mode"},
		{name: "service mode with exclusive", excl: []string{"role=a"}, serviceMode: true, wantErr: "service-mode"},
		{name: "service mode without labels", serviceMode: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, x, err := checkWorkerLabels(tt.route, tt.excl, tt.serviceMode)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(r) != len(tt.wantRoute) || (len(r) > 0 && !reflect.DeepEqual(r, tt.wantRoute)) {
				t.Errorf("route = %v, want %v", r, tt.wantRoute)
			}
			if len(x) != len(tt.wantExcl) || (len(x) > 0 && !reflect.DeepEqual(x, tt.wantExcl)) {
				t.Errorf("exclusive = %v, want %v", x, tt.wantExcl)
			}
		})
	}
}

func labelWorker(route, excl []string) *Worker {
	return &Worker{
		routeLabels:     route,
		exclusiveLabels: excl,
		logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func TestLabelRefusal(t *testing.T) {
	withLabels := func(l string) *model.Task { return &model.Task{RuntimeHints: &model.RuntimeHints{Labels: l}} }
	tests := []struct {
		name    string
		route   []string
		excl    []string
		task    *model.Task
		refused bool
	}{
		{"plain worker, task without hints", nil, nil, &model.Task{}, false},
		{"plain worker, task with labels", nil, nil, withLabels("role=a"), false},
		{"route-only worker never refuses", []string{"role=a"}, nil, &model.Task{}, false},
		{"exclusive, task without hints", []string{"role=a"}, []string{"role=a"}, &model.Task{}, true},
		{"exclusive, task without labels", []string{"role=a"}, []string{"role=a"}, withLabels(""), true},
		{"exclusive, other labels", []string{"role=a"}, []string{"role=a"}, withLabels("role=b"), true},
		{"exclusive, only one of two", []string{"role=a", "tier=b"}, []string{"role=a", "tier=b"}, withLabels("role=a"), true},
		{"exclusive, exact", []string{"role=a"}, []string{"role=a"}, withLabels("role=a"), false},
		{"exclusive, task has more", []string{"role=a"}, []string{"role=a"}, withLabels("role=a,tier=b"), false},
		{"exclusive plus route, task has exclusive only", []string{"role=a", "tier=b"}, []string{"role=a"}, withLabels("role=a"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := labelWorker(tt.route, tt.excl).labelRefusal(tt.task)
			if (err != nil) != tt.refused {
				t.Fatalf("labelRefusal = %v, want refused=%v", err, tt.refused)
			}
		})
	}
}

func TestCheckLabelsEcho(t *testing.T) {
	tests := []struct {
		name    string
		route   []string
		excl    []string
		reg     model.Worker
		wantErr bool
	}{
		{"no labels", nil, nil, model.Worker{}, false},
		{"exclusive not echoed", []string{"role=a"}, []string{"role=a"}, model.Worker{RouteLabels: []string{"role=a"}}, true},
		{"exclusive echoed", []string{"role=a"}, []string{"role=a"},
			model.Worker{RouteLabels: []string{"role=a"}, ExclusiveLabels: []string{"role=a"}}, false},
		{"exclusive echoed differently", []string{"role=a"}, []string{"role=a"},
			model.Worker{RouteLabels: []string{"role=a"}, ExclusiveLabels: []string{"role=b"}}, true},
		{"route-only not echoed is only a warning", []string{"role=a"}, nil, model.Worker{}, false},
		{"route-only echoed", []string{"role=a"}, nil, model.Worker{RouteLabels: []string{"role=a"}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := labelWorker(tt.route, tt.excl).checkLabelsEcho(&tt.reg)
			if (err != nil) != tt.wantErr {
				t.Fatalf("checkLabelsEcho = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestClientRegister_SendsLabels(t *testing.T) {
	tests := []struct {
		name string
		opts RegisterOptions
		want map[string]any // nil = key absent
	}{
		{"both", RegisterOptions{RouteLabels: []string{"role=a", "tier=b"}, ExclusiveLabels: []string{"role=a"}},
			map[string]any{"route_labels": []any{"role=a", "tier=b"}, "exclusive_labels": []any{"role=a"}}},
		{"route only", RegisterOptions{RouteLabels: []string{"role=a"}},
			map[string]any{"route_labels": []any{"role=a"}, "exclusive_labels": nil}},
		{"none omitted", RegisterOptions{}, map[string]any{"route_labels": nil, "exclusive_labels": nil}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var body map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(raw, &body)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"status":"ok","data":{"id":"wrk_1","name":"n"}}`))
			}))
			defer srv.Close()
			c := NewClient(srv.URL, nil)
			if _, err := c.Register(context.Background(), "n", "h", "default", "none", tt.opts); err != nil {
				t.Fatalf("Register: %v", err)
			}
			for k, want := range tt.want {
				got, present := body[k]
				if want == nil {
					if present {
						t.Errorf("%s = %v, want absent", k, got)
					}
					continue
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s = %v, want %v", k, got, want)
				}
			}
		})
	}
}
