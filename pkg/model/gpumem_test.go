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
	bad := []struct {
		name string
		in   any
	}{
		{"zero", 0},
		{"negative", -1},
		{"negative string", "-1"},
		{"decimal GiB", "1.5GiB"},
		{"decimal float", 1.5},
		{"GB", "24GB"},
		{"G", "24G"},
		{"lower case gib", "24gib"},
		{"empty", ""},
		{"unit only", "GiB"},
		{"zero GiB", "0GiB"},
		{"leading space", " 24GiB"},
		{"above maximum int", MaxGPUMemoryMB + 1},
		{"above maximum GiB", "1025GiB"},
		{"huge digits", "99999999999999999999999MiB"},
		{"bool", true},
		{"nil", nil},
		{"list", []any{1}},
	}
	for _, tt := range bad {
		t.Run("refuse "+tt.name, func(t *testing.T) {
			got, err := ParseGPUMemory(tt.in)
			if err == nil {
				t.Fatalf("ParseGPUMemory(%v) = %d, want an error", tt.in, got)
			}
			if !strings.Contains(err.Error(), "GiB") {
				t.Errorf("error %q does not name the accepted forms", err)
			}
		})
	}
}
