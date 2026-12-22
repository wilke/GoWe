package model

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

const (
	// GPUShareReserveMB is the memory the server keeps free on every GPU
	// that services share (MiB, charged once per device whatever the number
	// of shares). Server placement only.
	GPUShareReserveMB int64 = 1024

	// MaxGPUMemoryMB is the largest gowe:Execution.gpu_memory accepted
	// (1 TiB, in MiB).
	MaxGPUMemoryMB int64 = 1 << 20
)

// The values of gowe:Execution.gpu_placement: where the server puts a
// service's GPU shares among the devices they fit on. Pack (the default)
// prefers a device that already holds shares; spread prefers one with no
// hold, then the fewest shares, then the most free memory.
const (
	GPUPlacementPack   = "pack"
	GPUPlacementSpread = "spread"
)

const gpuMemoryForms = `an integer number of MiB (24576), or a string "<integer>", "<integer>MiB" or "<integer>GiB" (for example "24GiB"; units are case-sensitive)`

// ParseGPUMemory parses the value of gowe:Execution.gpu_memory into MiB. It
// accepts an integer (MiB), or a string "<integer>", "<integer>MiB" or
// "<integer>GiB" with optional spaces before the unit. Units are
// case-sensitive. Zero, negative and decimal values, other units and values
// above MaxGPUMemoryMB are refused.
func ParseGPUMemory(v any) (int64, error) {
	var n int64
	switch x := v.(type) {
	case int:
		n = int64(x)
	case int64:
		n = x
	case uint64:
		if x > uint64(MaxGPUMemoryMB) {
			return 0, tooLargeGPUMemory(fmt.Sprint(x))
		}
		n = int64(x)
	case float64:
		if x != math.Trunc(x) || math.IsInf(x, 0) || math.IsNaN(x) {
			return 0, fmt.Errorf("gpu_memory %v is not an integer; use %s", x, gpuMemoryForms)
		}
		if x > float64(MaxGPUMemoryMB) {
			return 0, tooLargeGPUMemory(fmt.Sprint(x))
		}
		if x < -float64(MaxGPUMemoryMB) {
			return 0, checkErrNonPositive(fmt.Sprint(x))
		}
		n = int64(x)
	case string:
		return parseGPUMemoryString(x)
	default:
		return 0, fmt.Errorf("gpu_memory %v (%T) is not valid; use %s", v, v, gpuMemoryForms)
	}
	return checkGPUMemoryMiB(n, fmt.Sprint(v))
}

func parseGPUMemoryString(s string) (int64, error) {
	digits := s
	unit := ""
	for _, u := range []string{"MiB", "GiB"} {
		if strings.HasSuffix(s, u) {
			unit = u
			digits = strings.TrimRight(strings.TrimSuffix(s, u), " ")
			break
		}
	}
	if digits == "" || strings.Trim(digits, "0123456789") != "" {
		return 0, fmt.Errorf("gpu_memory %q is not valid; use %s", s, gpuMemoryForms)
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || n > MaxGPUMemoryMB {
		return 0, tooLargeGPUMemory(s)
	}
	if unit == "GiB" {
		n <<= 10
	}
	return checkGPUMemoryMiB(n, s)
}

func checkGPUMemoryMiB(n int64, shown string) (int64, error) {
	if n <= 0 {
		return 0, checkErrNonPositive(shown)
	}
	if n > MaxGPUMemoryMB {
		return 0, tooLargeGPUMemory(shown)
	}
	return n, nil
}

func tooLargeGPUMemory(shown string) error {
	return fmt.Errorf("gpu_memory %s is above the maximum of %d MiB (1 TiB); use %s", shown, MaxGPUMemoryMB, gpuMemoryForms)
}

func checkErrNonPositive(shown string) error {
	return fmt.Errorf("gpu_memory %s must be greater than zero; use %s", shown, gpuMemoryForms)
}
