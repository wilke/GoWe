package scheduler

import (
	"testing"

	"github.com/me/gowe/pkg/model"
)

// A service task with gpu_memory carries gpu_placement spread; pack (the
// default) is left empty, and a task without gpu_memory or a service never
// carries it (#450).
func TestServiceTask_CarriesGPUPlacement(t *testing.T) {
	spec := func() *model.ServiceSpec {
		s := &model.ServiceSpec{PortInput: "port"}
		s.ApplyDefaults()
		return s
	}
	tests := []struct {
		name  string
		hints *model.StepHints
		tmp   *model.RuntimeHints
		sub   *model.Submission
		want  string
	}{
		{"spread", &model.StepHints{WorkerGroup: "gpu", GPUs: 1, GPUMemoryMB: 24576, GPUPlacement: model.GPUPlacementSpread, Service: spec()},
			nil, &model.Submission{ID: "sub_1"}, model.GPUPlacementSpread},
		{"pack is not stored", &model.StepHints{WorkerGroup: "gpu", GPUs: 1, GPUMemoryMB: 24576, GPUPlacement: model.GPUPlacementPack, Service: spec()},
			nil, &model.Submission{ID: "sub_1"}, ""},
		{"absent", &model.StepHints{WorkerGroup: "gpu", GPUs: 1, GPUMemoryMB: 24576, Service: spec()},
			nil, &model.Submission{ID: "sub_1"}, ""},
		{"spread without gpu_memory", &model.StepHints{WorkerGroup: "gpu", GPUs: 1, GPUPlacement: model.GPUPlacementSpread, Service: spec()},
			nil, &model.Submission{ID: "sub_1"}, ""},
		{"template without a service", &model.StepHints{WorkerGroup: "gpu", GPUs: 1},
			&model.RuntimeHints{GPUs: 1, GPUMemoryMB: 24576, GPUPlacement: model.GPUPlacementSpread}, &model.Submission{ID: "sub_1"}, ""},
		{"child submission", &model.StepHints{WorkerGroup: "gpu", GPUs: 1, GPUMemoryMB: 24576, GPUPlacement: model.GPUPlacementSpread, Service: spec()},
			nil, &model.Submission{ID: "sub_1", ParentTaskID: "task_parent"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sched, _ := testSetup(t)
			si := &model.StepInstance{ID: "si_1", SubmissionID: tt.sub.ID, StepID: "s"}
			step := &model.Step{ID: "s", Hints: tt.hints}
			task := sched.createTaskFromStep(si, &model.Task{RuntimeHints: tt.tmp}, step, tt.sub, model.ExecutorTypeWorker, -1)
			got := ""
			if task.RuntimeHints != nil {
				got = task.RuntimeHints.GPUPlacement
			}
			if got != tt.want {
				t.Fatalf("task GPUPlacement = %q, want %q (hints %+v)", got, tt.want, task.RuntimeHints)
			}
			if tt.tmp != nil && tt.tmp.GPUPlacement != model.GPUPlacementSpread {
				t.Error("the template's hints were mutated")
			}
			if c := cloneRuntimeHints(&model.RuntimeHints{GPUPlacement: model.GPUPlacementSpread}); c.GPUPlacement != model.GPUPlacementSpread {
				t.Errorf("cloneRuntimeHints dropped GPUPlacement")
			}
		})
	}
}
