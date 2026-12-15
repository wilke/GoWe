package parser

import (
	"errors"
	"strings"
	"testing"
)

// TestToModel_ContainerImageChecked checks that registration refuses an
// image reference the container runtimes could read as something else, in
// DockerRequirement (requirements or hints) and gowe:Execution.docker_image,
// and keeps accepting ordinary references.
func TestToModel_ContainerImageChecked(t *testing.T) {
	doc := func(block string) string {
		return `cwlVersion: v1.2
$namespaces:
  gowe: https://github.com/wilke/GoWe#
class: CommandLineTool
baseCommand: [echo]
inputs: []
outputs: []
` + block
	}
	tests := []struct {
		name  string
		block string
		ok    bool
	}{
		{"registry reference", "requirements:\n  DockerRequirement:\n    dockerPull: docker.io/library/debian:stable-slim\n", true},
		{"digest reference", "requirements:\n  DockerRequirement:\n    dockerPull: \"ubuntu@sha256:0123abcd\"\n", true},
		{"relative sif", "hints:\n  DockerRequirement:\n    dockerPull: gpu/predict.sif\n", true},
		{"absolute sif", "requirements:\n  DockerRequirement:\n    dockerPull: /scout/containers/all.sif\n", true},
		{"leading dash", "requirements:\n  DockerRequirement:\n    dockerPull: \"--privileged\"\n", false},
		{"white space", "requirements:\n  DockerRequirement:\n    dockerPull: \"alpine -v\"\n", false},
		{"in hints", "hints:\n  DockerRequirement:\n    dockerPull: \"-v=/:/host\"\n", false},
		{"image id", "requirements:\n  DockerRequirement:\n    dockerPull: alpine\n    dockerImageId: \"--x\"\n", false},
		{"sif leaving image dir", "requirements:\n  DockerRequirement:\n    dockerPull: ../other/x.sif\n", false},
		{"execution docker_image", "hints:\n  gowe:Execution:\n    docker_image: \"-x\"\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := testParser()
			graph, err := p.ParseGraph([]byte(doc(tt.block)))
			if err != nil {
				t.Fatalf("ParseGraph: %v", err)
			}
			_, err = p.ToModel(graph, "w")
			if tt.ok {
				if err != nil {
					t.Fatalf("ToModel: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrInvalidContainerImage) || !strings.Contains(err.Error(), "container image") {
				t.Fatalf("err = %v, want ErrInvalidContainerImage", err)
			}
		})
	}
}
