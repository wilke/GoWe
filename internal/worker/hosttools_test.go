package worker

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/me/gowe/pkg/model"
)

func hostTool() map[string]any {
	return map[string]any{
		"class": "CommandLineTool", "cwlVersion": "v1.2",
		"baseCommand": []any{"sh", "-c", "echo x > ran.txt"},
		"inputs":      map[string]any{},
		"outputs":     map[string]any{},
	}
}

func withDockerRequirement(dr map[string]any) map[string]any {
	t := hostTool()
	t["requirements"] = map[string]any{"DockerRequirement": dr}
	return t
}

func TestHostToolRefusal(t *testing.T) {
	hinted := hostTool()
	hinted["hints"] = map[string]any{"DockerRequirement": map[string]any{"dockerPull": "alpine:3"}}
	tests := []struct {
		name             string
		task             *model.Task
		allow            bool
		containerRuntime string
		runtime          Runtime
		wantRefused      bool
	}{
		{"tool without container", &model.Task{Tool: hostTool()}, false, "apptainer", NewApptainerRuntime(), true},
		{"tool without container, allowed", &model.Task{Tool: hostTool()}, true, "apptainer", NewApptainerRuntime(), false},
		{"DockerRequirement", &model.Task{Tool: dockerTool("img.sif")}, false, "apptainer", NewApptainerRuntime(), false},
		{"DockerRequirement hint", &model.Task{Tool: hinted}, false, "docker", NewDockerRuntime(), false},
		{"docker_image hint only: still on the host", &model.Task{Tool: hostTool(),
			RuntimeHints: &model.RuntimeHints{DockerImage: "alpine:3"}}, false, "apptainer", NewApptainerRuntime(), true},
		{"DockerRequirement without a container runtime", &model.Task{Tool: dockerTool("img.sif")}, false, "", NewBareRuntime(), true},
		{"legacy task in a container", &model.Task{Inputs: map[string]any{"_docker_image": "alpine:3"}}, false, "apptainer", NewApptainerRuntime(), false},
		{"legacy task on the host", &model.Task{Inputs: map[string]any{"_base_command": []any{"true"}}}, false, "", NewBareRuntime(), true},
		// The server's checkout rule (model.Task.RunsInContainer).
		{"DockerRequirement with dockerImageId only", &model.Task{Tool: withDockerRequirement(map[string]any{"dockerImageId": "x"})}, false, "apptainer", NewApptainerRuntime(), false},
		{"_docker_image input on a tool: still on the host", &model.Task{Tool: hostTool(),
			Inputs: map[string]any{"_docker_image": "alpine:3"}}, false, "apptainer", NewApptainerRuntime(), true},
		{"legacy task without an image on a container runtime", &model.Task{Inputs: map[string]any{"_base_command": []any{"true"}}}, false, "apptainer", NewApptainerRuntime(), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newCWLTestWorker(t, "", io.Discard)
			w.allowHostTools = tt.allow
			w.containerRuntime = tt.containerRuntime
			w.runtime = tt.runtime
			err := w.hostToolRefusal(tt.task)
			if (err != nil) != tt.wantRefused {
				t.Fatalf("hostToolRefusal = %v, want refused %v", err, tt.wantRefused)
			}
			if err != nil && !strings.Contains(err.Error(), "--allow-host-tools") {
				t.Errorf("refusal %q does not name --allow-host-tools", err)
			}
		})
	}
}

// A worker without --allow-host-tools fails a tool without a container
// before anything is staged or run (no task dir).
func TestRunTask_HostToolRefusedBeforeExecution(t *testing.T) {
	w := newCWLTestWorker(t, "", io.Discard)
	w.allowHostTools = false
	task := &model.Task{ID: "task_host", Job: map[string]any{}, Tool: hostTool()}

	res := runCWLTask(t, w, task)
	if res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, "--allow-host-tools") {
		t.Fatalf("result = %s %q, want FAILED naming --allow-host-tools", res.State, res.Stderr)
	}
	if _, err := os.Stat(filepath.Join(w.workDir, task.ID)); !os.IsNotExist(err) {
		t.Errorf("task dir exists (err = %v): the task got past the refusal", err)
	}
}

func TestRegister_SendsHostTools(t *testing.T) {
	for _, allow := range []bool{false, true} {
		fs := newFakeServer(t, regRespOld)
		c := NewClient(fs.srv.URL, nil)
		if _, err := c.Register(t.Context(), "n", "h", "g", "apptainer", RegisterOptions{HostTools: allow}); err != nil {
			t.Fatal(err)
		}
		got, present := fs.registration()["host_tools"]
		if !present || got != allow {
			t.Errorf("host_tools = %v (present %v), want %v", got, present, allow)
		}
	}
}
