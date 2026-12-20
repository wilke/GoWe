package scheduler

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

const (
	shockImgNode = "0f6c8c1e-2d0a-4f3b-9c55-1a2b3c4d5e6f"
	shockImgRef  = "shock://Shock.Example.org/node/" + shockImgNode
	shockImgHost = "shock.example.org"
	shockImgSHA  = "4c3f1d5e6a7b8c9d0e1f2a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f"
)

// shockImageCWL is a one-step workflow (step s) whose tool runs a Shock
// image; extra is inserted under the tool's hints (after gowe:Image).
func shockImageCWL(extra string) string {
	return `cwlVersion: v1.2
$namespaces:
  gowe: https://github.com/wilke/GoWe#
$graph:
  - id: tool
    class: CommandLineTool
    baseCommand: ["true"]
    requirements:
      DockerRequirement:
        dockerPull: "` + shockImgRef + `"
    hints:
      gowe:Image:
        sha256: ` + shockImgSHA + `
        size_bytes: 5094096896
` + extra + `    inputs: []
    outputs: []
  - id: main
    class: Workflow
    inputs: []
    outputs: []
    steps:
      s:
        run: "#tool"
        in: []
        out: []
`
}

// A step whose tool runs a Shock image gets a QUEUED worker task carrying
// the image (host normalised), whatever the default executor and with no
// worker online: it waits for a worker that can fetch it.
func TestShockImageStep_WorkerTaskWithImage(t *testing.T) {
	for _, def := range []string{"", "local", "worker"} {
		t.Run("default executor "+def, func(t *testing.T) {
			ctx := context.Background()
			sched, st := newServiceSched(t)
			sched.config.DefaultExecutor = def
			sched.config.PreflightDeferralTicks = 1
			subID := registerGraphWorkflowInputsAs(t, st, shockImageCWL(""), map[string]any{}, nil, "alice")
			for i := 0; i < 3; i++ {
				if err := sched.Tick(ctx); err != nil {
					t.Fatal(err)
				}
			}
			si := getStepInstancesByStep(t, st, subID)["s"]
			if si.State != model.StepStateDispatched {
				t.Fatalf("step = %s %q, want DISPATCHED", si.State, si.Error)
			}
			task := onlyTask(t, sched, subID)
			if task.ExecutorType != model.ExecutorTypeWorker || task.State != model.TaskStateQueued {
				t.Fatalf("task = %s %s, want a QUEUED worker task", task.ExecutorType, task.State)
			}
			want := model.ImageSpec{Host: shockImgHost, NodeID: shockImgNode, SHA256: shockImgSHA, SizeBytes: 5094096896}
			if task.RuntimeHints == nil || task.RuntimeHints.Image == nil || *task.RuntimeHints.Image != want {
				t.Fatalf("image = %+v, want %+v", task.RuntimeHints, want)
			}
		})
	}
}

// The image is read from the final merged tool: job cwl:requirements that
// replace the Shock DockerRequirement leave gowe:Image without its image,
// and the step fails before a task exists.
func TestShockImageStep_MergedToolChecked(t *testing.T) {
	sched, st := newServiceSched(t)
	inputs := map[string]any{"cwl:requirements": []any{
		map[string]any{"class": "DockerRequirement", "dockerPull": "alpine:3"},
	}}
	subID := registerGraphWorkflowInputsAs(t, st, shockImageCWL(""), inputs, nil, "alice")
	final := runToTerminal(t, sched, st, subID, 5)
	if final.State != model.SubmissionStateFailed {
		t.Fatalf("submission = %s, want FAILED", final.State)
	}
	si := getStepInstancesByStep(t, st, subID)["s"]
	if si.State != model.StepStateFailed || !strings.Contains(si.Error, "gowe:Image is declared") {
		t.Errorf("step = %s %q, want FAILED naming gowe:Image", si.State, si.Error)
	}
	if tasks := hintsByStep(t, sched, subID)["s"]; len(tasks) != 0 {
		t.Errorf("tasks = %+v, want none", tasks)
	}
}

// A forced executor other than worker, or an executor hint other than
// worker / container, fails the step: no task.
func TestShockImageStep_NonWorkerExecutorFails(t *testing.T) {
	tests := []struct {
		name, force, extra, wantErr string
	}{
		{"forced local", "local", "", `the server forces executor "local"`},
		{"hint local", "", "      gowe:Execution:\n        executor: local\n", `gowe:Execution.executor is "local"`},
		{"hint bvbrc", "", "      gowe:Execution:\n        executor: bvbrc\n", `gowe:Execution.executor is "bvbrc"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sched, st := newServiceSched(t)
			sched.config.ForceExecutor = tt.force
			subID := registerGraphWorkflowInputsAs(t, st, shockImageCWL(tt.extra), map[string]any{}, nil, "alice")
			final := runToTerminal(t, sched, st, subID, 5)
			if final.State != model.SubmissionStateFailed {
				t.Fatalf("submission = %s, want FAILED", final.State)
			}
			si := getStepInstancesByStep(t, st, subID)["s"]
			if si.State != model.StepStateFailed || !strings.Contains(si.Error, tt.wantErr) {
				t.Errorf("step = %s %q, want FAILED containing %q", si.State, si.Error, tt.wantErr)
			}
			if tasks := hintsByStep(t, sched, subID)["s"]; len(tasks) != 0 {
				t.Errorf("tasks = %+v, want none", tasks)
			}
		})
	}
}

// A tool that requests the user's token never runs a Shock image (no
// blessing support): the registration refuses it, and a merged tool that
// gets there through job cwl:requirements fails before dispatch.
func TestShockImageStep_TokenInjectionDenied(t *testing.T) {
	const tokenTool = `cwlVersion: v1.2
$namespaces:
  gowe: https://github.com/wilke/GoWe#
$graph:
  - id: tool
    class: CommandLineTool
    baseCommand: ["true"]
    requirements:
      DockerRequirement:
        dockerPull: alpine:3
    hints:
      gowe:Execution:
        inject_bvbrc_token: true
    inputs: []
    outputs: []
  - id: main
    class: Workflow
    inputs: []
    outputs: []
    steps:
      s:
        run: "#tool"
        in: []
        out: []
`
	sched, st := newServiceSched(t)
	inputs := map[string]any{"cwl:requirements": []any{
		map[string]any{"class": "DockerRequirement", "dockerPull": shockImgRef},
		map[string]any{"class": "gowe:Image", "sha256": shockImgSHA},
	}}
	subID := registerGraphWorkflowInputsAs(t, st, tokenTool, inputs, nil, "alice")
	final := runToTerminal(t, sched, st, subID, 5)
	if final.State != model.SubmissionStateFailed {
		t.Fatalf("submission = %s, want FAILED", final.State)
	}
	si := getStepInstancesByStep(t, st, subID)["s"]
	if si.State != model.StepStateFailed || !strings.Contains(si.Error, "image is a Shock node") {
		t.Errorf("step = %s %q, want FAILED naming the Shock image", si.State, si.Error)
	}
}

// cloneRuntimeHints copies the image: a task never shares the template's.
func TestCloneRuntimeHints_Image(t *testing.T) {
	h := &model.RuntimeHints{Image: &model.ImageSpec{Host: "a", SHA256: "x"}}
	cp := cloneRuntimeHints(h)
	cp.Image.Host = "b"
	if h.Image.Host != "a" {
		t.Error("clone shares the image spec")
	}
}

func shockFetcher(group string, hosts ...string) *model.Worker {
	return &model.Worker{Group: group, State: model.WorkerStateOnline, Runtime: model.RuntimeApptainer,
		ArtifactFetch: boolPtr(true), ShockHosts: hosts}
}

// canMatchTask: a task with a Shock image matches only a worker that can
// fetch from its host (also with no other constraint: the fast path does
// not skip it); the reason names the host.
func TestCanMatchTask_ShockImage(t *testing.T) {
	img := &model.RuntimeHints{Image: &model.ImageSpec{Host: shockImgHost}}
	grouped := &model.RuntimeHints{WorkerGroup: "g", Image: &model.ImageSpec{Host: shockImgHost}}
	tests := []struct {
		name  string
		caps  *WorkerCapabilities
		hints *model.RuntimeHints
		want  bool
	}{
		{"fetching worker of the host", hostToolsCaps(shockFetcher("", shockImgHost)), img, true},
		{"older worker (not reported)", hostToolsCaps(hostToolsW("", nil)), img, false},
		{"fetching worker of another host", hostToolsCaps(shockFetcher("", "other.example.org")), img, false},
		{"hosts but no artifact_fetch", hostToolsCaps(&model.Worker{State: model.WorkerStateOnline, ArtifactFetch: boolPtr(false), ShockHosts: []string{shockImgHost}}), img, false},
		{"fetching worker only in another group", hostToolsCaps(shockFetcher("other", shockImgHost), hostToolsW("g", nil)), grouped, false},
		{"fetching worker in the group", hostToolsCaps(shockFetcher("g", shockImgHost)), grouped, true},
		{"no image, older worker", hostToolsCaps(hostToolsW("", nil)), &model.RuntimeHints{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ok, reason := canMatchTask(tt.caps, tt.hints, false)
			if ok != tt.want {
				t.Fatalf("canMatchTask = %v (%s), want %v", ok, reason, tt.want)
			}
			if !ok && !strings.Contains(reason, `can fetch a container image from Shock host "`+shockImgHost+`"`) {
				t.Errorf("reason %q does not name the image host", reason)
			}
		})
	}
}

// The stuck-detection key carries the image host and gives it back.
func TestRequirementKeyForTask_ShockImage(t *testing.T) {
	task := &model.Task{Tool: map[string]any{"class": "CommandLineTool"},
		RuntimeHints: &model.RuntimeHints{Image: &model.ImageSpec{Host: shockImgHost, SHA256: shockImgSHA}}}
	key := requirementKeyForTask(task)
	if key.ImageHost != shockImgHost {
		t.Fatalf("key.ImageHost = %q, want %q", key.ImageHost, shockImgHost)
	}
	if h := hintsFromRequirementKey(key); h.Image == nil || h.Image.Host != shockImgHost {
		t.Fatalf("hints from key = %+v, want the image host", h.Image)
	}
	if requirementKeyForTask(&model.Task{RuntimeHints: &model.RuntimeHints{}}).ImageHost != "" {
		t.Error("a task without an image has an image host in its key")
	}
}

// A QUEUED Shock image task with only workers online that cannot fetch from
// its host is reported as stuck by the configured action, naming the host.
func TestDetectStuckTasks_ShockImage(t *testing.T) {
	sched, st := testSetup(t)
	ctx := context.Background()
	sched.config.StuckTaskThreshold = 2
	sched.config.StuckTaskAction = "fail"
	now := time.Now().UTC()
	if err := st.CreateWorker(ctx, &model.Worker{ID: "w1", Name: "w1", Group: "default", State: model.WorkerStateOnline,
		Runtime: model.RuntimeApptainer, Labels: map[string]string{}, LastSeen: now, RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	task := &model.Task{
		ID: "task_img", SubmissionID: "sub_test", StepID: "s", State: model.TaskStateQueued,
		ExecutorType: model.ExecutorTypeWorker,
		Tool: map[string]any{"class": "CommandLineTool", "baseCommand": "true",
			"requirements": map[string]any{"DockerRequirement": map[string]any{"dockerPull": shockImgRef}}},
		RuntimeHints: &model.RuntimeHints{Image: &model.ImageSpec{Host: shockImgHost, NodeID: shockImgNode, SHA256: shockImgSHA}},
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
	got, _ := st.GetTask(ctx, "task_img")
	if got.State != model.TaskStateFailed {
		t.Fatalf("state = %s, want FAILED", got.State)
	}
	if !strings.Contains(got.Stderr, shockImgHost) {
		t.Errorf("stderr does not name the image host:\n%s", got.Stderr)
	}
}
