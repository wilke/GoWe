package scheduler

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/pkg/cwl"
	"github.com/me/gowe/pkg/model"
)

const (
	fetchDataNode = "3c1c6f0e-8a52-4c1e-9f0a-3d5e7b9c1a20"
	fetchDataSHA  = "a528d9390e1f2a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f80910000"
)

// fetchDataset is the fetch entry of fetchCWL as the scheduler builds it,
// on host.
func fetchDataset(host string) model.DatasetRequirement {
	return model.DatasetRequirement{ID: "weights", Mode: model.DatasetModeFetch, Source: "shock://" + host + "/node/" + fetchDataNode,
		Host: host, NodeID: fetchDataNode, SHA256: fetchDataSHA, SizeBytes: 25500000000, Format: model.ArtifactFormatSquashFS,
		Path: "/models/hub", ImageSrc: "/"}
}

// fetchCWL is a one-step workflow (step s) whose tool runs python.sif with
// a fetch dataset on host and a prestage dataset under its hints; extra is
// inserted under the tool's hints, wfReqs under the workflow's requirements.
func fetchCWL(host, extra, wfReqs string) string {
	return `cwlVersion: v1.2
$namespaces:
  gowe: https://github.com/wilke/GoWe#
$graph:
  - id: tool
    class: CommandLineTool
    baseCommand: ["true"]
    requirements:
      DockerRequirement:
        dockerPull: python.sif
    hints:
      gowe:ResourceData:
        datasets:
          - id: ref
            mode: prestage
          - id: weights
            mode: fetch
            source: "shock://` + host + `/node/` + fetchDataNode + `"
            sha256: ` + fetchDataSHA + `
            size_bytes: 25500000000
            format: squashfs
            path: /models/hub
` + extra + `    inputs: []
    outputs: []
  - id: main
    class: Workflow
    requirements:
      InlineJavascriptRequirement: {}
` + wfReqs + `    inputs: []
    outputs: []
    steps:
      s:
        run: "#tool"
        in: []
        out: []
`
}

// A step whose tool has a fetch dataset gets a QUEUED worker task carrying
// its other datasets, then the fetch dataset, the artifact host and
// needs_squashfs, whatever the default executor and with no worker online
// (no preflight deferral): it waits for a worker that can fetch it. A
// workflow-level gowe:ResourceData under requirements does not change it.
func TestFetchDatasetStep_WorkerTask(t *testing.T) {
	for _, tc := range []struct{ name, def, wfReqs string }{
		{"default executor", "", ""},
		{"default executor local", "local", ""},
		{"workflow-level ResourceData", "worker", "      gowe:ResourceData:\n        datasets:\n          - id: other\n            mode: prestage\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			sched, st := newServiceSched(t)
			sched.config.DefaultExecutor = tc.def
			sched.config.PreflightDeferralTicks = 1
			subID := registerGraphWorkflowInputsAs(t, st, fetchCWL(storageTestHost, "", tc.wfReqs), map[string]any{}, nil, "alice")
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
			h := task.RuntimeHints
			want := []model.DatasetRequirement{{ID: "ref", Mode: "prestage"}, fetchDataset(storageTestHost)}
			if h == nil || len(h.RequiredDatasets) != 2 || h.RequiredDatasets[0].ID != "ref" || h.RequiredDatasets[0].Mode != "prestage" ||
				h.RequiredDatasets[1] != want[1] {
				t.Fatalf("datasets = %+v, want %+v", h, want)
			}
			if h.ArtifactHost != storageTestHost || !h.NeedsSquashFS || h.Image != nil {
				t.Errorf("artifact host %q needs_squashfs %v image %v, want %q true nil", h.ArtifactHost, h.NeedsSquashFS, h.Image, storageTestHost)
			}
		})
	}
}

// Every scatter task, and a sub-workflow's child step, of a tool with a
// fetch dataset gets a QUEUED worker task with needs_squashfs, the artifact
// host and the datasets (each task its own copy: cloneRuntimeHints,
// TestCloneRuntimeHints_RequiredDatasets).
func TestFetchDatasetStep_ScatterAndChildSteps(t *testing.T) {
	tool := `  - id: tool
    class: CommandLineTool
    baseCommand: ["true"]
    requirements:
      DockerRequirement:
        dockerPull: python.sif
    hints:
      gowe:ResourceData:
        datasets:
          - id: weights
            mode: fetch
            source: "shock://` + storageTestHost + `/node/` + fetchDataNode + `"
            sha256: ` + fetchDataSHA + `
            size_bytes: 25500000000
            format: squashfs
            path: /models/hub
    inputs:
      x: string
    outputs: []
`
	head := "cwlVersion: v1.2\n$namespaces:\n  gowe: https://github.com/wilke/GoWe#\n$graph:\n" + tool
	scatterCWL := head + `  - id: main
    class: Workflow
    requirements:
      ScatterFeatureRequirement: {}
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
`
	subwfCWL := head + `  - id: sub
    class: Workflow
    inputs:
      x: string
    outputs: []
    steps:
      inner:
        run: "#tool"
        in:
          x: x
        out: []
  - id: main
    class: Workflow
    requirements:
      SubworkflowFeatureRequirement: {}
    inputs:
      x: string
    outputs: []
    steps:
      s:
        run: "#sub"
        in:
          x: x
        out: []
`
	want := fetchDataset(storageTestHost)
	checkTasks := func(t *testing.T, tasks []*model.Task, n int) {
		t.Helper()
		if len(tasks) != n {
			t.Fatalf("tasks = %d (%+v), want %d", len(tasks), tasks, n)
		}
		for _, task := range tasks {
			h := task.RuntimeHints
			if task.ExecutorType != model.ExecutorTypeWorker || task.State != model.TaskStateQueued {
				t.Errorf("task %s = %s %s, want a QUEUED worker task", task.ID, task.ExecutorType, task.State)
			}
			if h == nil || !h.NeedsSquashFS || h.ArtifactHost != storageTestHost || len(h.RequiredDatasets) != 1 || h.RequiredDatasets[0] != want {
				t.Fatalf("task %s hints = %+v, want needs_squashfs, host %q and %+v", task.ID, h, storageTestHost, want)
			}
		}
	}
	newSched := func(t *testing.T) (*Loop, store.Store) {
		sched, st := newServiceSched(t)
		sched.config.DefaultExecutor = "local"
		sched.config.PreflightDeferralTicks = 1
		return sched, st
	}
	tick := func(t *testing.T, sched *Loop, n int) {
		for i := 0; i < n; i++ {
			if err := sched.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
	}

	t.Run("scatter", func(t *testing.T) {
		sched, st := newSched(t)
		subID := registerGraphWorkflowInputsAs(t, st, scatterCWL, map[string]any{"xs": []any{"a", "b", "c"}}, nil, "alice")
		tick(t, sched, 3)
		checkTasks(t, hintsByStep(t, sched, subID)["s"], 3)
	})
	t.Run("sub-workflow child step", func(t *testing.T) {
		sched, st := newSched(t)
		subID := registerGraphWorkflowInputsAs(t, st, subwfCWL, map[string]any{"x": "a"}, nil, "alice")
		tick(t, sched, 5)
		proxies := hintsByStep(t, sched, subID)["s"]
		if len(proxies) != 1 || proxies[0].ExecutorType != model.ExecutorTypeSubworkflow {
			t.Fatalf("proxy tasks = %+v, want one subworkflow proxy", proxies)
		}
		children, err := st.GetChildSubmissions(context.Background(), proxies[0].ID)
		if err != nil || len(children) != 1 {
			t.Fatalf("child submissions = %v, %v; want one", children, err)
		}
		checkTasks(t, hintsByStep(t, sched, children[0].ID)["inner"], 1)
	})
}

// The fetch datasets of the final merged tool must be the tool's own: a job
// gowe:ResourceData replacing them fails the step before a task exists;
// so does a forced executor other than worker or an executor hint other
// than worker / container.
func TestFetchDatasetStep_Fails(t *testing.T) {
	// The tool's datasets under requirements, where a job requirement of
	// the same class replaces them.
	underReqs := strings.Replace(fetchCWL(storageTestHost, "", ""), "        dockerPull: python.sif\n    hints:\n", "        dockerPull: python.sif\n", 1)
	jobRD := func(entry map[string]any) map[string]any {
		return map[string]any{"cwl:requirements": []any{map[string]any{"class": "gowe:ResourceData", "datasets": []any{entry}}}}
	}
	tests := []struct {
		name, cwl, force, extra, wantErr string
		inputs                           map[string]any
	}{
		{name: "job requirement replaces the datasets", cwl: underReqs, wantErr: "differ from those of the tool as registered",
			inputs: jobRD(map[string]any{"id": "ref", "mode": "cache"})},
		{name: "job requirement adds a fetch dataset", wantErr: "both hints and requirements",
			inputs: jobRD(map[string]any{"id": "w2", "mode": "fetch", "source": "shock://" + storageTestHost + "/node/" + storageTestNode,
				"sha256": shockImgSHA, "size_bytes": 1, "format": "squashfs", "path": "/models/x"})},
		{name: "forced local", force: "local", wantErr: `the server forces executor "local"`},
		{name: "hint local", extra: "      gowe:Execution:\n        executor: local\n", wantErr: `gowe:Execution.executor is "local"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sched, st := newServiceSched(t)
			sched.config.ForceExecutor = tt.force
			inputs := tt.inputs
			if inputs == nil {
				inputs = map[string]any{}
			}
			doc := tt.cwl
			if doc == "" {
				doc = fetchCWL(storageTestHost, tt.extra, "")
			}
			subID := registerGraphWorkflowInputsAs(t, st, doc, inputs, nil, "alice")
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

// Credentials of a task with a fetch dataset: a user's task gets its token
// (the worker fetches with it); a service identity's batch task gets the
// storage credential when the dataset is on storage_host, else fails
// before dispatch naming the dataset, and fails without a storage token; a
// service identity's service with a fetch dataset gets the storage
// credential when the dataset is on storage_host and is refused otherwise
// or without a storage token.
func TestDispatch_FetchDatasetCredentials(t *testing.T) {
	serviceCWL := func(host string) string {
		return `cwlVersion: v1.2
$namespaces:
  gowe: https://github.com/wilke/GoWe#
$graph:
  - id: srv
    class: CommandLineTool
    baseCommand: [serve]
    inputs:
      port:
        type: int
    outputs: []
    requirements:
      DockerRequirement:
        dockerPull: vllm.sif
    hints:
      gowe:Execution:
        worker_group: llm
      gowe:Service:
        port_input: port
      gowe:ResourceData:
        datasets:
          - id: weights
            mode: fetch
            source: "shock://` + host + `/node/` + fetchDataNode + `"
            sha256: ` + fetchDataSHA + `
            size_bytes: 1024
            format: squashfs
            path: /models/hub
  - id: main
    class: Workflow
    inputs:
      port: int
    outputs: []
    steps:
      s:
        run: "#srv"
        in:
          port: port
        out: []
`
	}
	withPort := func(s *model.Submission) { s.Inputs = map[string]any{"port": 8000} }
	tests := []struct {
		name     string
		cwl      string
		mods     []func(*model.Submission)
		wantErr  string
		wantCred bool
		wantTok  bool
	}{
		{name: "user batch task", cwl: fetchCWL(storageTestHost, "", ""), wantTok: true},
		{name: "service identity batch task on the storage host", cwl: fetchCWL(storageTestHost, "", ""),
			mods: []func(*model.Submission){serviceSubmission(storageTestToken)}, wantCred: true},
		{name: "service identity batch task on another host", cwl: fetchCWL("other.example.org", "", ""),
			mods: []func(*model.Submission){serviceSubmission(storageTestToken)}, wantErr: `fetch dataset "weights" is on Shock host "other.example.org"`},
		{name: "service identity batch task without a storage token", cwl: fetchCWL(storageTestHost, "", ""),
			mods: []func(*model.Submission){serviceSubmission("")}, wantErr: model.StorageCredentialMissing},
		{name: "service identity service with a storage token", cwl: serviceCWL(storageTestHost),
			mods: []func(*model.Submission){withPort, serviceSubmission(storageTestToken)}, wantCred: true},
		{name: "service identity service, dataset on another host", cwl: serviceCWL("other.example.org"),
			mods: []func(*model.Submission){withPort, serviceSubmission(storageTestToken)}, wantErr: model.ServiceStorageCredentialRefused},
		{name: "service identity service without a storage token", cwl: serviceCWL(storageTestHost),
			mods: []func(*model.Submission){withPort, serviceSubmission("")}, wantErr: model.ServiceShockImageRefused},
		{name: "user service", cwl: serviceCWL(storageTestHost), mods: []func(*model.Submission){withPort}, wantTok: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newCredEnv(t, tt.cwl, nil, "", tt.mods...)
			task := e.run(t)
			if tt.wantErr != "" {
				if task.State != model.TaskStateFailed || !strings.Contains(task.Stderr, tt.wantErr) {
					t.Fatalf("state = %s, stderr = %q; want FAILED with %q", task.State, task.Stderr, tt.wantErr)
				}
				if storageCred(task) != "" || hasCredential(task) {
					t.Errorf("a refused task carries a credential: %+v", task.RuntimeHints)
				}
				return
			}
			if task.State != model.TaskStateQueued {
				t.Fatalf("state = %s, stderr = %q; want QUEUED", task.State, task.Stderr)
			}
			if got := storageCred(task) == storageTestToken && storageCredHost(task) == storageTestHost; got != tt.wantCred {
				t.Errorf("storage credential attached = %v, want %v", got, tt.wantCred)
			}
			if got := hasCredential(task); got != tt.wantTok {
				t.Errorf("user token attached = %v, want %v", got, tt.wantTok)
			}
		})
	}
}

// A worker task with a fetch dataset needs the token for at least an hour
// (taskUsesShock), like any task that stages through Shock.
func TestCheckTokenLifetime_FetchDataset(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	task := &model.Task{ExecutorType: model.ExecutorTypeWorker, RuntimeHints: &model.RuntimeHints{
		RequiredDatasets: []model.DatasetRequirement{fetchDataset(storageTestHost)},
		StagerOverrides:  &model.StagerOverrides{HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: credTestToken}},
	}}
	if err := checkTokenLifetime(task, &model.Submission{TokenExpiry: now.Add(30 * time.Minute)}, now); err == nil || !strings.Contains(err.Error(), "less than 1 hour") {
		t.Fatalf("checkTokenLifetime = %v, want the 1 hour refusal", err)
	}
	if !taskNeedsStagingToken(task, nil) {
		t.Error("taskNeedsStagingToken = false for a worker task with a fetch dataset")
	}
}

// A tool that requests the user's token never has a fetch dataset: the
// registration refuses it, and the token grant refuses a merged tool that
// has both.
func TestFetchDatasetStep_TokenInjectionDenied(t *testing.T) {
	sched, _ := newServiceSched(t)
	task := &model.Task{
		ID:           "task_1",
		ExecutorType: model.ExecutorTypeWorker,
		Tool: map[string]any{
			"class": "CommandLineTool", "baseCommand": []any{"true"},
			"requirements": map[string]any{"DockerRequirement": map[string]any{"dockerPull": "python.sif"}},
			"hints":        map[string]any{"gowe:Execution": map[string]any{"inject_bvbrc_token": true}},
			"inputs":       []any{}, "outputs": []any{},
		},
		RuntimeHints: &model.RuntimeHints{RequiredDatasets: []model.DatasetRequirement{fetchDataset(storageTestHost)}},
	}
	sub := &model.Submission{ID: "sub_1", WorkflowName: "w", SubmittedBy: "alice"}
	err := sched.applyTokenGrant(context.Background(), task, &model.Step{ID: "s"}, &model.Workflow{ID: "wf_1"}, sub)
	if err == nil || !strings.Contains(err.Error(), "fetch dataset") {
		t.Fatalf("applyTokenGrant = %v, want the fetch dataset denial", err)
	}
}

// cloneRuntimeHints copies the datasets: a task never shares the
// template's slice.
func TestCloneRuntimeHints_RequiredDatasets(t *testing.T) {
	h := &model.RuntimeHints{RequiredDatasets: []model.DatasetRequirement{{ID: "a", Mode: "cache"}}}
	cp := cloneRuntimeHints(h)
	cp.RequiredDatasets[0].ID = "b"
	if h.RequiredDatasets[0].ID != "a" {
		t.Error("clone shares the datasets")
	}
}

// The scheduler's other dataset parsers skip fetch entries (any case):
// they never become cache datasets.
func TestExtractRuntimeHints_SkipFetchEntries(t *testing.T) {
	rd := map[string]any{"gowe:ResourceData": map[string]any{"datasets": []any{
		map[string]any{"id": "w", "mode": " Fetch ", "path": "/models/hub"},
		map[string]any{"id": "ref", "mode": "prestage"},
	}}}
	want := []model.DatasetRequirement{{ID: "ref", Mode: "prestage"}}
	if got := extractRuntimeHints(map[string]any{"hints": rd}).RequiredDatasets; len(got) != 1 || got[0] != want[0] {
		t.Errorf("extractRuntimeHints datasets = %+v, want %+v", got, want)
	}
	if got := extractRuntimeHintsFromCWLTool(&cwl.CommandLineTool{Hints: rd}).RequiredDatasets; len(got) != 1 || got[0] != want[0] {
		t.Errorf("extractRuntimeHintsFromCWLTool datasets = %+v, want %+v", got, want)
	}
}

// canMatchTask: a task with a fetch dataset matches only a worker that can
// fetch squashfs from its host (the fast path does not skip it); an older
// fetching worker (formats not reported: sif only) does not; the reason
// names the host.
func TestCanMatchTask_FetchDataset(t *testing.T) {
	sq := func(group string, hosts ...string) *model.Worker {
		w := shockFetcher(group, hosts...)
		w.ArtifactFormats = []string{"sif", "squashfs"}
		return w
	}
	hints := &model.RuntimeHints{ArtifactHost: storageTestHost, NeedsSquashFS: true}
	grouped := &model.RuntimeHints{WorkerGroup: "g", ArtifactHost: storageTestHost, NeedsSquashFS: true}
	tests := []struct {
		name  string
		caps  *WorkerCapabilities
		hints *model.RuntimeHints
		want  bool
	}{
		{"squashfs worker of the host", hostToolsCaps(sq("", storageTestHost)), hints, true},
		{"older fetching worker (sif only)", hostToolsCaps(shockFetcher("", storageTestHost)), hints, false},
		{"squashfs worker of another host", hostToolsCaps(sq("", "other.example.org")), hints, false},
		{"not reported", hostToolsCaps(hostToolsW("", nil)), hints, false},
		{"squashfs worker only in another group", hostToolsCaps(sq("other", storageTestHost), hostToolsW("g", nil)), grouped, false},
		{"squashfs worker in the group", hostToolsCaps(sq("g", storageTestHost)), grouped, true},
		{"fetch dataset without the flag, older worker", hostToolsCaps(shockFetcher("", storageTestHost)),
			&model.RuntimeHints{RequiredDatasets: []model.DatasetRequirement{fetchDataset(storageTestHost)}}, false},
		{"fetch dataset without the flag, squashfs worker", hostToolsCaps(sq("", storageTestHost)),
			&model.RuntimeHints{RequiredDatasets: []model.DatasetRequirement{fetchDataset(storageTestHost)}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ok, reason := canMatchTask(tt.caps, tt.hints, false)
			if ok != tt.want {
				t.Fatalf("canMatchTask = %v (%s), want %v", ok, reason, tt.want)
			}
			if !ok && !strings.Contains(reason, `can fetch squashfs data from Shock host "`+storageTestHost+`"`) {
				t.Errorf("reason %q does not name the host", reason)
			}
		})
	}
}

// The stuck-detection key carries the fetch host and gives it back.
func TestRequirementKeyForTask_FetchDataset(t *testing.T) {
	task := &model.Task{Tool: map[string]any{"class": "CommandLineTool"}, RuntimeHints: &model.RuntimeHints{
		RequiredDatasets: []model.DatasetRequirement{fetchDataset(storageTestHost)}, ArtifactHost: storageTestHost, NeedsSquashFS: true}}
	key := requirementKeyForTask(task)
	if key.FetchHost != storageTestHost || key.PrestageIDs != "" {
		t.Fatalf("key = %+v, want FetchHost %q and no prestage ids", key, storageTestHost)
	}
	if h := hintsFromRequirementKey(key); !h.NeedsSquashFS || h.ArtifactHost != storageTestHost {
		t.Fatalf("hints from key = %+v, want the fetch host", h)
	}
	if !strings.Contains(buildStuckTaskError(key, "r", &WorkerCapabilities{}, 1), "squashfs_fetch_from="+storageTestHost) {
		t.Error("stuck error does not name the fetch host")
	}
	if requirementKeyForTask(&model.Task{RuntimeHints: &model.RuntimeHints{ArtifactHost: storageTestHost}}).FetchHost != "" {
		t.Error("a task without a fetch dataset has a fetch host in its key")
	}
}
