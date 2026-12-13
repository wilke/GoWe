package scheduler

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/internal/executor"
	"github.com/me/gowe/pkg/model"
)

// Server host executors (local, container, apptainer, unknown types) are for
// server admins and, as --anonymous-executors allows, the anonymous user:
// dispatch fails the step of anyone else before any task exists, and a
// failed task of theirs is not queued again.

// testHostPolicy stands in for the server's policy: "root" is the only admin
// and the anonymous user may use the local executor only.
func testHostPolicy(username string, t model.ExecutorType) bool {
	if username == model.AnonymousUser.Username {
		return t == model.ExecutorTypeLocal
	}
	return username == "root"
}

// hostToolCWL is a one-step workflow whose tool carries toolHints (inserted
// at the tool's level; "" = none).
func hostToolCWL(toolHints string) string {
	return `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    inputs: {}
    outputs: []
    steps:
      s:
        run: "#echo-tool"
        in: {}
        out: [out]
  - id: echo-tool
    class: CommandLineTool
    baseCommand: echo
` + toolHints + `    inputs: {}
    outputs:
      out:
        type: string
`
}

func hostExecHint(executor string) string {
	return `    hints:
      "gowe:Execution":
        executor: ` + executor + `
`
}

// hostExprCWL runs an ExpressionTool, evaluated inline by the scheduler.
const hostExprCWL = `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: InlineJavascriptRequirement
    inputs: {}
    outputs: []
    steps:
      s:
        run: "#expr"
        in: {}
        out: [out]
  - id: expr
    class: ExpressionTool
    requirements:
      - class: InlineJavascriptRequirement
    inputs: {}
    outputs:
      out: string
    expression: "${return {'out': 'x'};}"
`

// hostSubwfCWL's step s runs sub-workflow inner-wf, whose step inner runs on
// the worker executor.
const hostSubwfCWL = `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: SubworkflowFeatureRequirement
    inputs: {}
    outputs: []
    steps:
      s:
        run: "#inner-wf"
        in: {}
        out: []
  - id: inner-wf
    class: Workflow
    inputs: {}
    outputs: []
    steps:
      inner:
        run: "#echo-tool"
        hints:
          "gowe:Execution":
            executor: worker
        in: {}
        out: [out]
  - id: echo-tool
    class: CommandLineTool
    baseCommand: echo
    inputs: {}
    outputs:
      out:
        type: string
`

// hostScatterCWL scatters its only step, on the local executor, over three
// items.
const hostScatterCWL = `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: ScatterFeatureRequirement
    inputs:
      items: string[]
    outputs: []
    steps:
      s:
        run: "#echo-tool"
        scatter: msg
        in:
          msg: items
        out: [out]
  - id: echo-tool
    class: CommandLineTool
    baseCommand: echo
    hints:
      "gowe:Execution":
        executor: local
    inputs:
      msg:
        type: string
        inputBinding:
          position: 1
    outputs:
      out:
        type: string
`

// assertStepHostDenied runs subID to its end and checks the dispatch denial:
// step "s" FAILED with model.HostExecutorDenied, submission FAILED, no task.
func assertStepHostDenied(t *testing.T, sched *Loop, subID string) {
	t.Helper()
	got := runToTerminal(t, sched, sched.store, subID, 5)
	if got.State != model.SubmissionStateFailed {
		t.Fatalf("submission state = %s, want FAILED", got.State)
	}
	si := getStepInstancesByStep(t, sched.store, subID)["s"]
	if si.State != model.StepStateFailed || si.Error != model.HostExecutorDenied {
		t.Errorf("step = %s %q, want FAILED %q", si.State, si.Error, model.HostExecutorDenied)
	}
	if got.Error == nil || !strings.Contains(got.Error.Message, model.HostExecutorDenied) {
		t.Errorf("submission error = %+v, want it to carry %q", got.Error, model.HostExecutorDenied)
	}
	if tasks := hintsByStep(t, sched, subID)["s"]; len(tasks) != 0 {
		t.Errorf("no task may be created for a denied step, got %d", len(tasks))
	}
}

func TestDispatchStep_HostExecutorPolicy(t *testing.T) {
	tests := []struct {
		name        string
		cwl         string
		user        string
		defaultExec string // server --default-executor ("worker" also registers the worker executor)
		nilPolicy   bool
		wantDenied  bool
		wantExec    model.ExecutorType // of the one task created when not denied
	}{
		{"plain user, local hint: refused", hostToolCWL(hostExecHint("local")), "mallory", "", false, true, ""},
		{"admin, local hint: dispatched", hostToolCWL(hostExecHint("local")), "root", "", false, false, model.ExecutorTypeLocal},
		{"service identity, local hint: refused", hostToolCWL(hostExecHint("local")), "model-router@service.gowe", "", false, true, ""},
		{"anonymous, listed type: dispatched", hostToolCWL(hostExecHint("local")), "anonymous", "", false, false, model.ExecutorTypeLocal},
		{"anonymous, unlisted type: refused", hostToolCWL(hostExecHint("apptainer")), "anonymous", "", false, true, ""},
		{"plain user, unknown executor: refused", hostToolCWL(hostExecHint("no-such-executor")), "mallory", "", false, true, ""},
		{"plain user, no hint, no default: falls to local, refused", hostToolCWL(""), "mallory", "", false, true, ""},
		{"plain user, no hint, default worker: dispatched", hostToolCWL(""), "mallory", "worker", false, false, model.ExecutorTypeWorker},
		{"plain user, worker hint: dispatched", hostToolCWL(hostExecHint("worker")), "mallory", "worker", false, false, model.ExecutorTypeWorker},
		{"plain user, default local overridden by nothing: refused", hostToolCWL(""), "mallory", "local", false, true, ""},
		{"no policy: plain user, local hint dispatched", hostToolCWL(hostExecHint("local")), "mallory", "", true, false, model.ExecutorTypeLocal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sched, st := testSetup(t)
			sched.config.MaxRetries = 0
			if tt.defaultExec == "worker" {
				queueOnlyWorkerExecutor(sched, st)
			} else {
				sched.config.DefaultExecutor = tt.defaultExec
			}
			if !tt.nilPolicy {
				sched.SetHostExecutorPolicy(testHostPolicy)
			}
			subID := registerGraphWorkflowAs(t, st, tt.cwl, nil, tt.user)

			if tt.wantDenied {
				assertStepHostDenied(t, sched, subID)
				return
			}
			if err := sched.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			tasks := hintsByStep(t, sched, subID)["s"]
			if len(tasks) != 1 || tasks[0].ExecutorType != tt.wantExec {
				si := getStepInstancesByStep(t, st, subID)["s"]
				t.Fatalf("tasks = %+v (step %s %q), want one %s task", tasks, si.State, si.Error, tt.wantExec)
			}
		})
	}
}

// A scatter step is checked once, before any of its tasks exists.
func TestDispatchStep_HostExecutorPolicy_Scatter(t *testing.T) {
	inputs := map[string]any{"items": []any{"a", "b", "c"}}
	t.Run("plain user refused", func(t *testing.T) {
		sched, st := testSetup(t)
		sched.SetHostExecutorPolicy(testHostPolicy)
		subID := registerGraphWorkflowInputsAs(t, st, hostScatterCWL, inputs, nil, "mallory")
		assertStepHostDenied(t, sched, subID)
	})
	t.Run("admin dispatched", func(t *testing.T) {
		sched, st := testSetup(t)
		sched.SetHostExecutorPolicy(testHostPolicy)
		subID := registerGraphWorkflowInputsAs(t, st, hostScatterCWL, inputs, nil, "root")
		if err := sched.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		// The tasks are created and run (the local executor's outcome is
		// not what is tested here).
		tasks := hintsByStep(t, sched, subID)["s"]
		si := getStepInstancesByStep(t, st, subID)["s"]
		if len(tasks) == 0 || tasks[0].ExecutorType != model.ExecutorTypeLocal || si.Error == model.HostExecutorDenied {
			t.Fatalf("tasks = %d (step %s %q), want local tasks", len(tasks), si.State, si.Error)
		}
	})
}

// An ExpressionTool (evaluated inline by the scheduler) and a sub-workflow
// proxy step are not refused, although both resolve to the local executor
// here (no hint, no default executor).
func TestDispatchStep_HostExecutorPolicy_InlineAndSubworkflowNotRefused(t *testing.T) {
	t.Run("expression tool", func(t *testing.T) {
		sched, st := testSetup(t)
		sched.SetHostExecutorPolicy(testHostPolicy)
		subID := registerGraphWorkflowAs(t, st, hostExprCWL, nil, "mallory")
		if err := sched.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		si := getStepInstancesByStep(t, st, subID)["s"]
		if si.State != model.StepStateCompleted {
			t.Errorf("step = %s %q, want COMPLETED", si.State, si.Error)
		}
	})
	t.Run("sub-workflow", func(t *testing.T) {
		ctx := context.Background()
		sched, st := testSetup(t)
		sched.config.PreflightDeferralTicks = 0
		sched.registry.Register(executor.NewWorkerExecutor(st, sched.logger))
		sched.SetHostExecutorPolicy(testHostPolicy)
		subID := registerGraphWorkflowAs(t, st, hostSubwfCWL, nil, "mallory")
		for i := 0; i < 4; i++ {
			if err := sched.Tick(ctx); err != nil {
				t.Fatal(err)
			}
		}
		si := getStepInstancesByStep(t, st, subID)["s"]
		if si.Error == model.HostExecutorDenied {
			t.Fatalf("sub-workflow step refused: %s %q", si.State, si.Error)
		}
		proxies := hintsByStep(t, sched, subID)["s"]
		if len(proxies) != 1 || proxies[0].ExecutorType != model.ExecutorTypeSubworkflow {
			t.Fatalf("proxy tasks = %+v (step %s %q), want one subworkflow proxy", proxies, si.State, si.Error)
		}
		children, err := st.GetChildSubmissions(ctx, proxies[0].ID)
		if err != nil || len(children) != 1 {
			t.Fatalf("child submissions = %v, %v; want one", children, err)
		}
		inner := hintsByStep(t, sched, children[0].ID)["inner"]
		if len(inner) != 1 || inner[0].ExecutorType != model.ExecutorTypeWorker || inner[0].State != model.TaskStateQueued {
			t.Errorf("child tasks = %+v, want one QUEUED worker task", inner)
		}
	})
}

// hostSubwfLocalCWL is hostSubwfCWL with no executor hint on the inner step:
// with no default executor it resolves to local in the child submission.
var hostSubwfLocalCWL = strings.Replace(hostSubwfCWL, `        hints:
          "gowe:Execution":
            executor: worker
`, "", 1)

// A child submission's step is checked like any other: a non-admin's inner
// step on a server host executor fails, no host task exists, and the parent
// ends FAILED.
func TestDispatchStep_HostExecutorPolicy_ChildSubmission(t *testing.T) {
	if hostSubwfLocalCWL == hostSubwfCWL {
		t.Fatal("setup: the inner step's hint was not removed")
	}
	ctx := context.Background()
	sched, st := testSetup(t)
	sched.SetHostExecutorPolicy(testHostPolicy)
	subID := registerGraphWorkflowAs(t, st, hostSubwfLocalCWL, nil, "mallory")

	parent := runToTerminal(t, sched, st, subID, 10)
	if parent.State != model.SubmissionStateFailed {
		t.Fatalf("parent state = %s, want FAILED", parent.State)
	}
	proxies := hintsByStep(t, sched, subID)["s"]
	if len(proxies) != 1 || proxies[0].ExecutorType != model.ExecutorTypeSubworkflow {
		t.Fatalf("proxy tasks = %+v, want one subworkflow proxy", proxies)
	}
	children, err := st.GetChildSubmissions(ctx, proxies[0].ID)
	if err != nil || len(children) != 1 {
		t.Fatalf("child submissions = %v, %v; want one", children, err)
	}
	inner := getStepInstancesByStep(t, st, children[0].ID)["inner"]
	if inner == nil || inner.State != model.StepStateFailed || inner.Error != model.HostExecutorDenied {
		t.Errorf("child step = %+v, want FAILED %q", inner, model.HostExecutorDenied)
	}
	if tasks := hintsByStep(t, sched, children[0].ID)["inner"]; len(tasks) != 0 {
		t.Errorf("no host task may be created in the child, got %+v", tasks)
	}
}

// --force-executor local does not bypass the rule.
func TestDispatchStep_HostExecutorPolicy_ForceExecutor(t *testing.T) {
	sched, st := testSetup(t)
	sched.config.ForceExecutor = string(model.ExecutorTypeLocal)
	sched.SetHostExecutorPolicy(testHostPolicy)
	subID := registerGraphWorkflowAs(t, st, hostToolCWL(hostExecHint("worker")), nil, "mallory")
	assertStepHostDenied(t, sched, subID)
}

// With a policy set, a host executor task whose submission cannot be loaded
// is not re-queued (fail closed); without a policy nothing is refused.
func TestRetryHostExecutorDenied_SubmissionUnavailable(t *testing.T) {
	ctx := context.Background()
	task := &model.Task{ID: "task_orphan", SubmissionID: "sub_does_not_exist", ExecutorType: model.ExecutorTypeLocal}

	sched, _ := testSetup(t)
	sched.cache = newTickCache() // as Tick sets it before resubmitRetrying
	if sched.retryHostExecutorDenied(ctx, task) {
		t.Error("no policy: refused")
	}
	sched.SetHostExecutorPolicy(testHostPolicy)
	if !sched.retryHostExecutorDenied(ctx, task) {
		t.Error("policy set, submission missing: not refused")
	}
	worker := &model.Task{ID: "task_orphan_w", SubmissionID: "sub_does_not_exist", ExecutorType: model.ExecutorTypeWorker}
	if sched.retryHostExecutorDenied(ctx, worker) {
		t.Error("worker task refused by the host executor rule")
	}
}

// A FAILED server host executor task is not queued again by the retry phase
// once its submitter may not use the executor: it fails permanently with the
// reason.
func TestResubmitRetrying_HostExecutorPolicy(t *testing.T) {
	tests := []struct {
		name       string
		user       string
		wantDenied bool
	}{
		{"plain user refused", "mallory", true},
		{"service identity refused", "model-router@service.gowe", true},
		{"admin resubmitted", "root", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			sched, st := testSetup(t)
			sched.SetHostExecutorPolicy(testHostPolicy)
			subID := registerGraphWorkflowAs(t, st, hostToolCWL(hostExecHint("local")), nil, tt.user)

			// The state a dispatched-and-failed attempt leaves (created
			// before the rule, or while the submitter was allowed):
			// submission RUNNING, step DISPATCHED, task FAILED with retries.
			sub, err := st.GetSubmission(ctx, subID)
			if err != nil || sub == nil {
				t.Fatalf("GetSubmission: %v", err)
			}
			sub.State = model.SubmissionStateRunning
			if err := st.UpdateSubmission(ctx, sub); err != nil {
				t.Fatalf("UpdateSubmission: %v", err)
			}
			si := getStepInstancesByStep(t, st, subID)["s"]
			si.State = model.StepStateDispatched
			if err := st.UpdateStepInstance(ctx, si); err != nil {
				t.Fatalf("UpdateStepInstance: %v", err)
			}
			now := time.Now().UTC()
			task := &model.Task{
				ID: "task_host_retry", SubmissionID: subID, StepID: "s", StepInstanceID: si.ID,
				State: model.TaskStateFailed, ExecutorType: model.ExecutorTypeLocal,
				Inputs: map[string]any{}, Outputs: map[string]any{}, ScatterIndex: -1,
				MaxRetries: 3, CreatedAt: now, CompletedAt: &now,
			}
			if err := st.CreateTask(ctx, task); err != nil {
				t.Fatalf("CreateTask: %v", err)
			}

			// Tick 1: markRetries (FAILED→RETRYING). Tick 2: resubmitRetrying.
			for i := 0; i < 2; i++ {
				if err := sched.Tick(ctx); err != nil {
					t.Fatal(err)
				}
			}
			got, err := st.GetTask(ctx, task.ID)
			if err != nil || got == nil {
				t.Fatalf("GetTask: %v", err)
			}
			if !tt.wantDenied {
				if got.RetryCount != 1 || got.Stderr == model.HostExecutorDenied {
					t.Errorf("task = %s retry %d %q, want resubmitted once", got.State, got.RetryCount, got.Stderr)
				}
				return
			}
			if got.State != model.TaskStateFailed || got.Stderr != model.HostExecutorDenied {
				t.Fatalf("task = %s %q, want FAILED %q", got.State, got.Stderr, model.HostExecutorDenied)
			}
			if got.RetryCount != got.MaxRetries {
				t.Errorf("retry budget not exhausted: retry %d / max %d", got.RetryCount, got.MaxRetries)
			}
			if final := runToTerminal(t, sched, st, subID, 5); final.State != model.SubmissionStateFailed {
				t.Errorf("submission state = %s, want FAILED", final.State)
			}
		})
	}
}

// The web UI's resume/recompute re-queue goes through
// AttachRequeueCredentials, which refuses a server host executor task of a
// submitter who may not use it.
func TestAttachRequeueCredentials_HostExecutorPolicy(t *testing.T) {
	tests := []struct {
		name      string
		user      string
		exec      model.ExecutorType
		nilPolicy bool
		wantErr   bool
	}{
		{"plain user, local: refused", "mallory", model.ExecutorTypeLocal, false, true},
		{"service identity, local: refused", "model-router@service.gowe", model.ExecutorTypeLocal, false, true},
		{"admin, local: allowed", "root", model.ExecutorTypeLocal, false, false},
		{"anonymous, listed local: allowed", "anonymous", model.ExecutorTypeLocal, false, false},
		{"anonymous, unlisted apptainer: refused", "anonymous", model.ExecutorTypeApptainer, false, true},
		{"no policy: plain user, local allowed", "mallory", model.ExecutorTypeLocal, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sched, _ := testSetup(t)
			if !tt.nilPolicy {
				sched.SetHostExecutorPolicy(testHostPolicy)
			}
			task := &model.Task{ID: "task_requeue", ExecutorType: tt.exec}
			sub := &model.Submission{ID: "sub_requeue", SubmittedBy: tt.user}
			err := sched.AttachRequeueCredentials(context.Background(), task, sub)
			if tt.wantErr {
				if err == nil || err.Error() != model.HostExecutorDenied {
					t.Errorf("err = %v, want %q", err, model.HostExecutorDenied)
				}
				return
			}
			if err != nil {
				t.Errorf("err = %v, want nil", err)
			}
		})
	}
}
