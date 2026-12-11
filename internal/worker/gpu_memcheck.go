package worker

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/me/gowe/pkg/model"
)

// nvidiaSMIMemoryArgs asks nvidia-smi for one "uuid, memory.total,
// memory.used, memory.free" CSV line per GPU, memory in MiB; readGPUMemory
// adds "-i <uuid>,<uuid>" so only the assigned devices are read.
var nvidiaSMIMemoryArgs = []string{"--query-gpu=uuid,memory.total,memory.used,memory.free", "--format=csv,noheader,nounits"}

// gpuMemRetryDelay is the wait before the one retry of a failed memory
// reading. A variable so tests can shrink it.
var gpuMemRetryDelay = 2 * time.Second

// gpuMemSample is one GPU's memory at the moment of a reading, in MiB, or
// Err when its line could not be read.
type gpuMemSample struct {
	TotalMB int64
	UsedMB  int64
	FreeMB  int64
	Err     error
}

// gpuMemoryReader reads the memory of the GPUs uuids, by UUID
// (readGPUMemory; replaced in tests). It may return other devices too.
type gpuMemoryReader func(ctx context.Context, uuids []string) (map[string]gpuMemSample, error)

// readGPUMemory reads the memory of the GPUs uuids through nvidia-smi
// (-i with the UUID list: an unrelated GPU cannot spoil the reading).
func readGPUMemory(ctx context.Context, uuids []string) (map[string]gpuMemSample, error) {
	args := append(append([]string(nil), nvidiaSMIMemoryArgs...), "-i", strings.Join(uuids, ","))
	out, err := runNvidiaSMI(ctx, args...)
	if err != nil {
		return nil, err
	}
	return parseGPUMemoryCSV(string(out)), nil
}

// parseGPUMemoryCSV parses nvidia-smi "uuid, memory.total, memory.used,
// memory.free" CSV output (noheader, nounits), by UUID. Blank lines and lines
// without a uuid are ignored; a line of a device whose values cannot be read
// gives that device a sample with Err set, so only a check that needs that
// device fails (closed).
func parseGPUMemoryCSV(out string) map[string]gpuMemSample {
	samples := map[string]gpuMemSample{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Split(line, ",")
		uuid := strings.TrimSpace(fields[0])
		if uuid == "" {
			continue
		}
		if len(fields) != 4 {
			samples[uuid] = gpuMemSample{Err: fmt.Errorf("nvidia-smi memory line %q: want 4 fields, got %d", line, len(fields))}
			continue
		}
		var v [3]int64
		var bad error
		for i, name := range []string{"memory.total", "memory.used", "memory.free"} {
			f := strings.TrimSpace(fields[i+1])
			n, err := strconv.ParseInt(f, 10, 64)
			if err != nil || n < 0 {
				bad = fmt.Errorf("nvidia-smi memory line %q: invalid %s %q", line, name, f)
				break
			}
			v[i] = n
		}
		if bad != nil {
			samples[uuid] = gpuMemSample{Err: bad}
			continue
		}
		samples[uuid] = gpuMemSample{TotalMB: v[0], UsedMB: v[1], FreeMB: v[2]}
	}
	return samples
}

// gpuStartCheck checks, right before a shared service is launched, that
// memMB MiB (its gowe:Execution.gpu_memory) are free on every device in gpus.
// The reading is retried once after gpuMemRetryDelay when it fails or misses
// a device; it fails closed. The error is the text the task is reported
// FAILED with: one line per device without enough free memory, or the
// reading's failure.
func (w *Worker) gpuStartCheck(ctx context.Context, gpus []model.ServiceGPU, memMB int64) error {
	samples, err := w.readGPUSamples(ctx, gpus)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(gpuMemRetryDelay):
		}
		if samples, err = w.readGPUSamples(ctx, gpus); err != nil {
			return err
		}
	}
	var lines []string
	for i, g := range gpus {
		s := samples[i]
		if s.FreeMB >= memMB {
			continue
		}
		lines = append(lines, fmt.Sprintf("GPU %d (%s) has %d MiB free, the service declares %d MiB per GPU (gowe:Execution.gpu_memory): total %d MiB, used %d MiB. Memory is held by a process GoWe did not start, or by a service that uses more than it declared. The service was not started; submit it again when the memory is free.",
			g.Index, g.UUID, s.FreeMB, memMB, s.TotalMB, s.UsedMB))
	}
	if len(lines) > 0 {
		return fmt.Errorf("%s", strings.Join(lines, "\n"))
	}
	return nil
}

// readGPUSamples reads the memory of the devices in gpus, in that order: an
// error when the reading fails or misses one of them.
func (w *Worker) readGPUSamples(ctx context.Context, gpus []model.ServiceGPU) ([]gpuMemSample, error) {
	read := w.gpuMemory
	if read == nil {
		read = readGPUMemory
	}
	uuids := make([]string, len(gpus))
	for i, g := range gpus {
		if g.UUID == "" {
			return nil, fmt.Errorf("cannot read the free memory of GPU %d: it has no UUID", g.Index)
		}
		uuids[i] = g.UUID
	}
	all, err := read(ctx, uuids)
	if err != nil {
		return nil, fmt.Errorf("cannot read the free memory of GPU %s: %w", strings.Join(uuids, ","), err)
	}
	out := make([]gpuMemSample, len(gpus))
	for i, g := range gpus {
		s, ok := all[g.UUID]
		switch {
		case !ok:
			return nil, fmt.Errorf("cannot read the free memory of GPU %s: nvidia-smi does not list it", g.UUID)
		case s.Err != nil:
			return nil, fmt.Errorf("cannot read the free memory of GPU %s: %w", g.UUID, s.Err)
		}
		out[i] = s
	}
	return out, nil
}

// gpuMemoryFraction is the value given to a service's
// gpu_memory_fraction_input: memMB over maxTotalMB, the largest total among
// its devices, rounded down to 4 decimals, so no device gets more than was
// declared. 0 when maxTotalMB is unknown.
func gpuMemoryFraction(memMB, maxTotalMB int64) float64 {
	if memMB <= 0 || maxTotalMB <= 0 {
		return 0
	}
	return math.Floor(float64(memMB)/float64(maxTotalMB)*1e4) / 1e4
}

// serviceMemoryFraction is the value for the gpu_memory_fraction_input input
// of a service sharing its devices (claims) with memMB MiB each, or an error
// (the service is not started) when it cannot be expressed as a fraction
// above 0: the devices' total memory is unknown, or memMB is too small for 4
// decimals. Leaving the input as submitted would let a default such as 0.9
// take most of a shared device.
func (w *Worker) serviceMemoryFraction(input string, memMB int64, claims []gpuClaim) (float64, error) {
	total := w.claimsMaxTotalMB(claims)
	if total <= 0 {
		return 0, fmt.Errorf("gpu_memory_fraction_input %q cannot be set: the service declares %d MiB per GPU (gowe:Execution.gpu_memory), but the device total is unknown (no memory.total in the GPU inventory); the service was not started", input, memMB)
	}
	f := gpuMemoryFraction(memMB, total)
	if f <= 0 {
		return 0, fmt.Errorf("gpu_memory_fraction_input %q cannot be set: the service declares %d MiB per GPU (gowe:Execution.gpu_memory), too small to express as a fraction of the device total of %d MiB (4 decimals); the service was not started", input, memMB, total)
	}
	return f, nil
}

// claimsMaxTotalMB is the largest inventory total memory among the devices
// of claims (0 when none is known).
func (w *Worker) claimsMaxTotalMB(claims []gpuClaim) int64 {
	var most int64
	for _, c := range claims {
		for _, g := range w.gpuInventory {
			if gpuDeviceID(g) == c.Device && g.MemTotalMB > most {
				most = g.MemTotalMB
			}
		}
	}
	return most
}
