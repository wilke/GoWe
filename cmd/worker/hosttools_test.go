package main

import (
	"strings"
	"testing"
)

func TestCheckHostToolsFlag(t *testing.T) {
	tests := []struct {
		name                string
		declared, installed string
		allow               bool
		wantErr             bool
	}{
		{"apptainer", "apptainer", "apptainer", false, false},
		{"docker", "docker", "docker", false, false},
		{"none and apptainer", "none,apptainer", "none,apptainer", false, false},
		{"none alone", "none", "none", false, true},
		{"none alone, allowed", "none", "none", true, false},
		{"declared runtime not installed", "apptainer", "none", false, true},
		{"declared runtime not installed, allowed", "apptainer", "none", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkHostToolsFlag(tt.declared, tt.installed, tt.allow)
			if (err != nil) != tt.wantErr {
				t.Fatalf("checkHostToolsFlag = %v, want error %v", err, tt.wantErr)
			}
			if err != nil && (!strings.Contains(err.Error(), "--allow-host-tools") || !strings.Contains(err.Error(), tt.declared)) {
				t.Errorf("error %q should name --allow-host-tools and --runtime %s", err, tt.declared)
			}
		})
	}
}
