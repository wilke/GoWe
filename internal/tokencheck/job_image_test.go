package tokencheck

import (
	"context"
	"testing"

	"github.com/me/gowe/pkg/model"
)

func TestJobImageRequirement(t *testing.T) {
	img := map[string]any{"class": "gowe:Image", "sha256": "ab"}
	tests := []struct {
		name    string
		inputs  map[string]any
		refused bool
	}{
		{"gowe:Image", map[string]any{"cwl:requirements": []any{img}}, true},
		{"after another class", map[string]any{"cwl:requirements": []any{map[string]any{"class": "DockerRequirement"}, img}}, true},
		{"other classes", map[string]any{"cwl:requirements": []any{map[string]any{"class": "DockerRequirement", "dockerPull": "alpine"}}}, false},
		{"empty list", map[string]any{"cwl:requirements": []any{}}, false},
		{"no key", map[string]any{"x": 1}, false},
		{"not a list", map[string]any{"cwl:requirements": "gowe:Image"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := JobImageRequirement(tt.inputs)
			if (got != nil) != tt.refused {
				t.Fatalf("JobImageRequirement = %+v, want refused %v", got, tt.refused)
			}
			if got != nil && (got.Code != model.ErrValidation || got.Message != JobImageRequirementRefused) {
				t.Errorf("error = %+v, want VALIDATION %q", got, JobImageRequirementRefused)
			}
		})
	}

	// Check applies it to every workflow (the REST and UI submission paths
	// both go through Check).
	var c Checker
	wf := &model.Workflow{Steps: []model.Step{{ID: "s"}}}
	apiErr, _ := c.Check(context.Background(), wf, map[string]any{"cwl:requirements": []any{img}}, nil, false)
	if apiErr == nil || apiErr.Message != JobImageRequirementRefused {
		t.Fatalf("Check = %+v, want %q", apiErr, JobImageRequirementRefused)
	}
}
