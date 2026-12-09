package scheduler

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/me/gowe/internal/parser"
	"github.com/me/gowe/pkg/model"
)

const shockDest = "shock://shock.example.org"

func TestCheckTokenLifetime(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	withCred := func(exec model.ExecutorType, job map[string]any) *model.Task {
		return &model.Task{ExecutorType: exec, Job: job, RuntimeHints: &model.RuntimeHints{
			StagerOverrides: &model.StagerOverrides{HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: credTestToken}},
		}}
	}
	tests := []struct {
		name    string
		task    *model.Task
		dest    string
		expiry  time.Time
		wantErr string // "" = dispatched
	}{
		{"no credential: not checked", &model.Task{ExecutorType: model.ExecutorTypeWorker}, "", now.Add(-time.Hour), ""},
		{"no known expiry", withCred(model.ExecutorTypeWorker, remoteJob("shock:")), "", time.Time{}, ""},
		{"expired", withCred(model.ExecutorTypeWorker, remoteJob("ws:")), "", now.Add(-time.Minute), "expired at 2026-12-09T11:59:00Z"},
		{"expired, BV-BRC task", withCred(model.ExecutorTypeBVBRC, nil), "", now.Add(-time.Minute), "expired at"},
		{"shock input, expires within the margin", withCred(model.ExecutorTypeWorker, remoteJob("shock:")), "", now.Add(30 * time.Minute), "expires at 2026-12-09T12:30:00Z, less than 1 hour"},
		{"shock destination, expires within the margin", withCred(model.ExecutorTypeWorker, nil), shockDest, now.Add(59 * time.Minute), "less than 1 hour"},
		{"SHOCK:// destination, expires within the margin", withCred(model.ExecutorTypeWorker, nil), "SHOCK://shock.example.org", now.Add(59 * time.Minute), "less than 1 hour"},
		{"shock, expires after the margin", withCred(model.ExecutorTypeWorker, remoteJob("shock:")), shockDest, now.Add(61 * time.Minute), ""},
		{"ws only: no margin", withCred(model.ExecutorTypeWorker, remoteJob("ws:")), "ws:///alice@bvbrc/home/out/", now.Add(5 * time.Minute), ""},
		{"BV-BRC task with a shock destination: no margin", withCred(model.ExecutorTypeBVBRC, nil), shockDest, now.Add(5 * time.Minute), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkTokenLifetime(tt.task, &model.Submission{TokenExpiry: tt.expiry, OutputDestination: tt.dest}, now)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

// The lifetime check runs inside attachCredentials (dispatch and scatter
// call it), after the credential is attached.
func TestAttachCredentials_TokenLifetime(t *testing.T) {
	l := &Loop{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	soon := time.Now().Add(20 * time.Minute)
	newTask := func(job map[string]any) *model.Task {
		return &model.Task{ExecutorType: model.ExecutorTypeWorker, Job: job, Tool: map[string]any{"class": "CommandLineTool"}}
	}

	task := newTask(remoteJob("shock:"))
	err := l.attachCredentials(context.Background(), task, &model.Step{ID: "s"}, &model.Workflow{}, &model.Submission{UserToken: credTestToken, TokenExpiry: soon})
	if err == nil || !strings.Contains(err.Error(), "less than 1 hour") {
		t.Fatalf("shock task: err = %v, want the margin refusal", err)
	}

	task = newTask(remoteJob("ws:"))
	if err := l.attachCredentials(context.Background(), task, &model.Step{ID: "s"}, &model.Workflow{}, &model.Submission{UserToken: credTestToken, TokenExpiry: soon}); err != nil {
		t.Fatalf("ws task: %v", err)
	}
	if !hasCredential(task) {
		t.Error("ws task lost its credential")
	}
}

// The retry path (reattachCredentialsForRetry → attachCredentials) checks
// the token's lifetime too.
func TestRetry_TokenLifetime(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name    string
		expiry  time.Duration
		wantErr string
	}{
		{"expired since dispatch", -time.Minute, "expired at"},
		{"expires within the margin", 10 * time.Minute, "less than 1 hour"},
		{"valid long enough", 2 * time.Hour, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newCredEnv(t, plainToolCWL, nil, shockDest)
			task := e.run(t)
			if task.State != model.TaskStateQueued || !hasCredential(task) {
				t.Fatalf("dispatch: state=%s stderr=%q", task.State, task.Stderr)
			}
			task.RuntimeHints.ScrubSecrets()
			task.State = model.TaskStateRetrying
			if err := e.st.UpdateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			// TokenExpiry is insert-only: give the retry a submission whose
			// token now expires (soon) through the tick cache it reads.
			sub, err := e.st.GetSubmission(ctx, e.subID)
			if err != nil {
				t.Fatal(err)
			}
			sub.TokenExpiry = time.Now().Add(tt.expiry)
			e.loop.cache = newTickCache()
			e.loop.cache.submissions[sub.ID] = sub
			task.State = model.TaskStateScheduled // as claimed by resubmitRetrying

			failed := e.loop.reattachCredentialsForRetry(ctx, task)
			if tt.wantErr == "" {
				if failed || !hasCredential(task) {
					t.Fatalf("retry failed = %v (stderr %q)", failed, task.Stderr)
				}
				return
			}
			if !failed {
				t.Fatal("retry was not refused")
			}
			got, err := e.st.GetTask(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != model.TaskStateFailed || !strings.Contains(got.Stderr, tt.wantErr) || hasCredential(got) {
				t.Errorf("state=%s stderr=%q credential=%v", got.State, got.Stderr, hasCredential(got))
			}
		})
	}
}

// AttachRequeueCredentials (UI resume/recompute) gives a scrubbed task its
// credential again and refuses an expired token.
func TestAttachRequeueCredentials(t *testing.T) {
	ctx := context.Background()
	e := newCredEnv(t, plainToolCWL, nil, shockDest)
	task := e.run(t)
	task.RuntimeHints.ScrubSecrets()
	sub, err := e.st.GetSubmission(ctx, e.subID)
	if err != nil {
		t.Fatal(err)
	}

	cp := *task
	if err := e.loop.AttachRequeueCredentials(ctx, &cp, sub); err != nil {
		t.Fatalf("AttachRequeueCredentials: %v", err)
	}
	if !hasCredential(&cp) || cp.RuntimeHints.OutputDestination != shockDest {
		t.Errorf("hints after requeue = %+v", cp.RuntimeHints)
	}
	if hasCredential(task) {
		t.Error("the caller's hints were changed in place")
	}

	sub.TokenExpiry = time.Now().Add(-time.Minute)
	cp = *task
	if err := e.loop.AttachRequeueCredentials(ctx, &cp, sub); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired token: err = %v", err)
	}
	if hasCredential(&cp) {
		t.Error("a refused requeue keeps the credential")
	}
}

// classifyWorkflow: a → b → c, c is an ExpressionTool and the workflow
// output; d feeds a sub-workflow step; e feeds a step run by the local
// executor; f and i feed a DockerRequirement step (auto-promoted to worker
// only while workers are online), i through a comma-joined source; g feeds
// nothing; h is one of two output sources; j feeds a step with only a
// worker_group.
func classifyWorkflow() *model.Workflow {
	clt := func(hints *model.StepHints) *model.Tool { return &model.Tool{Class: "CommandLineTool", Hints: hints} }
	worker := &model.StepHints{ExecutorType: model.ExecutorTypeWorker}
	in := func(src ...string) []model.StepInput { return []model.StepInput{{ID: "x", Sources: src}} }
	return &model.Workflow{
		Outputs: []model.WorkflowOutput{
			{ID: "final", OutputSource: "c/out"},
			{ID: "both", OutputSources: []string{"h/out", "g2/out"}},
		},
		Steps: []model.Step{
			{ID: "a", ToolInline: clt(worker), Hints: worker},
			{ID: "b", ToolInline: clt(worker), Hints: worker, In: in("a/out")},
			{ID: "c", ToolInline: &model.Tool{Class: "ExpressionTool"}, In: in("b/out")},
			{ID: "d", ToolInline: clt(worker), Hints: worker},
			{ID: "sub", ToolRef: "#subwf", In: in("d/out")},
			{ID: "e", ToolInline: clt(worker), Hints: worker},
			{ID: "local", ToolInline: clt(nil), Hints: &model.StepHints{ExecutorType: model.ExecutorTypeLocal}, In: in("e/out")},
			{ID: "f", ToolInline: clt(worker), Hints: worker},
			{ID: "i", ToolInline: clt(worker), Hints: worker},
			{ID: "docker", ToolInline: clt(nil), Hints: &model.StepHints{DockerImage: "x.sif", ExecutorType: model.ExecutorTypeContainer}, In: []model.StepInput{{ID: "x", Source: "f/out,i/out"}}},
			{ID: "g", ToolInline: clt(worker), Hints: worker},
			{ID: "h", ToolInline: clt(worker), Hints: worker},
			{ID: "j", ToolInline: clt(worker), Hints: worker},
			{ID: "grouped", ToolInline: clt(nil), Hints: &model.StepHints{WorkerGroup: "gpu"}, In: in("j/out")},
		},
	}
}

func TestOutputsAreIntermediate(t *testing.T) {
	wf := classifyWorkflow()
	tests := []struct {
		name            string
		step            string
		online          int
		child           bool
		forceExecutor   string
		defaultExecutor string
		want            bool
	}{
		{name: "only pinned worker consumers", step: "a", online: 1, want: true},
		{name: "consumer is an ExpressionTool", step: "b", online: 1, want: false},
		{name: "step of a workflow output", step: "c", online: 1, want: false},
		{name: "consumer is a sub-workflow step", step: "d", online: 1, want: false},
		{name: "consumer runs on the local executor", step: "e", online: 1, want: false},
		{name: "DockerRequirement consumer, workers online: not certain", step: "f", online: 1, want: false},
		{name: "DockerRequirement consumer, no worker online", step: "f", online: 0, want: false},
		{name: "DockerRequirement consumer via a comma-joined source", step: "i", online: 1, want: false},
		{name: "DockerRequirement consumer, default executor worker", step: "f", online: 0, defaultExecutor: "worker", want: true},
		{name: "consumer with only a worker_group", step: "j", online: 1, want: false},
		{name: "consumed by nothing", step: "g", online: 1, want: true},
		{name: "one of several output sources", step: "h", online: 1, want: false},
		{name: "child submission: always final", step: "a", online: 1, child: true, want: false},
		{name: "forced worker executor", step: "e", online: 0, forceExecutor: "worker", want: true},
		{name: "forced local executor", step: "a", online: 1, forceExecutor: "local", want: false},
		{name: "default executor worker does not override a local hint", step: "e", online: 1, defaultExecutor: "worker", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := &Loop{config: Config{ForceExecutor: tt.forceExecutor, DefaultExecutor: tt.defaultExecutor}, cachedWorkerCaps: &WorkerCapabilities{OnlineCount: tt.online}}
			sub := &model.Submission{OutputDestination: shockDest}
			if tt.child {
				sub.ParentTaskID = "task_parent"
			}
			if got := l.outputsAreIntermediate(findStep(wf, tt.step), wf, sub); got != tt.want {
				t.Errorf("outputsAreIntermediate(%s) = %v, want %v", tt.step, got, tt.want)
			}
		})
	}
	t.Run("no step (retry of a removed step): final", func(t *testing.T) {
		l := &Loop{cachedWorkerCaps: &WorkerCapabilities{OnlineCount: 1}}
		if l.outputsAreIntermediate(nil, wf, &model.Submission{}) {
			t.Error("want final")
		}
	})
}

// Classification on real parsed CWL: every step named by a workflow output
// is final; a step whose every consumer pins the worker executor is
// intermediate; a step consumed by a merely auto-promoted DockerRequirement
// step is final.
const classifyBareToolCWL = `cwlVersion: v1.2
class: CommandLineTool
baseCommand: [touch, out.txt]
hints:
  "gowe:Execution":
    executor: worker
inputs: []
outputs:
  out:
    type: File
    outputBinding:
      glob: out.txt
`

const classifyPackedCWL = `cwlVersion: v1.2
$graph:
  - id: pinned
    class: CommandLineTool
    baseCommand: [touch, out.txt]
    hints:
      "gowe:Execution":
        executor: worker
    inputs:
      x:
        type: File?
    outputs:
      out:
        type: File
        outputBinding:
          glob: out.txt
  - id: docker
    class: CommandLineTool
    baseCommand: [touch, out.txt]
    requirements:
      DockerRequirement:
        dockerPull: tool.sif
    inputs:
      x:
        type: File?
    outputs:
      out:
        type: File
        outputBinding:
          glob: out.txt
  - id: main
    class: Workflow
    inputs: []
    outputs:
      final:
        type: File
        outputSource: b/out
      via_docker:
        type: File
        outputSource: y/out
    steps:
      a:
        run: "#pinned"
        in: []
        out: [out]
      b:
        run: "#pinned"
        in:
          x: a/out
        out: [out]
      x:
        run: "#pinned"
        in: []
        out: [out]
      y:
        run: "#docker"
        in:
          x: x/out
        out: [out]
`

const classifyPickValueCWL = `cwlVersion: v1.2
class: Workflow
requirements:
  - class: MultipleInputFeatureRequirement
inputs: []
outputs:
  picked:
    type: File
    outputSource: [left/out, right/out]
    pickValue: first_non_null
steps:
  src:
    run:
      class: CommandLineTool
      baseCommand: [touch, out.txt]
      hints:
        "gowe:Execution":
          executor: worker
      inputs: []
      outputs:
        out:
          type: File
          outputBinding:
            glob: out.txt
    in: []
    out: [out]
  left:
    run:
      class: CommandLineTool
      baseCommand: [touch, out.txt]
      hints:
        "gowe:Execution":
          executor: worker
      inputs:
        x:
          type: File
      outputs:
        out:
          type: File
          outputBinding:
            glob: out.txt
    in:
      x: src/out
    out: [out]
  right:
    run:
      class: CommandLineTool
      baseCommand: [touch, out.txt]
      hints:
        "gowe:Execution":
          executor: worker
      inputs:
        x:
          type: File
      outputs:
        out:
          type: File
          outputBinding:
            glob: out.txt
    in:
      x: src/out
    out: [out]
`

const classifyScatterCWL = `cwlVersion: v1.2
class: Workflow
requirements:
  - class: ScatterFeatureRequirement
inputs:
  items: string[]
outputs:
  gathered:
    type: File
    outputSource: gather/out
  fanned:
    type: File[]
    outputSource: fan2/out
steps:
  fan:
    run:
      class: CommandLineTool
      baseCommand: [touch]
      hints:
        "gowe:Execution":
          executor: worker
      inputs:
        name:
          type: string
          inputBinding:
            position: 1
      outputs:
        out:
          type: File
          outputBinding:
            glob: "*"
    scatter: name
    in:
      name: items
    out: [out]
  gather:
    run:
      class: CommandLineTool
      baseCommand: [touch, out.txt]
      hints:
        "gowe:Execution":
          executor: worker
      inputs:
        x:
          type: File[]
      outputs:
        out:
          type: File
          outputBinding:
            glob: out.txt
    in:
      x: fan/out
    out: [out]
  fan2:
    run:
      class: CommandLineTool
      baseCommand: [touch]
      hints:
        "gowe:Execution":
          executor: worker
      inputs:
        name:
          type: string
          inputBinding:
            position: 1
      outputs:
        out:
          type: File
          outputBinding:
            glob: "*"
    scatter: name
    in:
      name: items
    out: [out]
`

func TestOutputsAreIntermediate_ParsedCWL(t *testing.T) {
	tests := []struct {
		name         string
		raw          string
		intermediate []string // every other step is final
	}{
		{"bare tool", classifyBareToolCWL, nil},
		{"$graph packed workflow", classifyPackedCWL, []string{"a"}},
		{"outputSource list with pickValue", classifyPickValueCWL, []string{"src"}},
		{"scatter steps", classifyScatterCWL, []string{"fan"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := parser.New(slog.New(slog.NewTextHandler(io.Discard, nil)))
			graph, err := p.ParseGraph([]byte(tt.raw))
			if err != nil {
				t.Fatalf("ParseGraph: %v", err)
			}
			wf, err := p.ToModel(graph, "classify")
			if err != nil {
				t.Fatalf("ToModel: %v", err)
			}
			if len(wf.Steps) == 0 {
				t.Fatal("no steps parsed")
			}
			// Workers are online: an auto-promoted step would run on one,
			// and still does not count as certain.
			l := &Loop{cachedWorkerCaps: &WorkerCapabilities{OnlineCount: 1}}
			sub := &model.Submission{OutputDestination: shockDest}
			want := map[string]bool{}
			for _, id := range tt.intermediate {
				want[id] = true
			}
			for i := range wf.Steps {
				step := &wf.Steps[i]
				if got := l.outputsAreIntermediate(step, wf, sub); got != want[step.ID] {
					t.Errorf("step %s: intermediate = %v, want %v", step.ID, got, want[step.ID])
				}
			}
			// Every step named by a workflow output is final.
			for _, out := range wf.Outputs {
				for _, src := range append([]string{out.OutputSource}, out.OutputSources...) {
					stepID, _, ok := strings.Cut(strings.TrimPrefix(src, "#"), "/")
					if !ok {
						continue
					}
					if step := findStep(wf, stepID); step == nil {
						t.Errorf("output %s names step %s, which was not parsed", out.ID, stepID)
					} else if l.outputsAreIntermediate(step, wf, sub) {
						t.Errorf("step %s (workflow output %s) classified intermediate", stepID, out.ID)
					}
				}
			}
			for _, id := range tt.intermediate {
				if findStep(wf, id) == nil {
					t.Errorf("step %s not parsed", id)
				}
			}
		})
	}
}

// jobHasRemoteLocation matches the schemes in lower case only: a location
// written otherwise never gets the token.
func TestJobHasRemoteLocation_LowerCaseSchemes(t *testing.T) {
	for loc, want := range map[string]bool{
		"shock://shock.example.org/node/x": true,
		"ws:///alice@bvbrc/home/x.fa":      true,
		"SHOCK://shock.example.org/node/x": false,
		"Shock://shock.example.org/node/x": false,
		"WS:///alice@bvbrc/home/x.fa":      false,
		"http://x.example/f":               false,
	} {
		job := map[string]any{"in": map[string]any{"class": "File", "location": loc}}
		if got := jobHasRemoteLocation(job); got != want {
			t.Errorf("jobHasRemoteLocation(%s) = %v, want %v", loc, got, want)
		}
	}
}

func TestSetOutputExpiration(t *testing.T) {
	wf := classifyWorkflow()
	tests := []struct {
		name       string
		exec       model.ExecutorType
		dest       string
		configured string
		step       string
		want       string
	}{
		{"intermediate worker task", model.ExecutorTypeWorker, shockDest, "30D", "a", "30D"},
		{"final worker task", model.ExecutorTypeWorker, shockDest, "30D", "h", ""},
		{"ws destination", model.ExecutorTypeWorker, "ws:///alice@bvbrc/home/out/", "30D", "a", ""},
		{"no destination", model.ExecutorTypeWorker, "", "30D", "a", ""},
		{"expiration disabled", model.ExecutorTypeWorker, shockDest, "", "a", ""},
		{"not a worker task", model.ExecutorTypeLocal, shockDest, "30D", "a", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := &Loop{config: Config{ShockIntermediateExpiration: tt.configured}, cachedWorkerCaps: &WorkerCapabilities{OnlineCount: 1}}
			task := &model.Task{ExecutorType: tt.exec, RuntimeHints: &model.RuntimeHints{OutputExpiration: "stale"}}
			l.setOutputExpiration(task, findStep(wf, tt.step), wf, &model.Submission{OutputDestination: tt.dest})
			if task.RuntimeHints.OutputExpiration != tt.want {
				t.Errorf("OutputExpiration = %q, want %q", task.RuntimeHints.OutputExpiration, tt.want)
			}
		})
	}
}

// attachCredentials stamps the classification (dispatch, scatter, retry).
func TestAttachCredentials_SetsOutputExpiration(t *testing.T) {
	wf := classifyWorkflow()
	l := &Loop{config: Config{ShockIntermediateExpiration: "7D"}, cachedWorkerCaps: &WorkerCapabilities{OnlineCount: 1},
		logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	task := &model.Task{ExecutorType: model.ExecutorTypeWorker, StepID: "a", Tool: map[string]any{"class": "CommandLineTool"}}
	if err := l.attachCredentials(context.Background(), task, findStep(wf, "a"), wf, &model.Submission{UserToken: credTestToken, OutputDestination: shockDest}); err != nil {
		t.Fatal(err)
	}
	if task.RuntimeHints.OutputExpiration != "7D" || task.RuntimeHints.OutputDestination != shockDest || !hasCredential(task) {
		t.Errorf("hints = %+v", task.RuntimeHints)
	}
}

// The server's Workspace post-stage leaves a shock:// destination to the
// workers: terminal output state "skipped", never a failure (also without a
// token).
func TestPoststage_SkipsShockDestination(t *testing.T) {
	sched, st := testSetup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	sub := &model.Submission{
		ID: "sub_" + uuid.New().String(), WorkflowID: "wf_x", WorkflowName: "x",
		State: model.SubmissionStateCompleted, Inputs: map[string]any{}, Outputs: map[string]any{},
		Labels: map[string]string{}, OutputDestination: shockDest, CreatedAt: now, CompletedAt: &now,
	}
	if err := st.CreateSubmission(ctx, sub); err != nil {
		t.Fatal(err)
	}
	sched.wsStager = unreachableStager()
	if err := sched.poststageWorkspaceOutputs(ctx, map[string]bool{}); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetSubmission(ctx, sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.OutputState != "skipped" || got.State != model.SubmissionStateCompleted {
		t.Errorf("state=%s output_state=%q, want COMPLETED / skipped", got.State, got.OutputState)
	}
}

// A child submission inherits a shock:// destination, never a ws:// one.
func TestCreateChildSubmission_InheritsShockDestination(t *testing.T) {
	tests := []struct {
		parentDest string
		want       string
	}{
		{shockDest, shockDest},
		{"ws:///alice@bvbrc/home/out/", ""},
		{"", ""},
	}
	for _, tt := range tests {
		t.Run(tt.parentDest, func(t *testing.T) {
			sched, _ := testSetup(t)
			sched.cache = newTickCache()
			ctx := context.Background()
			graph, err := parser.New(sched.logger).ParseGraph([]byte(serviceSubwfCWL("")))
			if err != nil {
				t.Fatal(err)
			}
			subGraph := graph.SubWorkflows["svc-wf"]
			if subGraph == nil {
				t.Fatal("sub-workflow svc-wf not found")
			}
			parentTask := &model.Task{ID: "task_" + uuid.New().String(), StepID: "subwf_step"}
			parentSub := &model.Submission{ID: "sub_parent", Labels: map[string]string{}, OutputDestination: tt.parentDest, UserToken: credTestToken}
			child, err := sched.createChildSubmission(ctx, parentTask, subGraph, map[string]any{"port": 1}, parentSub,
				&model.Workflow{ID: "wf_parent", RawCWL: serviceSubwfCWL("")})
			if err != nil {
				t.Fatal(err)
			}
			if child.OutputDestination != tt.want {
				t.Errorf("child destination = %q, want %q", child.OutputDestination, tt.want)
			}
		})
	}
}
