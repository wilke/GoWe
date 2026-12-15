package model

import "testing"

func TestTask_RunsInContainer(t *testing.T) {
	tool := func(section string, dr map[string]any) map[string]any {
		m := map[string]any{"class": "CommandLineTool", "baseCommand": "true"}
		if section != "" {
			m[section] = map[string]any{"DockerRequirement": dr}
		}
		return m
	}
	tests := []struct {
		name string
		task *Task
		want bool
	}{
		{"DockerRequirement with dockerPull", &Task{Tool: tool("requirements", map[string]any{"dockerPull": "alpine:3"})}, true},
		{"DockerRequirement hint", &Task{Tool: tool("hints", map[string]any{"dockerPull": "alpine:3"})}, true},
		{"DockerRequirement with dockerImageId only", &Task{Tool: tool("requirements", map[string]any{"dockerImageId": "x"})}, true},
		{"DockerRequirement with dockerLoad only", &Task{Tool: tool("hints", map[string]any{"dockerLoad": "x.tar"})}, true},
		{"tool without DockerRequirement", &Task{Tool: tool("", nil)}, false},
		{"tool with docker_image hint only", &Task{Tool: tool("", nil), RuntimeHints: &RuntimeHints{DockerImage: "alpine:3"}}, false},
		{"tool with _docker_image input only", &Task{Tool: tool("", nil), Inputs: map[string]any{"_docker_image": "alpine:3"}}, false},
		{"legacy with image", &Task{Inputs: map[string]any{"_docker_image": "alpine:3"}}, true},
		{"legacy with a non-string image", &Task{Inputs: map[string]any{"_docker_image": 5}}, true},
		{"legacy with empty image", &Task{Inputs: map[string]any{"_docker_image": ""}}, false},
		{"legacy with null image", &Task{Inputs: map[string]any{"_docker_image": nil}}, false},
		{"legacy with docker_image hint only", &Task{RuntimeHints: &RuntimeHints{DockerImage: "alpine:3"}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.task.RunsInContainer(); got != tt.want {
				t.Errorf("RunsInContainer = %v, want %v", got, tt.want)
			}
		})
	}
}
