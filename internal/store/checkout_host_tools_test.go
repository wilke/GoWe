package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

// hostToolsTask is a plain QUEUED worker task with a tool; image "" runs
// without a container, else the tool declares a DockerRequirement pulling
// image (and the hint carries it, as the scheduler sets it).
func hostToolsTask(id, image string, age time.Duration) *model.Task {
	tk := capTask(id, 0, 0, age)
	tk.Tool = map[string]any{"class": "CommandLineTool", "baseCommand": "true"}
	if image != "" {
		tk.Tool["requirements"] = map[string]any{"DockerRequirement": map[string]any{"dockerPull": image}}
	}
	tk.RuntimeHints.DockerImage = image
	return tk
}

func hostToolsWorker(hostTools *bool) *model.Worker {
	w := sampleWorker()
	w.Runtime = model.RuntimeApptainer
	w.HostTools = hostTools
	return w
}

func TestCheckoutTask_HostTools(t *testing.T) {
	tests := []struct {
		name      string
		hostTools *bool
		image     string
		want      bool
	}{
		{"container task, no host tools", boolP(false), "alpine:3", true},
		{"host task, no host tools", boolP(false), "", false},
		{"host task, host tools", boolP(true), "", true},
		{"host task, not reported (older worker)", nil, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			ctx := context.Background()
			if err := st.CreateWorker(ctx, hostToolsWorker(tt.hostTools)); err != nil {
				t.Fatal(err)
			}
			if err := st.CreateTask(ctx, hostToolsTask("t1", tt.image, time.Minute)); err != nil {
				t.Fatal(err)
			}
			got, err := st.CheckoutTask(ctx, "wrk_test-1", "", model.RuntimeApptainer)
			if err != nil {
				t.Fatal(err)
			}
			if (got != nil) != tt.want {
				t.Errorf("checked out = %v, want %v", got != nil, tt.want)
			}
		})
	}
}

// The rule is model.Task.RunsInContainer, as the worker applies it: a
// gowe:Execution.docker_image hint alone does not put a tool in a container,
// a DockerRequirement does whatever image fields it has (requirements or
// hints).
func TestCheckoutTask_HostToolsContainerRule(t *testing.T) {
	tests := []struct {
		name string
		edit func(tk *model.Task)
		want bool
	}{
		{"docker_image hint only", func(tk *model.Task) { tk.RuntimeHints.DockerImage = "alpine:3" }, false},
		{"_docker_image input on a tool", func(tk *model.Task) { tk.Inputs = map[string]any{"_docker_image": "alpine:3"} }, false},
		{"DockerRequirement with dockerImageId only", func(tk *model.Task) {
			tk.Tool["requirements"] = map[string]any{"DockerRequirement": map[string]any{"dockerImageId": "x"}}
		}, true},
		{"DockerRequirement hint with dockerLoad only", func(tk *model.Task) {
			tk.Tool["hints"] = map[string]any{"DockerRequirement": map[string]any{"dockerLoad": "x.tar"}}
		}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			ctx := context.Background()
			if err := st.CreateWorker(ctx, hostToolsWorker(boolP(false))); err != nil {
				t.Fatal(err)
			}
			tk := hostToolsTask("t1", "", time.Minute)
			tt.edit(tk)
			if tk.RunsInContainer() != tt.want {
				t.Fatalf("model.Task.RunsInContainer = %v, want %v", !tt.want, tt.want)
			}
			if err := st.CreateTask(ctx, tk); err != nil {
				t.Fatal(err)
			}
			got, err := st.CheckoutTask(ctx, "wrk_test-1", "", model.RuntimeApptainer)
			if err != nil {
				t.Fatal(err)
			}
			if (got != nil) != tt.want {
				t.Errorf("checked out = %v, want %v", got != nil, tt.want)
			}
		})
	}
}

// A legacy task's image in its inputs counts as a container.
func TestCheckoutTask_HostToolsLegacyImage(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.CreateWorker(ctx, hostToolsWorker(boolP(false))); err != nil {
		t.Fatal(err)
	}
	tk := hostToolsTask("t1", "", time.Minute)
	tk.Tool = nil
	tk.Inputs = map[string]any{"_docker_image": "alpine:3"}
	if err := st.CreateTask(ctx, tk); err != nil {
		t.Fatal(err)
	}
	got, err := st.CheckoutTask(ctx, "wrk_test-1", "", model.RuntimeApptainer)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil {
		t.Fatal("legacy task with an image not checked out")
	}
}

// Tasks without a container at the head of the queue do not hide a
// container task behind them from a worker without host tools.
func TestCheckoutTask_HostToolsHeadDoesNotStarve(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.CreateWorker(ctx, hostToolsWorker(boolP(false))); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("host_%02d", i)
		if err := st.CreateTask(ctx, hostToolsTask(id, "", time.Hour+time.Duration(12-i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.CreateTask(ctx, hostToolsTask("boxed", "alpine:3", time.Minute)); err != nil {
		t.Fatal(err)
	}
	got, err := st.CheckoutTask(ctx, "wrk_test-1", "", model.RuntimeApptainer)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.ID != "boxed" {
		t.Fatalf("checked out %+v, want the container task behind the host tasks", got)
	}
}

func TestWorkerHostTools_RoundTrip(t *testing.T) {
	for _, v := range []*bool{nil, boolP(false), boolP(true)} {
		st := testStore(t)
		ctx := context.Background()
		if err := st.CreateWorker(ctx, hostToolsWorker(v)); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetWorker(ctx, "wrk_test-1")
		if err != nil {
			t.Fatal(err)
		}
		if (got.HostTools == nil) != (v == nil) || (v != nil && *got.HostTools != *v) {
			t.Errorf("HostTools = %v, want %v", got.HostTools, v)
		}
	}
}

// An _docker_image input that is not a string counts as an image, as in the
// candidate query: such tasks at the head of the queue do not hide a
// container task behind them, and are handed out (the worker refuses them).
func TestCheckoutTask_HostToolsNonStringImageInput(t *testing.T) {
	values := map[string]any{
		"number": 5,
		"bool":   true,
		"object": map[string]any{"a": "b"},
		"list":   []any{"x"},
	}
	for name, v := range values {
		t.Run(name, func(t *testing.T) {
			st := testStore(t)
			ctx := context.Background()
			if err := st.CreateWorker(ctx, hostToolsWorker(boolP(false))); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 12; i++ {
				tk := hostToolsTask(fmt.Sprintf("odd_%02d", i), "", time.Hour+time.Duration(12-i)*time.Minute)
				tk.Tool = nil // legacy
				tk.Inputs = map[string]any{"_docker_image": v}
				if err := st.CreateTask(ctx, tk); err != nil {
					t.Fatal(err)
				}
			}
			if err := st.CreateTask(ctx, hostToolsTask("boxed", "alpine:3", time.Minute)); err != nil {
				t.Fatal(err)
			}
			got, err := st.CheckoutTask(ctx, "wrk_test-1", "", model.RuntimeApptainer)
			if err != nil {
				t.Fatal(err)
			}
			if got == nil {
				t.Fatal("nothing checked out")
			}
		})
	}
}
