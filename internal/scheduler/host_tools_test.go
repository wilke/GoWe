package scheduler

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

func hostToolsCaps(workers ...*model.Worker) *WorkerCapabilities {
	caps := &WorkerCapabilities{Groups: map[string]int{}, Datasets: map[string]int{}}
	for _, w := range workers {
		caps.OnlineCount++
		caps.Workers = append(caps.Workers, w)
		g := w.Group
		if g == "" {
			g = "default"
		}
		caps.Groups[g]++
	}
	return caps
}

func hostToolsW(group string, hostTools *bool) *model.Worker {
	return &model.Worker{Group: group, State: model.WorkerStateOnline, Runtime: model.RuntimeApptainer, HostTools: hostTools}
}

func boolPtr(v bool) *bool { return &v }

// A task that runs without a container matches only a worker that runs
// host tools (host_tools true, or not reported by an older worker); the
// reason names --allow-host-tools.
func TestCanMatchTask_HostTools(t *testing.T) {
	tests := []struct {
		name     string
		caps     *WorkerCapabilities
		hints    *model.RuntimeHints
		hostTool bool
		want     bool
	}{
		{"container task, no host tools", hostToolsCaps(hostToolsW("", boolPtr(false))), nil, false, true},
		{"host task, no host tools", hostToolsCaps(hostToolsW("", boolPtr(false))), nil, true, false},
		{"host task, host tools", hostToolsCaps(hostToolsW("", boolPtr(false)), hostToolsW("", boolPtr(true))), nil, true, true},
		{"host task, older worker", hostToolsCaps(hostToolsW("", nil)), nil, true, true},
		{"host task, host tools only in another group", hostToolsCaps(hostToolsW("g", boolPtr(false)), hostToolsW("other", boolPtr(true))),
			&model.RuntimeHints{WorkerGroup: "g"}, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ok, reason := canMatchTask(tt.caps, tt.hints, tt.hostTool)
			if ok != tt.want {
				t.Fatalf("canMatchTask = %v (%s), want %v", ok, reason, tt.want)
			}
			if !ok && !strings.Contains(reason, "--allow-host-tools") {
				t.Errorf("reason %q does not name --allow-host-tools", reason)
			}
		})
	}
}

func TestRequirementKeyForTask_HostTool(t *testing.T) {
	boxed := &model.Task{Tool: map[string]any{"class": "CommandLineTool",
		"requirements": map[string]any{"DockerRequirement": map[string]any{"dockerPull": "alpine:3"}}}}
	bare := &model.Task{Tool: map[string]any{"class": "CommandLineTool"},
		RuntimeHints: &model.RuntimeHints{DockerImage: "alpine:3"}}
	if requirementKeyForTask(boxed).HostTool {
		t.Error("a tool with a DockerRequirement needs no host tools")
	}
	if !requirementKeyForTask(bare).HostTool {
		t.Error("a tool with only a docker_image hint runs on the host")
	}
	if requirementKeyForTask(&model.Task{Tool: subWorkflowMarker("sub")}).HostTool {
		t.Error("a sub-workflow proxy needs no host tools")
	}
}

// A QUEUED task without a container, with only workers online that run no
// tool on their host, is handled as stuck: with the fail action it fails
// with a message naming --allow-host-tools.
func TestDetectStuckTasks_HostTools(t *testing.T) {
	sched, st := testSetup(t)
	ctx := context.Background()
	sched.config.StuckTaskThreshold = 2
	sched.config.StuckTaskAction = "fail"
	now := time.Now().UTC()
	if err := st.CreateWorker(ctx, &model.Worker{ID: "w1", Name: "w1", Group: "default", State: model.WorkerStateOnline,
		Runtime: model.RuntimeApptainer, Labels: map[string]string{}, LastSeen: now, RegisteredAt: now,
		HostTools: boolPtr(false)}); err != nil {
		t.Fatal(err)
	}
	task := &model.Task{
		ID: "task_host", SubmissionID: "sub_test", StepID: "s", State: model.TaskStateQueued,
		ExecutorType: model.ExecutorTypeWorker,
		Tool:         map[string]any{"class": "CommandLineTool", "baseCommand": "true"},
		RuntimeHints: &model.RuntimeHints{},
		Inputs:       map[string]any{}, Outputs: map[string]any{}, MaxRetries: 3, CreatedAt: now,
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := sched.detectStuckTasks(ctx, map[string]bool{}); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := st.GetTask(ctx, "task_host")
	if got.State != model.TaskStateFailed {
		t.Fatalf("state = %s, want FAILED", got.State)
	}
	if !strings.Contains(got.Stderr, "--allow-host-tools") {
		t.Errorf("stderr does not name --allow-host-tools:\n%s", got.Stderr)
	}
}

// A workflow without a CWL document (legacy tasks): the preflight's template
// task has no inputs yet, so it cannot tell whether the task names an image.
// The host-tools rule is left to the checkout: the step dispatches.
func TestDispatchStep_LegacyTask_NoHostToolsPreflight(t *testing.T) {
	sched := preflightScheduler(t)
	ctx := context.Background()
	now := time.Now().UTC()
	w := &model.Worker{ID: "c-1", Name: "c-1", Group: "default", State: model.WorkerStateOnline,
		Runtime: model.RuntimeApptainer, HostTools: boolPtr(false), Labels: map[string]string{},
		LastSeen: now, RegisteredAt: now}
	if err := sched.store.CreateWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
	wf := &model.Workflow{
		ID: "wf_legacy_ht", Name: "legacy-ht", CWLVersion: "v1.2",
		Steps: []model.Step{{
			ID: "s", ToolRef: "t",
			ToolInline: &model.Tool{ID: "t", Class: "CommandLineTool", BaseCommand: []string{"true"},
				Inputs: []model.ToolInput{}, Outputs: []model.ToolOutput{}},
			Hints:     &model.StepHints{DockerImage: "alpine:3"},
			DependsOn: []string{}, In: []model.StepInput{}, Out: []string{},
		}},
		Inputs: []model.WorkflowInput{}, Outputs: []model.WorkflowOutput{},
		CreatedAt: now, UpdatedAt: now,
	}
	if err := sched.store.CreateWorkflow(ctx, wf); err != nil {
		t.Fatal(err)
	}
	sub := &model.Submission{ID: "sub_legacy_ht", WorkflowID: wf.ID, WorkflowName: wf.Name,
		State: model.SubmissionStatePending, Inputs: map[string]any{}, Outputs: map[string]any{},
		Labels: map[string]string{}, CreatedAt: now}
	if err := sched.store.CreateSubmission(ctx, sub); err != nil {
		t.Fatal(err)
	}
	si := &model.StepInstance{ID: "si_legacy_ht", SubmissionID: sub.ID, StepID: "s",
		State: model.StepStateWaiting, Outputs: map[string]any{}, CreatedAt: now}
	if err := sched.store.CreateStepInstance(ctx, si); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := sched.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	got := getStepInstancesByStep(t, sched.store, sub.ID)["s"]
	if got.State != model.StepStateDispatched {
		t.Fatalf("s = %s %q, want DISPATCHED", got.State, got.Error)
	}
	tasks := hintsByStep(t, sched, sub.ID)["s"]
	if len(tasks) != 1 || !tasks[0].RunsInContainer() {
		t.Fatalf("tasks = %+v, want one task naming an image", tasks)
	}
}
