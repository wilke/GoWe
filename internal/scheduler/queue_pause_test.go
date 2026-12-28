package scheduler

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/me/gowe/internal/executor"
	"github.com/me/gowe/internal/queuepause"
	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/pkg/model"
)

func setPause(t *testing.T, st store.Store, key, value string) {
	t.Helper()
	if err := st.SetServerSetting(context.Background(), key, value, "root"); err != nil {
		t.Fatal(err)
	}
}

func tickN(t *testing.T, sched *Loop, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if err := sched.Tick(context.Background()); err != nil {
			t.Fatalf("tick %d: %v", i+1, err)
		}
	}
}

// While the server or the step's group is paused and all workers are
// stopped, no step fails in the preflight, however long; a container step
// does not fall back to the default executor. After the resume the step
// fails only after the full number of deferrals.
func TestQueuePause_PreflightHolds(t *testing.T) {
	const ticks = 5
	for _, tt := range []struct {
		name, key, group, defaultExecutor string
		hints                             model.StepHints
		scatter                           bool
	}{
		{name: "server", key: queuepause.ServerKey, group: "gpu", defaultExecutor: "worker",
			hints: model.StepHints{DockerImage: "alpine", WorkerGroup: "gpu", RequiresGPU: true}},
		{name: "group", key: queuepause.GroupKey("gpu"), group: "gpu", defaultExecutor: "worker",
			hints: model.StepHints{WorkerGroup: "gpu", RequiredDatasets: []model.DatasetRequirement{{ID: "db", Mode: "prestage"}}}},
		{name: "default group", key: queuepause.GroupKey("default"), defaultExecutor: "worker",
			hints: model.StepHints{DockerImage: "alpine"}},
		{name: "container step without a default executor", key: queuepause.GroupKey("gpu"), group: "gpu",
			hints: model.StepHints{DockerImage: "alpine", WorkerGroup: "gpu"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sched, st := testSetup(t)
			sched.registry.Register(executor.NewWorkerExecutor(st, sched.logger))
			sched.SetHostExecutorPolicy(testHostPolicy)
			sched.config.DefaultExecutor = tt.defaultExecutor
			sched.config.PreflightDeferralTicks = ticks
			hints := tt.hints
			_, subID := createPipeline(t, st, []model.Step{{
				ID: "s", ToolInline: &model.Tool{ID: "t", Class: "CommandLineTool", BaseCommand: []string{"true"}}, Hints: &hints,
			}}, map[string]any{}, 0)
			state := func() model.StepInstanceState { return getStepInstancesByStep(t, st, subID)["s"].State }

			tickN(t, sched, ticks-1) // counted before the pause
			if tt.defaultExecutor == "" {
				// Without a pause this step runs on the server's default
				// executor (refused for this submitter).
				if got := state(); got != model.StepStateFailed {
					t.Fatalf("setup: step is %s, want FAILED on the host executor", got)
				}
				_, subID = createPipeline(t, st, []model.Step{{
					ID: "s", ToolInline: &model.Tool{ID: "t", Class: "CommandLineTool", BaseCommand: []string{"true"}}, Hints: &hints,
				}}, map[string]any{}, 0)
			}
			setPause(t, st, tt.key, "true")
			tickN(t, sched, 35)
			if got := state(); got != model.StepStateReady {
				t.Fatalf("paused: step is %s, want READY", got)
			}
			if tasks, _ := st.ListTasksBySubmission(context.Background(), subID); len(tasks) != 0 {
				t.Errorf("paused: %d tasks created", len(tasks))
			}
			if tt.defaultExecutor == "" {
				return
			}
			setPause(t, st, tt.key, "false")
			tickN(t, sched, ticks-1)
			if got := state(); got != model.StepStateReady {
				t.Fatalf("resumed, before the full window: step is %s, want READY", got)
			}
			tickN(t, sched, 1)
			if got := state(); got != model.StepStateFailed {
				t.Errorf("resumed, after the full window: step is %s, want FAILED", got)
			}
		})
	}
}

// A scatter step whose iterations fit no worker is held the same way.
func TestQueuePause_ScatterPreflightHolds(t *testing.T) {
	sched := preflightScheduler(t) // fails at the first deferral
	preflightFleet(t, sched, true)
	setPause(t, sched.store, queuepause.GroupKey("esviritu"), "true")
	subID := registerGraphWorkflow(t, sched.store, memExprScatterCWL, map[string]any{"rams": []any{1000, 64000}},
		map[string]string{"worker_group": "esviritu"}, "")
	tickN(t, sched, 5)
	if si := getStepInstancesByStep(t, sched.store, subID)["fan"]; si.State != model.StepStateReady {
		t.Fatalf("paused: step is %s %q, want READY", si.State, si.Error)
	}
	setPause(t, sched.store, queuepause.GroupKey("esviritu"), "false")
	tickN(t, sched, 1)
	if si := getStepInstancesByStep(t, sched.store, subID)["fan"]; si.State != model.StepStateFailed {
		t.Errorf("resumed: step is %s, want FAILED", si.State)
	}
}

// The pause of a single worker gives no protection: with that worker
// stopped the step fails as before.
func TestQueuePause_WorkerPauseDoesNotHoldPreflight(t *testing.T) {
	ctx := context.Background()
	sched, st := testSetup(t)
	sched.config.DefaultExecutor = "worker"
	sched.config.PreflightDeferralTicks = 3
	now := time.Now().UTC()
	w := &model.Worker{ID: "w1", Name: "w1", Group: "default", State: model.WorkerStateOnline, Runtime: model.RuntimeApptainer, LastSeen: now, RegisteredAt: now}
	if err := st.CreateWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetWorkerPaused(ctx, "w1", true, "root"); err != nil {
		t.Fatal(err)
	}
	w.State = model.WorkerStateOffline
	if err := st.UpdateWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
	_, subID := createPipeline(t, st, []model.Step{{
		ID: "s", ToolInline: &model.Tool{ID: "t", Class: "CommandLineTool", BaseCommand: []string{"true"}}, Hints: &model.StepHints{DockerImage: "alpine"},
	}}, map[string]any{}, 0)
	tickN(t, sched, 3)
	if si := getStepInstancesByStep(t, st, subID)["s"]; si.State != model.StepStateFailed {
		t.Errorf("step is %s, want FAILED", si.State)
	}
}

// A paused group's queued task is not failed as stuck and nothing is
// logged; after the resume it fails after the full threshold.
func TestQueuePause_StuckDetectorHolds(t *testing.T) {
	ctx := context.Background()
	sched, h, task := stuckLogSetup(t) // group g1, threshold 2, no worker
	sched.config.StuckTaskAction = "fail"
	detect := func(n int) {
		t.Helper()
		sched.cachedPause = nil
		detectTicks(t, sched, n)
	}
	state := func() model.TaskState {
		t.Helper()
		tk, err := sched.store.GetTask(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		return tk.State
	}
	detect(2) // one stale tick
	setPause(t, sched.store, queuepause.GroupKey("g1"), "true")
	before := len(h.records)
	detect(35)
	if got := state(); got != model.TaskStateQueued {
		t.Fatalf("paused: task is %s, want QUEUED", got)
	}
	if n := len(h.records) - before; n != 0 {
		t.Errorf("paused: %d log lines, want none", n)
	}
	setPause(t, sched.store, queuepause.GroupKey("g1"), "false")
	detect(1)
	if got := state(); got != model.TaskStateQueued {
		t.Fatalf("resumed, first tick: task is %s, want QUEUED", got)
	}
	detect(1)
	if got := state(); got != model.TaskStateFailed {
		t.Errorf("resumed, threshold reached: task is %s, want FAILED", got)
	}
}

// A paused worker has no free slot: its waiting tasks are not reported as
// "not being picked up".
func TestAnyFreeSlot_PausedWorker(t *testing.T) {
	w := &model.Worker{ID: "w", State: model.WorkerStateOnline}
	caps := &WorkerCapabilities{OnlineCount: 1, Workers: []*model.Worker{w}}
	if !anyFreeSlot(caps, &model.RuntimeHints{}, false, map[string]int{}) {
		t.Fatal("setup: an idle worker has no free slot")
	}
	w.Paused = true
	if anyFreeSlot(caps, &model.RuntimeHints{}, false, map[string]int{}) {
		t.Error("a paused worker counts as a free slot")
	}
}

// failingSettings is a store whose settings cannot be read.
type failingSettings struct{ store.Store }

func (failingSettings) ListServerSettings(context.Context, string) ([]model.ServerSetting, error) {
	return nil, context.DeadlineExceeded
}

func TestQueuePause_ReadErrorCountsAsPaused(t *testing.T) {
	sched, st := testSetup(t)
	sched.store = failingSettings{st}
	if !sched.pause().Covers("any") {
		t.Error("an unreadable switch does not count as paused")
	}
}

// A sub-workflow's child submission is created while new submissions are
// stopped.
func TestQueuePause_ChildSubmissionsGoOn(t *testing.T) {
	sched, st := testSetup(t)
	sched.config.PreflightDeferralTicks = 0
	sched.registry.Register(executor.NewWorkerExecutor(st, sched.logger))
	subID := registerGraphWorkflowAs(t, st, hostSubwfCWL, nil, "alice")
	setPause(t, st, queuepause.SubmissionsKey, "true")
	tickN(t, sched, 3)
	proxies := hintsByStep(t, sched, subID)["s"]
	if len(proxies) != 1 {
		t.Fatalf("proxy tasks = %+v", proxies)
	}
	if children, err := st.GetChildSubmissions(context.Background(), proxies[0].ID); err != nil || len(children) != 1 {
		t.Errorf("child submissions = %v, %v; want one", children, err)
	}
}

// A container step on a server without workers, whatever the preflight:
// during the pause it waits READY and no task is created, and after the
// resume it runs on the executor it would have used, not on the worker one.
func TestQueuePause_ContainerStepWaitsWithoutTask(t *testing.T) {
	for _, preflight := range []int{0, 30} {
		for _, scatter := range []bool{false, true} {
			t.Run(fmt.Sprintf("preflight=%d/scatter=%v", preflight, scatter), func(t *testing.T) {
				ctx := context.Background()
				sched, st := testSetup(t)
				sched.registry.Register(executor.NewWorkerExecutor(st, sched.logger))
				sched.config.PreflightDeferralTicks = preflight
				step := model.Step{
					ID:         "s",
					ToolInline: &model.Tool{ID: "t", Class: "CommandLineTool", BaseCommand: []string{"true"}},
					Hints:      &model.StepHints{DockerImage: "alpine"},
				}
				setPause(t, st, queuepause.ServerKey, "true")
				var subID string
				want := 1
				if scatter {
					want = 2
					subID = registerGraphWorkflow(t, st, containerScatterCWL, map[string]any{"xs": []any{"a", "b"}}, nil, "")
				} else {
					_, subID = createPipeline(t, st, []model.Step{step}, map[string]any{}, 0)
				}
				tickN(t, sched, 5)
				if si := getStepInstancesByStep(t, st, subID)["s"]; si.State != model.StepStateReady {
					t.Fatalf("paused: step is %s %q, want READY", si.State, si.Error)
				}
				if tasks, _ := st.ListTasksBySubmission(ctx, subID); len(tasks) != 0 {
					t.Fatalf("paused: %d tasks created", len(tasks))
				}
				setPause(t, st, queuepause.ServerKey, "false")
				tickN(t, sched, 1)
				tasks, err := st.ListTasksBySubmission(ctx, subID)
				if err != nil || len(tasks) != want {
					t.Fatalf("resumed: %d tasks, %v; want %d", len(tasks), err, want)
				}
				for _, tk := range tasks {
					if tk.ExecutorType != model.ExecutorTypeLocal {
						t.Errorf("resumed: task on executor %s, want local", tk.ExecutorType)
					}
				}
			})
		}
	}
}

// containerScatterCWL scatters a tool with a container image.
const containerScatterCWL = `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: ScatterFeatureRequirement
    inputs:
      xs: string[]
    outputs: []
    steps:
      s:
        run: "#tool"
        scatter: x
        in:
          x: xs
        out: []
  - id: tool
    class: CommandLineTool
    baseCommand: "true"
    requirements:
      DockerRequirement:
        dockerPull: alpine
    inputs:
      x: string
    outputs: []
`
