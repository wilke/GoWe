package model

import (
	"strings"
	"testing"
)

func TestParseGPUMemory(t *testing.T) {
	ok := []struct {
		name string
		in   any
		want int64
	}{
		{"GiB string", "24GiB", 24576},
		{"MiB string", "512MiB", 512},
		{"int", 24576, 24576},
		{"int64", int64(24576), 24576},
		{"float64 whole (JSON)", float64(24576), 24576},
		{"plain string", "24576", 24576},
		{"space before unit", "24 GiB", 24576},
		{"several spaces before unit", "512  MiB", 512},
		{"maximum", MaxGPUMemoryMB, MaxGPUMemoryMB},
		{"maximum in GiB", "1024GiB", MaxGPUMemoryMB},
	}
	for _, tt := range ok {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseGPUMemory(tt.in)
			if err != nil || got != tt.want {
				t.Fatalf("ParseGPUMemory(%v) = %d, %v; want %d", tt.in, got, err, tt.want)
			}
		})
	}
	const (
		notValid = "is not valid"
		zero     = "must be greater than zero"
		tooBig   = "above the maximum"
		notInt   = "is not an integer"
	)
	bad := []struct {
		name string
		in   any
		want string
	}{
		{"zero", 0, zero},
		{"negative", -1, zero},
		{"negative string", "-1", notValid},
		{"very negative float", -2e6, zero},
		{"decimal GiB", "1.5GiB", notValid},
		{"decimal float", 1.5, notInt},
		{"GB", "24GB", notValid},
		{"G", "24G", notValid},
		{"lower case gib", "24gib", notValid},
		{"empty", "", notValid},
		{"unit only", "GiB", notValid},
		{"zero GiB", "0GiB", zero},
		{"leading space", " 24GiB", notValid},
		{"above maximum int", int(MaxGPUMemoryMB + 1), tooBig},
		{"above maximum int64", MaxGPUMemoryMB + 1, tooBig},
		{"above maximum uint64", uint64(MaxGPUMemoryMB) + 1, tooBig},
		{"above maximum float", float64(MaxGPUMemoryMB) + 1, tooBig},
		{"above maximum GiB", "1025GiB", tooBig},
		{"huge digits", "99999999999999999999999MiB", tooBig},
		{"bool", true, notValid},
		{"nil", nil, notValid},
		{"list", []any{1}, notValid},
	}
	for _, tt := range bad {
		t.Run("refuse "+tt.name, func(t *testing.T) {
			got, err := ParseGPUMemory(tt.in)
			if err == nil {
				t.Fatalf("ParseGPUMemory(%v) = %d, want an error", tt.in, got)
			}
			if !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), "GiB") {
				t.Errorf("error %q does not contain %q and the accepted forms", err, tt.want)
			}
		})
	}
	if got, err := ParseGPUMemory(uint64(24576)); err != nil || got != 24576 {
		t.Errorf("uint64: %d, %v", got, err)
	}
}
