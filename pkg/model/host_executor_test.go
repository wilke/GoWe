package model

import "testing"

func TestIsServerHostExecutor(t *testing.T) {
	tests := []struct {
		t    ExecutorType
		want bool
	}{
		{ExecutorTypeWorker, false},
		{ExecutorTypeBVBRC, false},
		{ExecutorTypeSubworkflow, false},
		{ExecutorTypeLocal, true},
		{ExecutorTypeContainer, true},
		{ExecutorTypeApptainer, true},
		{"docker", true},
		{"no-such-executor", true},
		{"", true},
	}
	for _, tt := range tests {
		t.Run(string(tt.t), func(t *testing.T) {
			if got := IsServerHostExecutor(tt.t); got != tt.want {
				t.Errorf("IsServerHostExecutor(%q) = %v, want %v", tt.t, got, tt.want)
			}
		})
	}
}
