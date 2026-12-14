package worker

import (
	"testing"

	"github.com/me/gowe/pkg/model"
)

func TestLegacyTaskRefusal(t *testing.T) {
	tests := []struct {
		name   string
		inputs map[string]any
		ok     bool
	}{
		{"plain command", map[string]any{"_base_command": []any{"true"}, "_output_globs": map[string]any{"out": "out.txt"}, "n": 3}, true},
		{"Directory input", map[string]any{"_base_command": []any{"true"},
			"d": map[string]any{"class": "Directory", "location": "file:///"}}, false},
		{"File in a record", map[string]any{"_base_command": []any{"true"},
			"r": map[string]any{"f": []any{map[string]any{"class": "File", "path": "/etc/passwd"}}}}, false},
		{"glob leaving the task dir", map[string]any{"_base_command": []any{"true"},
			"_output_globs": map[string]any{"out": "../../etc/passwd"}}, false},
		{"absolute glob", map[string]any{"_base_command": []any{"true"},
			"_output_globs": map[string]any{"out": "/etc/passwd"}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := legacyTaskRefusal(&model.Task{ID: "t", Inputs: tt.inputs})
			if (err == nil) != tt.ok {
				t.Errorf("legacyTaskRefusal = %v, want ok %v", err, tt.ok)
			}
		})
	}
}
