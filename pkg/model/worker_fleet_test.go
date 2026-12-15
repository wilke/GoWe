package model

import (
	"testing"
	"time"
)

func TestFleetDegradedLabels(t *testing.T) {
	tests := []struct {
		name string
		in   map[string]string
		want map[string]string
	}{
		{"nil", nil, nil},
		{"unrelated labels dropped", map[string]string{"rack": "7"}, nil},
		{"degraded kept, others dropped",
			map[string]string{"inherit_host_env": "true", "apptainer_containall": "false", "rack": "7"},
			map[string]string{"inherit_host_env": "true", "apptainer_containall": "false"}},
		{"host tools kept", map[string]string{"host_tools": "true"}, map[string]string{"host_tools": "true"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := fleetDegradedLabels(tt.in)
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for k, v := range tt.want {
				if got[k] != v {
					t.Errorf("%s = %q, want %q", k, got[k], v)
				}
			}
		})
	}
}

// FleetView keeps exactly the fleet roster's fields and leaves the worker
// it was taken from unchanged.
func TestWorkerFleetView(t *testing.T) {
	now := time.Now().UTC()
	slots := 4
	w := &Worker{
		ID: "wrk_1", Name: "n", Hostname: "host", Group: "g", State: WorkerStateOnline,
		Runtime: RuntimeApptainer, GPUEnabled: true, GPUDevice: "0", Version: "abc",
		Datasets: map[string]string{"d": "/data"}, Labels: map[string]string{"rack": "7", "inherit_host_env": "true"},
		LastSeen: now, CurrentTask: "task_1", RegisteredAt: now, HostID: "hid", Slots: &slots,
		GPUs: []GPUInfo{{UUID: "GPU-1"}}, KeyID: "key", PeerAddr: "192.0.2.1",
	}
	got := w.FleetView()
	if got.ID != "wrk_1" || got.Name != "n" || got.Group != "g" || got.State != WorkerStateOnline ||
		got.Runtime != RuntimeApptainer || !got.GPUEnabled || got.Version != "abc" ||
		!got.LastSeen.Equal(now) || got.CurrentTask != "task_1" {
		t.Errorf("roster fields differ: %+v", got)
	}
	if got.Hostname != "" || got.GPUDevice != "" || got.Datasets != nil || !got.RegisteredAt.IsZero() ||
		got.HostID != "" || got.Slots != nil || got.GPUs != nil || got.KeyID != "" || got.PeerAddr != "" {
		t.Errorf("fields outside the roster kept: %+v", got)
	}
	if len(got.Labels) != 1 || got.Labels["inherit_host_env"] != "true" {
		t.Errorf("labels = %v, want only the degraded-mode label", got.Labels)
	}
	if w.Hostname != "host" || len(w.Labels) != 2 {
		t.Error("the original worker was modified")
	}
}
