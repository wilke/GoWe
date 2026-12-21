package worker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/me/gowe/pkg/model"
)

func TestClientRegister_SendsCapacity(t *testing.T) {
	tests := []struct {
		name     string
		opts     RegisterOptions
		wantCPUs any
		wantMem  any
	}{
		{"both reported", RegisterOptions{MaxCPUs: 16, MaxMemMB: 32000}, float64(16), float64(32000)},
		{"zero values omitted", RegisterOptions{}, nil, nil},
		{"only cpus", RegisterOptions{MaxCPUs: 4}, float64(4), nil},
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
			if got := body["max_cpus"]; got != tt.wantCPUs {
				t.Errorf("max_cpus = %v, want %v", got, tt.wantCPUs)
			}
			if got := body["max_mem_mb"]; got != tt.wantMem {
				t.Errorf("max_mem_mb = %v, want %v", got, tt.wantMem)
			}
		})
	}
}

func TestClientRegister_SendsHostInventory(t *testing.T) {
	yes, no := true, false
	allAbsent := map[string]any{"host_id": nil, "host_cpus": nil, "host_mem_mb": nil, "slots": nil,
		"cgroup_cpu": nil, "cgroup_memory": nil, "gpus": nil}
	tests := []struct {
		name string
		opts RegisterOptions
		want map[string]any // expected JSON value per key; nil = key absent
	}{
		{"all reported", RegisterOptions{
			HostID:       "0123456789abcdef",
			HostCPUs:     192,
			HostMemMB:    1547000,
			Slots:        1,
			CgroupCPU:    &yes,
			CgroupMemory: &no,
			GPUs:         []model.GPUInfo{{Index: 0, UUID: "GPU-a", Name: "NVIDIA H200 NVL", MemTotalMB: 143771}},
		}, map[string]any{
			"host_id":       "0123456789abcdef",
			"host_cpus":     float64(192),
			"host_mem_mb":   float64(1547000),
			"slots":         float64(1),
			"cgroup_cpu":    true,
			"cgroup_memory": false,
			"gpus":          []any{map[string]any{"index": float64(0), "uuid": "GPU-a", "name": "NVIDIA H200 NVL", "mem_total_mb": float64(143771)}},
		}},
		{"zero values omitted", RegisterOptions{}, allAbsent},
		{"empty gpu list sent", RegisterOptions{GPUs: []model.GPUInfo{}}, map[string]any{"gpus": []any{}}},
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
			for key, want := range tt.want {
				got, present := body[key]
				if want == nil {
					if present {
						t.Errorf("%s = %v, want absent", key, got)
					}
					continue
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s = %#v, want %#v", key, got, want)
				}
			}
		})
	}
}

func TestRegister_SendsGPUShare(t *testing.T) {
	for _, share := range []bool{false, true} {
		fs := newFakeServer(t, regRespOld)
		c := NewClient(fs.srv.URL, nil)
		if _, err := c.Register(t.Context(), "n", "h", "g", "apptainer", RegisterOptions{ServiceMode: true, GPUShare: share}); err != nil {
			t.Fatal(err)
		}
		got, present := fs.registration()["gpu_share"]
		if share && got != true {
			t.Errorf("gpu_share = %v, want true", got)
		}
		if !share && present {
			t.Errorf("gpu_share sent without the flag (%v)", got)
		}
	}
}

// The worker shares GPUs only when it has the flag and the server echoes
// gpu_share; a missing echo is a WARN, not a refusal.
func TestRegister_NoEchoDisablesSharing(t *testing.T) {
	const echo = `{"id":"wrk_1","name":"w","default_task_cores":1,"default_task_ram_mb":100,"gpu_share":true}`
	tests := []struct {
		name     string
		flag     bool
		regResp  string
		want     bool
		wantWarn bool
	}{
		{"flag and echo", true, echo, true, false},
		{"flag, no echo", true, regRespCharging, false, true},
		{"echo without flag", false, echo, false, false},
		{"neither", false, regRespCharging, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := newFakeServer(t, tt.regResp)
			logs := &syncBuffer{}
			w := newLoopTestWorker(t, fs.srv.URL, newBlockingRuntime(), 1, logs)
			w.gpuShareFlag = tt.flag
			run := startWorker(t, w)
			waitFor(t, "registered", func() bool { return strings.Contains(logs.String(), "registered with server") })
			if got := w.gpuShare.Load(); got != tt.want {
				t.Errorf("gpuShare = %v, want %v", got, tt.want)
			}
			if sent := fs.registration()["gpu_share"] == true; sent != tt.flag {
				t.Errorf("gpu_share sent = %v, want %v", sent, tt.flag)
			}
			warned := strings.Contains(logs.String(), "did not accept --gpu-share")
			if warned != tt.wantWarn {
				t.Errorf("WARN logged = %v, want %v:\n%s", warned, tt.wantWarn, logs.String())
			}
			if err := run.stop(); err != nil {
				t.Errorf("Run: %v", err)
			}
		})
	}
}

// artifact_fetch and shock_hosts are sent only when set, and
// artifact_formats only with artifact_fetch; a default registration has
// none of them.
func TestClientRegister_ArtifactFetch(t *testing.T) {
	formats := []string{model.ArtifactFormatSIF, model.ArtifactFormatSquashFS}
	tests := []struct {
		name        string
		opts        RegisterOptions
		wantFetch   any
		wantHosts   any
		wantFormats any
	}{
		{"unset", RegisterOptions{}, nil, nil, nil},
		{"set", RegisterOptions{ArtifactFetch: true, ShockHosts: []string{"shock.example.org"}}, true, []any{"shock.example.org"}, nil},
		{"with formats", RegisterOptions{ArtifactFetch: true, ShockHosts: []string{"shock.example.org"}, ArtifactFormats: formats}, true, []any{"shock.example.org"}, []any{"sif", "squashfs"}},
		{"formats without fetch", RegisterOptions{ArtifactFormats: formats}, nil, nil, nil},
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
			if _, err := c.Register(context.Background(), "n", "h", "default", "apptainer", tt.opts); err != nil {
				t.Fatalf("Register: %v", err)
			}
			if got := body["artifact_fetch"]; !reflect.DeepEqual(got, tt.wantFetch) {
				t.Errorf("artifact_fetch = %v, want %v", got, tt.wantFetch)
			}
			if got := body["shock_hosts"]; !reflect.DeepEqual(got, tt.wantHosts) {
				t.Errorf("shock_hosts = %v, want %v", got, tt.wantHosts)
			}
			if got := body["artifact_formats"]; !reflect.DeepEqual(got, tt.wantFormats) {
				t.Errorf("artifact_formats = %v, want %v", got, tt.wantFormats)
			}
		})
	}
}
