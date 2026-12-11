package worker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

func TestParseGPUMemoryCSV(t *testing.T) {
	ok := func(total, used, free int64) gpuMemSample {
		return gpuMemSample{TotalMB: total, UsedMB: used, FreeMB: free}
	}
	tests := []struct {
		name    string
		in      string
		want    map[string]gpuMemSample // samples without Err
		wantErr map[string]string       // uuid -> substring of its Err
	}{
		{"two GPUs", "GPU-a, 98304, 1000, 97304\nGPU-b, 49152, 0, 49152\n",
			map[string]gpuMemSample{"GPU-a": ok(98304, 1000, 97304), "GPU-b": ok(49152, 0, 49152)}, nil},
		{"blank lines ignored", "\n  GPU-a,1,0,1\n\n", map[string]gpuMemSample{"GPU-a": ok(1, 0, 1)}, nil},
		{"empty output", "", map[string]gpuMemSample{}, nil},
		{"too few fields: only that device", "GPU-a, 98304, 1000\nGPU-b, 1, 0, 1",
			map[string]gpuMemSample{"GPU-b": ok(1, 0, 1)}, map[string]string{"GPU-a": "want 4 fields"}},
		{"empty uuid ignored", " , 1, 0, 1\nGPU-b, 1, 0, 1", map[string]gpuMemSample{"GPU-b": ok(1, 0, 1)}, nil},
		{"[N/A]: only that device", "GPU-a, 98304, [N/A], 97304\nGPU-b, 1, 0, 1",
			map[string]gpuMemSample{"GPU-b": ok(1, 0, 1)}, map[string]string{"GPU-a": "invalid memory.used"}},
		{"negative", "GPU-a, 98304, 0, -1", map[string]gpuMemSample{}, map[string]string{"GPU-a": "invalid memory.free"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseGPUMemoryCSV(tt.in)
			if len(got) != len(tt.want)+len(tt.wantErr) {
				t.Fatalf("got %v, want %v and errors for %v", got, tt.want, tt.wantErr)
			}
			for k, v := range tt.want {
				if got[k] != v {
					t.Errorf("%s = %+v, want %+v", k, got[k], v)
				}
			}
			for k, sub := range tt.wantErr {
				if e := got[k].Err; e == nil || !strings.Contains(e.Error(), sub) {
					t.Errorf("%s error = %v, want %q", k, e, sub)
				}
			}
		})
	}
}

// One unreadable line spoils only its own device: the check passes when that
// device is not assigned, and fails closed when it is.
func TestStartCheck_UnreadableDeviceLine(t *testing.T) {
	shortMemRetry(t)
	reading := fixedReading(parseGPUMemoryCSV("GPU-a, 98304, 0, 98304\nGPU-b, 98304, 0, 98304\nGPU-x, [N/A], [N/A], [N/A]\n"))
	t.Run("unassigned device", func(t *testing.T) {
		var calls atomic.Int32
		w := memCheckWorker(&calls, reading)
		if err := w.gpuStartCheck(context.Background(), memCheckGPUs, 1024); err != nil {
			t.Errorf("start check: %v", err)
		}
	})
	t.Run("assigned device", func(t *testing.T) {
		var calls atomic.Int32
		w := memCheckWorker(&calls, reading)
		gpus := []model.ServiceGPU{{UUID: "GPU-a", Index: 0}, {UUID: "GPU-x", Index: 7}}
		err := w.gpuStartCheck(context.Background(), gpus, 1024)
		if err == nil || !strings.Contains(err.Error(), "cannot read the free memory of GPU GPU-x") || !strings.Contains(err.Error(), "invalid memory.total") {
			t.Errorf("err = %v, want a fail-closed error naming GPU-x", err)
		}
		if calls.Load() != 2 {
			t.Errorf("%d readings, want 2 (one retry)", calls.Load())
		}
	})
}

// The reader is asked for exactly the assigned devices (nvidia-smi -i).
func TestStartCheck_ReadsOnlyAssignedDevices(t *testing.T) {
	var asked []string
	w := &Worker{
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		gpuMemory: func(_ context.Context, uuids []string) (map[string]gpuMemSample, error) {
			asked = append([]string(nil), uuids...)
			return parseGPUMemoryCSV("GPU-a, 98304, 0, 98304\nGPU-b, 98304, 0, 98304"), nil
		},
	}
	if err := w.gpuStartCheck(context.Background(), memCheckGPUs, 1024); err != nil {
		t.Fatal(err)
	}
	if strings.Join(asked, ",") != "GPU-a,GPU-b" {
		t.Errorf("asked for %v, want [GPU-a GPU-b]", asked)
	}
}

// memCheckWorker is a worker whose memory reader returns the readings in
// turn (the last one repeated), counting the calls.
func memCheckWorker(calls *atomic.Int32, readings ...func() (map[string]gpuMemSample, error)) *Worker {
	return &Worker{
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		gpuMemory: func(context.Context, []string) (map[string]gpuMemSample, error) {
			n := int(calls.Add(1)) - 1
			if n >= len(readings) {
				n = len(readings) - 1
			}
			return readings[n]()
		},
	}
}

func fixedReading(m map[string]gpuMemSample) func() (map[string]gpuMemSample, error) {
	return func() (map[string]gpuMemSample, error) { return m, nil }
}

// shortMemRetry shrinks the start check's retry delay for one test.
func shortMemRetry(t *testing.T) {
	t.Helper()
	orig := gpuMemRetryDelay
	gpuMemRetryDelay = time.Millisecond
	t.Cleanup(func() { gpuMemRetryDelay = orig })
}

var memCheckGPUs = []model.ServiceGPU{{UUID: "GPU-a", Index: 0}, {UUID: "GPU-b", Index: 3}}

func TestStartCheck_FailsWithFreeMemoryInMessage(t *testing.T) {
	var calls atomic.Int32
	w := memCheckWorker(&calls, fixedReading(map[string]gpuMemSample{
		"GPU-a": {TotalMB: 98304, UsedMB: 1000, FreeMB: 97304},
		"GPU-b": {TotalMB: 98304, UsedMB: 80000, FreeMB: 18304},
	}))
	err := w.gpuStartCheck(context.Background(), memCheckGPUs, 24576)
	if err == nil {
		t.Fatal("start check passed with 18304 MiB free for 24576 declared")
	}
	msg := err.Error()
	for _, want := range []string{"GPU 3 (GPU-b) has 18304 MiB free", "declares 24576 MiB per GPU", "total 98304 MiB, used 80000 MiB", "The service was not started"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "GPU-a") {
		t.Errorf("message names the device with enough memory:\n%s", msg)
	}
	if calls.Load() != 1 {
		t.Errorf("%d readings, want 1 (a reading that worked is not retried)", calls.Load())
	}
}

func TestStartCheck_PassesWhenFree(t *testing.T) {
	var calls atomic.Int32
	w := memCheckWorker(&calls, fixedReading(map[string]gpuMemSample{
		"GPU-a": {TotalMB: 98304, UsedMB: 73728, FreeMB: 24576}, // exactly the declared amount
		"GPU-b": {TotalMB: 98304, UsedMB: 0, FreeMB: 98304},
		"GPU-c": {TotalMB: 98304, UsedMB: 98304, FreeMB: 0}, // not assigned
	}))
	if err := w.gpuStartCheck(context.Background(), memCheckGPUs, 24576); err != nil {
		t.Errorf("start check: %v", err)
	}
}

func TestStartCheck_NvidiaSMIFailureFailsTask(t *testing.T) {
	shortMemRetry(t)
	boom := func() (map[string]gpuMemSample, error) { return nil, errors.New("nvidia-smi: exit status 9") }
	missing := fixedReading(map[string]gpuMemSample{"GPU-a": {TotalMB: 98304, FreeMB: 98304}})
	good := fixedReading(map[string]gpuMemSample{"GPU-a": {TotalMB: 98304, FreeMB: 98304}, "GPU-b": {TotalMB: 98304, FreeMB: 98304}})
	tests := []struct {
		name      string
		readings  []func() (map[string]gpuMemSample, error)
		wantErr   string // "" = passes
		wantCalls int32
	}{
		{"error twice: fails closed", []func() (map[string]gpuMemSample, error){boom}, "cannot read the free memory of GPU GPU-a,GPU-b: nvidia-smi: exit status 9", 2},
		{"device missing twice: fails closed", []func() (map[string]gpuMemSample, error){missing}, "cannot read the free memory of GPU GPU-b", 2},
		{"error then a good reading: passes", []func() (map[string]gpuMemSample, error){boom, good}, "", 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			w := memCheckWorker(&calls, tt.readings...)
			err := w.gpuStartCheck(context.Background(), memCheckGPUs, 1024)
			if tt.wantErr == "" && err != nil {
				t.Errorf("start check: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Errorf("err = %v, want %q", err, tt.wantErr)
			}
			if calls.Load() != tt.wantCalls {
				t.Errorf("%d readings, want %d", calls.Load(), tt.wantCalls)
			}
		})
	}
}

func TestGPUMemoryFraction(t *testing.T) {
	tests := []struct {
		mem, total int64
		want       float64
	}{
		{24576, 98304, 0.25},
		{24576, 81920, 0.3},    // 0.3 exactly
		{30000, 81559, 0.3678}, // 0.367831... rounded down
		{1, 0, 0},
		{0, 98304, 0},
	}
	for _, tt := range tests {
		if got := gpuMemoryFraction(tt.mem, tt.total); got != tt.want {
			t.Errorf("gpuMemoryFraction(%d, %d) = %v, want %v", tt.mem, tt.total, got, tt.want)
		}
	}
}

// A share that cannot be expressed as a fraction above 0 refuses the
// service instead of leaving the input (and its default) as submitted.
func TestServiceMemoryFraction(t *testing.T) {
	inv := []model.GPUInfo{{Index: 0, UUID: "GPU-a", MemTotalMB: 143771}, {Index: 1, UUID: "GPU-z"}}
	w := &Worker{gpuInventory: inv}
	tests := []struct {
		name    string
		mem     int64
		claims  []gpuClaim
		want    float64
		wantErr []string
	}{
		{"expressible", 35942, []gpuClaim{{Device: "GPU-a", MemMB: 35942}}, 0.2499, nil},
		{"too small", 10, []gpuClaim{{Device: "GPU-a", MemMB: 10}}, 0,
			[]string{`gpu_memory_fraction_input "frac"`, "declares 10 MiB per GPU", "too small to express as a fraction", "143771 MiB", "not started"}},
		{"device total unknown", 1024, []gpuClaim{{Device: "GPU-z", MemMB: 1024}}, 0,
			[]string{"declares 1024 MiB per GPU", "device total is unknown", "not started"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := w.serviceMemoryFraction("frac", tt.mem, tt.claims)
			if tt.wantErr == nil {
				if err != nil || got != tt.want {
					t.Errorf("= (%v, %v), want %v", got, err, tt.want)
				}
				return
			}
			if err == nil {
				t.Fatalf("= %v, want an error", got)
			}
			for _, sub := range tt.wantErr {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("error %q lacks %q", err, sub)
				}
			}
		})
	}
}
