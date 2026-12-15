package tokencheck

import (
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/me/gowe/internal/parser"
	"github.com/me/gowe/pkg/model"
)

// A stored workflow whose image reference the current rules refuse is
// refused at submission with that reason (400), not checked with default
// worker groups.
func TestCheck_InvalidContainerImage(t *testing.T) {
	raw := func(image string) string {
		return `cwlVersion: v1.2
class: Workflow
inputs: []
outputs: []
steps:
  s:
    run:
      class: CommandLineTool
      baseCommand: [echo]
      inputs: []
      outputs: []
      requirements:
        DockerRequirement:
          dockerPull: "` + image + `"
    in: []
    out: []
`
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	c := &Checker{Parser: parser.New(logger), Logger: logger}

	apiErr, _ := c.Check(t.Context(), &model.Workflow{RawCWL: raw("alpine -v")}, map[string]any{}, nil, true)
	if apiErr == nil || apiErr.Code != model.ErrValidation || !strings.Contains(apiErr.Message, "invalid container image") {
		t.Fatalf("Check = %+v, want a validation error naming the image", apiErr)
	}
	if apiErr, _ := c.Check(t.Context(), &model.Workflow{RawCWL: raw("alpine:3")}, map[string]any{}, nil, true); apiErr != nil {
		t.Fatalf("Check = %+v, want none for a valid image", apiErr)
	}
}
