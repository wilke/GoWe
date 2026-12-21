package scheduler

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/internal/executor"
	"github.com/me/gowe/pkg/model"
)

// labelsCWL is memExprCWL whose tool requires the worker label role=loader.
var labelsCWL = strings.Replace(memExprCWL, `    requirements:
      InlineJavascriptRequirement: {}`, `    hints:
      "gowe:Execution":
        labels: [role=loader]
    requirements:
      InlineJavascriptRequirement: {}`, 1)

// labelsScatterCWL is memExprScatterCWL whose tool requires role=loader.
var labelsScatterCWL = strings.Replace(memExprScatterCWL, `    requirements:
      InlineJavascriptRequirement: {}`, `    hints:
      "gowe:Execution":
        labels: [role=loader]
    requirements:
      InlineJavascriptRequirement: {}`, 1)

func mkLabelWorker(t *testing.T, sched *Loop, id, group string, mem int64, runtime model.ContainerRuntime, route, exclusive []string) {
	t.Helper()
	now := time.Now().UTC()
	w := &model.Worker{ID: id, Name: id, Group: group, State: model.WorkerStateOnline, Runtime: runtime,
		Labels: map[string]string{}, LastSeen: now, RegisteredAt: now, MaxCPUs: ip(16), MaxMemMB: i64(mem),
		RouteLabels: route, ExclusiveLabels: exclusive}
	if err := sched.store.CreateWorker(context.Background(), w); err != nil {
		t.Fatal(err)
	}
}

// A step that requires labels is pinned to the worker executor and skips the
// dispatch preflight: with no worker online at all (and whatever the default
// executor) its task waits QUEUED, it never falls back to local.
func TestDispatchStep_Labels_PinnedToWorkerNoPreflight(t *testing.T) {
	for _, defaultExec := range []string{"", "worker", "local"} {
		t.Run("default executor "+defaultExec, func(t *testing.T) {
			sched := preflightScheduler(t)
			sched.config.DefaultExecutor = defaultExec
			subID := registerGraphWorkflow(t, sched.store, labelsCWL, map[string]any{"ram_mb": 64000}, nil, "")
			for i := 0; i < 3; i++ {
				if err := sched.Tick(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			si := getStepInstancesByStep(t, sched.store, subID)["big"]
			if si.State != model.StepStateDispatched {
				t.Fatalf("big = %s %q, want DISPATCHED", si.State, si.Error)
			}
			tasks := hintsByStep(t, sched, subID)["big"]
			if len(tasks) != 1 || tasks[0].State != model.TaskStateQueued || tasks[0].ExecutorType != model.ExecutorTypeWorker {
				t.Fatalf("tasks = %+v, want one QUEUED worker task", tasks)
			}
			if got := tasks[0].RuntimeHints.Labels; got != "role=loader" {
				t.Errorf("labels = %q, want role=loader", got)
			}
		})
	}
}

// The preflight is skipped for a labelled step: a capacity gap in its group
// does not fail it (scatter and non-scatter), where an unlabelled one fails.
func TestDispatchStep_Labels_SkipCapacityPreflight(t *testing.T) {
	tests := []struct {
		name   string
		cwl    string
		inputs map[string]any
		step   string
		want   int
	}{
		{"single", labelsCWL, map[string]any{"ram_mb": 64000}, "big", 1},
		{"scatter", labelsScatterCWL, map[string]any{"rams": []any{1000, 64000}}, "fan", 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sched := preflightScheduler(t)
			preflightFleet(t, sched, true)
			subID := registerGraphWorkflow(t, sched.store, tt.cwl, tt.inputs, map[string]string{"worker_group": "esviritu"}, "")
			for i := 0; i < 3; i++ {
				if err := sched.Tick(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			si := getStepInstancesByStep(t, sched.store, subID)[tt.step]
			if si.State == model.StepStateFailed {
				t.Fatalf("%s FAILED: %s", tt.step, si.Error)
			}
			if tasks := hintsByStep(t, sched, subID)[tt.step]; len(tasks) != tt.want {
				t.Fatalf("tasks = %d, want %d", len(tasks), tt.want)
			}
		})
	}
}

func TestDispatchStep_Labels_ForcedExecutorFails(t *testing.T) {
	sched := preflightScheduler(t)
	sched.config.ForceExecutor = "local"
	subID := registerGraphWorkflow(t, sched.store, labelsCWL, map[string]any{"ram_mb": 1}, nil, "")
	got := runToTerminal(t, sched, sched.store, subID, 5)
	if got.State != model.SubmissionStateFailed {
		t.Fatalf("submission = %s, want FAILED", got.State)
	}
	si := getStepInstancesByStep(t, sched.store, subID)["big"]
	if !strings.Contains(si.Error, "requires worker labels runs only on the worker executor") {
		t.Errorf("error = %q", si.Error)
	}
	if tasks := hintsByStep(t, sched, subID)["big"]; len(tasks) != 0 {
		t.Errorf("tasks = %d, want none", len(tasks))
	}
}

func TestLabelsExecutorRefusal(t *testing.T) {
	tests := []struct {
		name  string
		force string
		hint  model.ExecutorType
		ok    bool
	}{
		{"none", "", "", true},
		{"force worker", "worker", "", true},
		{"force local", "local", "", false},
		{"hint worker", "", model.ExecutorTypeWorker, true},
		{"hint container", "", model.ExecutorTypeContainer, true},
		{"hint local", "", model.ExecutorTypeLocal, false},
		{"hint bvbrc", "", model.ExecutorTypeBVBRC, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := labelsExecutorRefusal(tt.force, &model.StepHints{ExecutorType: tt.hint, Labels: "role=a"})
			if (got == "") != tt.ok {
				t.Errorf("labelsExecutorRefusal = %q, want ok=%v", got, tt.ok)
			}
		})
	}
}

// R2: a workflow registered by a server that did not know labels has step
// hints without them; dispatch fails the step and asks for a re-registration.
func TestDispatchStep_Labels_StaleRegistrationFails(t *testing.T) {
	tests := []struct {
		name   string
		stored string
		fail   bool
	}{
		{"hints without labels", "", true},
		{"hints with other labels", "role=other", true},
		{"hints match", "role=loader", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sched := preflightScheduler(t)
			ctx := context.Background()
			subID := registerGraphWorkflow(t, sched.store, labelsCWL, map[string]any{"ram_mb": 1}, nil, "")
			sub, err := sched.store.GetSubmission(ctx, subID)
			if err != nil {
				t.Fatal(err)
			}
			wf, err := sched.store.GetWorkflow(ctx, sub.WorkflowID)
			if err != nil {
				t.Fatal(err)
			}
			for i := range wf.Steps {
				wf.Steps[i].Hints.Labels = tt.stored
				if wf.Steps[i].ToolInline != nil && wf.Steps[i].ToolInline.Hints != nil {
					wf.Steps[i].ToolInline.Hints.Labels = tt.stored
				}
			}
			if err := sched.store.UpdateWorkflow(ctx, wf); err != nil {
				t.Fatal(err)
			}
			if err := sched.Tick(ctx); err != nil {
				t.Fatal(err)
			}
			si := getStepInstancesByStep(t, sched.store, subID)["big"]
			if !tt.fail {
				if si.State == model.StepStateFailed {
					t.Fatalf("big FAILED: %s", si.Error)
				}
				return
			}
			if si.State != model.StepStateFailed || !strings.Contains(si.Error, "register the workflow again") {
				t.Fatalf("big = %s %q, want FAILED asking for a re-registration", si.State, si.Error)
			}
			if tasks := hintsByStep(t, sched, subID)["big"]; len(tasks) != 0 {
				t.Errorf("tasks = %d, want none", len(tasks))
			}
		})
	}
}

// R1: an exclusive worker is no capacity for ordinary tasks.
func TestWorkerCapabilities_ExclusiveLeftOut(t *testing.T) {
	sched, _ := testSetup(t)
	mkLabelWorker(t, sched, "plain", "default", 1000, model.RuntimeNone, nil, nil)
	mkLabelWorker(t, sched, "labelled", "default", 1000, model.RuntimeNone, []string{"role=a"}, nil)
	mkLabelWorker(t, sched, "excl", "g", 64000, model.RuntimeDocker, []string{"role=loader"}, []string{"role=loader"})
	caps := sched.workerCapabilities()
	if caps.OnlineCount != 2 || caps.Groups["g"] != 0 || caps.HasContainer || caps.MaxMemMBByGroup["g"] != 0 {
		t.Errorf("caps = %+v, want 2 online, none in g, no container", caps)
	}
	if len(caps.ExclusiveWorkers) != 1 || caps.ExclusiveWorkers[0].ID != "excl" {
		t.Errorf("ExclusiveWorkers = %+v, want [excl]", caps.ExclusiveWorkers)
	}
}

// R1 regression: an unlabelled step whose group has only an exclusive
// worker online is not failed by the preflight (the group counts as having
// no worker online, as before labels).
func TestDispatchStep_UnlabelledStep_ExclusiveWorkerNotCapacity(t *testing.T) {
	sched := preflightScheduler(t)
	mkLabelWorker(t, sched, "default-1", "default", 512000, model.RuntimeNone, nil, nil)
	mkLabelWorker(t, sched, "excl", "esviritu", 32000, model.RuntimeNone, []string{"role=loader"}, []string{"role=loader"})
	subID := registerGraphWorkflow(t, sched.store, memExprCWL, map[string]any{"ram_mb": 64000},
		map[string]string{"worker_group": "esviritu"}, "")
	for i := 0; i < 3; i++ {
		if err := sched.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	si := getStepInstancesByStep(t, sched.store, subID)["big"]
	if si.State != model.StepStateDispatched {
		t.Fatalf("big = %s %q, want DISPATCHED (the exclusive worker is no capacity)", si.State, si.Error)
	}
}

// R1 regression: a DockerRequirement step is not auto-promoted to the worker
// executor because of an exclusive worker.
func TestDetermineExecutorType_ExclusiveWorkerNoAutoPromote(t *testing.T) {
	sched, _ := testSetup(t)
	sched.config.DefaultExecutor = ""
	mkLabelWorker(t, sched, "excl", "default", 1000, model.RuntimeDocker, []string{"role=a"}, []string{"role=a"})
	step := &model.Step{ID: "s", Hints: &model.StepHints{DockerImage: "alpine:3", ExecutorType: model.ExecutorTypeContainer}}
	if got := sched.determineExecutorType(step, &model.Submission{}); got != model.ExecutorTypeLocal {
		t.Errorf("executor = %s, want local (no batch worker online)", got)
	}
	sched.cachedWorkerCaps = nil
	mkLabelWorker(t, sched, "plain", "default", 1000, model.RuntimeDocker, nil, nil)
	if got := sched.determineExecutorType(step, &model.Submission{}); got != model.ExecutorTypeWorker {
		t.Errorf("executor = %s, want worker", got)
	}
}

func TestCanMatchTask_Labels(t *testing.T) {
	plain := &model.Worker{ID: "plain", Group: "g"}
	labelled := &model.Worker{ID: "lab", Group: "g", RouteLabels: []string{"role=a", "zone=x"}}
	excl := &model.Worker{ID: "excl", Group: "g", RouteLabels: []string{"role=loader", "zone=x"}, ExclusiveLabels: []string{"role=loader"}}
	caps := func(workers, exclusive []*model.Worker) *WorkerCapabilities {
		c := &WorkerCapabilities{Groups: map[string]int{}, Datasets: map[string]int{}, MaxCoresByGroup: map[string]int{},
			MaxMemMBByGroup: map[string]int64{}, UncappedByGroup: map[string]int{}, Workers: workers, ExclusiveWorkers: exclusive}
		for _, w := range workers {
			c.OnlineCount++
			c.Groups[w.Group]++
			c.UncappedByGroup[w.Group]++
		}
		return c
	}
	tests := []struct {
		name       string
		caps       *WorkerCapabilities
		group      string
		labels     string
		ok         bool
		wantReason string
	}{
		{"unlabelled, plain worker", caps([]*model.Worker{plain}, nil), "g", "", true, ""},
		{"unlabelled, only exclusive", caps(nil, []*model.Worker{excl}), "g", "", false, "no online workers"},
		{"labelled, labelled worker", caps([]*model.Worker{plain, labelled}, nil), "g", "role=a", true, ""},
		{"labelled subset", caps([]*model.Worker{labelled}, nil), "g", "role=a,zone=x", true, ""},
		{"labelled, no worker has it", caps([]*model.Worker{plain, labelled}, nil), "g", "role=b", false,
			`no online worker in group "g" has label(s) role=b`},
		{"labelled, only exclusive worker online", caps(nil, []*model.Worker{excl}), "g", "role=loader", true, ""},
		{"labelled, exclusive to other labels", caps([]*model.Worker{plain}, []*model.Worker{excl}), "g", "zone=x", false,
			`the online workers of group "g" with label(s) zone=x are exclusive to other labels`},
		{"labelled, other group", caps([]*model.Worker{plain}, []*model.Worker{excl}), "h", "role=loader", false,
			`no workers in group "h"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ok, reason := canMatchTask(tt.caps, &model.RuntimeHints{WorkerGroup: tt.group, Labels: tt.labels}, false)
			if ok != tt.ok || !strings.Contains(reason, tt.wantReason) {
				t.Errorf("canMatchTask = %v %q, want %v %q", ok, reason, tt.ok, tt.wantReason)
			}
		})
	}
}

// The per-worker reasons (GPU, host tools) of a labelled task look at the
// workers that accept its labels, exclusive ones included.
func TestCanMatchTask_LabelsReasonPool(t *testing.T) {
	noHost := false
	exclGPU := &model.Worker{ID: "excl", Group: "g", RouteLabels: []string{"role=a"}, ExclusiveLabels: []string{"role=a"},
		GPUEnabled: true, GPUs: []model.GPUInfo{{Index: 0, UUID: "GPU-0"}}, HostTools: &noHost}
	plainGPU := &model.Worker{ID: "plain", Group: "g", GPUEnabled: true,
		GPUs: []model.GPUInfo{{Index: 0, UUID: "GPU-1"}, {Index: 1, UUID: "GPU-2"}, {Index: 2, UUID: "GPU-3"}}}
	caps := &WorkerCapabilities{Groups: map[string]int{"g": 1}, Datasets: map[string]int{}, MaxCoresByGroup: map[string]int{},
		MaxMemMBByGroup: map[string]int64{}, UncappedByGroup: map[string]int{"g": 1}, OnlineCount: 1,
		Workers: []*model.Worker{plainGPU}, ExclusiveWorkers: []*model.Worker{exclGPU}}
	tests := []struct {
		name       string
		hints      *model.RuntimeHints
		hostTool   bool
		wantReason string
	}{
		{"too few GPUs on the exclusive worker", &model.RuntimeHints{WorkerGroup: "g", Labels: "role=a", RequiresGPU: true, GPUs: 2},
			false, "no online GPU worker can give a task 2 GPUs (largest 1"},
		{"exclusive worker runs no host tools", &model.RuntimeHints{WorkerGroup: "g", Labels: "role=a"},
			true, `no worker online in group "g" runs tools without a container`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ok, reason := canMatchTask(caps, tt.hints, tt.hostTool)
			if ok || !strings.Contains(reason, tt.wantReason) {
				t.Errorf("canMatchTask = %v %q, want false %q", ok, reason, tt.wantReason)
			}
		})
	}
}

func TestRequirementKey_Labels(t *testing.T) {
	task := &model.Task{RuntimeHints: &model.RuntimeHints{WorkerGroup: "g", Labels: "role=a,zone=x"}}
	key := requirementKeyForTask(task)
	if key.Labels != "role=a,zone=x" {
		t.Fatalf("key.Labels = %q", key.Labels)
	}
	if h := hintsFromRequirementKey(key); h.Labels != key.Labels {
		t.Errorf("hints.Labels = %q", h.Labels)
	}
	msg := buildStuckTaskError(key, "r", &WorkerCapabilities{}, 3)
	if !strings.Contains(msg, "labels=[role=a,zone=x]") {
		t.Errorf("stuck error lacks the labels:\n%s", msg)
	}
}

// A labelled task no worker can take is warned about, never failed as stuck.
func TestDetectStuckTasks_LabelsNeverFailed(t *testing.T) {
	sched, st := testSetup(t)
	ctx := context.Background()
	sched.config.StuckTaskThreshold = 2
	sched.config.StuckTaskAction = "fail"
	mkLabelWorker(t, sched, "plain", "default", 1000, model.RuntimeNone, nil, nil)
	now := time.Now().UTC()
	for _, tc := range []struct{ id, labels string }{{"task_labels", "role=a"}, {"task_plain_unfit", ""}} {
		task := &model.Task{
			ID: tc.id, SubmissionID: "sub_test", StepID: "s", State: model.TaskStateQueued,
			ExecutorType: model.ExecutorTypeWorker,
			RuntimeHints: &model.RuntimeHints{Labels: tc.labels, RamMB: 64000},
			Inputs:       map[string]any{}, Outputs: map[string]any{}, MaxRetries: 3, CreatedAt: now,
		}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 4; i++ {
		if err := sched.detectStuckTasks(ctx, map[string]bool{}); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := st.GetTask(ctx, "task_labels"); got.State != model.TaskStateQueued {
		t.Errorf("labelled task = %s, want QUEUED (never failed as stuck)", got.State)
	}
	if got, _ := st.GetTask(ctx, "task_plain_unfit"); got.State != model.TaskStateFailed {
		t.Errorf("unlabelled unfit task = %s, want FAILED (control)", got.State)
	}
}

// labelsSubwfCWL is nonScatterSubwfCWL whose child's tool requires role=a.
var labelsSubwfCWL = strings.Replace(nonScatterSubwfCWL, `    baseCommand: echo
`, `    baseCommand: echo
    hints:
      "gowe:Execution":
        labels: [role=a]
`, 1)

// M1, sub-workflow child: a child workflow row stored by a server that did
// not know labels has the child's hash but no labels. The next submission
// gets a fresh child row with the labels (not the stale one), and its
// labelled step dispatches.
func TestCreateChildSubmission_DedupSkipsRowWithoutLabels(t *testing.T) {
	sched, st := testSetup(t)
	sched.registry.Register(executor.NewWorkerExecutor(st, sched.logger))
	ctx := context.Background()

	// child ticks until the parent's step has a child whose step was
	// dispatched, and returns the child and its step "echo".
	child := func(subID string) (*model.Submission, *model.StepInstance) {
		t.Helper()
		for tick := 0; tick < 4; tick++ {
			if err := sched.Tick(ctx); err != nil {
				t.Fatalf("Tick: %v", err)
			}
		}
		proxies := subworkflowProxies(t, st, subID)
		if len(proxies) != 1 {
			t.Fatalf("proxies = %d, want 1", len(proxies))
		}
		c := onlyChild(t, st, proxies[0].ID)
		return c, getStepInstancesByStep(t, st, c.ID)["echo"]
	}
	labelsOf := func(wf *model.Workflow) string {
		if len(wf.Steps) == 0 || wf.Steps[0].Hints == nil {
			return ""
		}
		return wf.Steps[0].Hints.Labels
	}

	sub1 := registerGraphWorkflow(t, st, labelsSubwfCWL, map[string]any{"msg": "a"}, nil, "")
	c1, si1 := child(sub1)
	wf1, err := st.GetWorkflow(ctx, c1.WorkflowID)
	if err != nil {
		t.Fatal(err)
	}
	if si1.State == model.StepStateFailed {
		t.Fatalf("first child: echo FAILED: %s", si1.Error)
	}
	if got := labelsOf(wf1); got != "role=a" {
		t.Fatalf("first child row labels = %q, want role=a", got)
	}
	// Rewrite the child row as an older server would have stored it.
	for i := range wf1.Steps {
		if h := wf1.Steps[i].Hints; h != nil {
			h.Labels = ""
		}
		if ti := wf1.Steps[i].ToolInline; ti != nil && ti.Hints != nil {
			ti.Hints.Labels = ""
		}
	}
	if err := st.UpdateWorkflow(ctx, wf1); err != nil {
		t.Fatal(err)
	}

	sub2 := registerGraphWorkflow(t, st, labelsSubwfCWL, map[string]any{"msg": "b"}, nil, "")
	c2, si2 := child(sub2)
	if c2.WorkflowID == c1.WorkflowID {
		t.Fatalf("second child reuses the stale row %s", c1.WorkflowID)
	}
	if si2.State == model.StepStateFailed {
		t.Fatalf("second child: echo FAILED: %s", si2.Error)
	}
	wf2, err := st.GetWorkflow(ctx, c2.WorkflowID)
	if err != nil {
		t.Fatal(err)
	}
	if got := labelsOf(wf2); got != "role=a" {
		t.Fatalf("second child row labels = %q, want role=a", got)
	}
	tasks := hintsByStep(t, sched, c2.ID)["echo"]
	if len(tasks) != 1 || tasks[0].RuntimeHints == nil || tasks[0].RuntimeHints.Labels != "role=a" {
		t.Fatalf("echo tasks = %+v, want one requiring role=a", tasks)
	}
}
