package scheduler

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/me/gowe/internal/loadcontents"
	"github.com/me/gowe/internal/serverfs"
	"github.com/me/gowe/pkg/model"
)

// assertNoMark checks that the mark appears nowhere in the submission, its
// step instances (outputs) or its tasks (Job, Inputs, Outputs).
func assertNoMark(t *testing.T, sched *Loop, subID string) {
	t.Helper()
	ctx := context.Background()
	sub, err := sched.store.GetSubmission(ctx, subID)
	if err != nil {
		t.Fatal(err)
	}
	sis, err := sched.store.ListStepsBySubmission(ctx, subID)
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := sched.store.ListTasksBySubmission(ctx, subID)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal([]any{sub, sis, tasks})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), loadcontents.UnavailableKey) {
		t.Errorf("the mark is stored: %s", data)
	}
}

// lcScatterCWL: a scattered worker step whose iterations read a workflow
// input with loadContents; the second iteration is skipped by its when.
const lcScatterCWL = `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: ScatterFeatureRequirement
      - class: InlineJavascriptRequirement
    inputs:
      f:
        type: File
        loadContents: true
      n: int[]
    outputs: []
    steps:
      s:
        run: "#cat-tool"
        scatter: n
        when: $(inputs.n == 1)
        in:
          f: f
          n: n
        out: []
  - id: cat-tool
    class: CommandLineTool
    baseCommand: cat
    inputs:
      f: File
      n: int
    outputs: []
`

// No created task stores the mark, in Job or in Inputs: the single
// CommandLineTool task (whose Inputs are resolved after its Job), scatter
// iteration tasks and when-skipped ones. The input is listed for the worker
// where it runs.
func TestMarks_NotStoredOnTasks(t *testing.T) {
	root, _, outside := lcFiles(t)
	for _, tc := range []struct {
		name   string
		doc    string
		inputs map[string]any
		want   int // tasks listing f
	}{
		{"single", lcWorkflowInputCWL, map[string]any{"f": lcFile(outside)}, 1},
		{"scatter with a when-skipped iteration", lcScatterCWL, map[string]any{"f": lcFile(outside), "n": []any{1, 2}}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sched := lcSched(t, root)
			queueOnlyWorkerExecutor(sched, sched.store)
			subID := registerGraphWorkflowInputsAs(t, sched.store, tc.doc, tc.inputs, nil, "mallory")
			if err := sched.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			tasks := hintsByStep(t, sched, subID)["s"]
			if len(tasks) == 0 {
				si := getStepInstancesByStep(t, sched.store, subID)["s"]
				t.Fatalf("no task (step %s %q)", si.State, si.Error)
			}
			listed := 0
			for _, task := range tasks {
				if task.RuntimeHints != nil && slices.Equal(task.RuntimeHints.LoadContentsInputs, []string{"f"}) {
					listed++
				}
			}
			if listed != tc.want {
				t.Errorf("tasks listing f = %d, want %d", listed, tc.want)
			}
			assertNoMark(t, sched, subID)
			assertNoSecret(t, sched, subID)
		})
	}
}

// lcPassOnCWL: an ExpressionTool loads (or cannot load) a File and passes
// it on; one consumer has no loadContents, the other has it at the step
// input.
const lcPassOnCWL = `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: InlineJavascriptRequirement
    inputs:
      f: File
    outputs: []
    steps:
      e:
        run: "#pass"
        in:
          f: f
        out: [out]
      plain:
        run: "#cat-tool"
        in:
          f: e/out
        out: []
      loading:
        run: "#cat-tool"
        in:
          f:
            source: e/out
            loadContents: true
        out: []
  - id: pass
    class: ExpressionTool
    requirements:
      - class: InlineJavascriptRequirement
    inputs:
      f:
        type: File
        loadContents: true
    outputs:
      out: File
    expression: "${return {'out': inputs.f};}"
  - id: cat-tool
    class: CommandLineTool
    baseCommand: cat
    inputs:
      f: File
    outputs: []
`

// A File passed on by an ExpressionTool is recorded without the mark and
// judged again by each consumer: one without loadContents does not list
// it for the worker, one with it does.
func TestMarks_PassedOnJudgedAgain(t *testing.T) {
	root, _, outside := lcFiles(t)
	sched := lcSched(t, root)
	queueOnlyWorkerExecutor(sched, sched.store)
	subID := registerGraphWorkflowInputsAs(t, sched.store, lcPassOnCWL,
		map[string]any{"f": lcFile(outside)}, nil, "mallory")
	byStep := map[string][]*model.Task{}
	for i := 0; i < 4 && (len(byStep["plain"]) == 0 || len(byStep["loading"]) == 0); i++ {
		if err := sched.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		byStep = hintsByStep(t, sched, subID)
	}
	if len(byStep["plain"]) != 1 || len(byStep["loading"]) != 1 {
		t.Fatalf("tasks = %v", byStep)
	}
	if h := byStep["plain"][0].RuntimeHints; h != nil && len(h.LoadContentsInputs) != 0 {
		t.Errorf("plain consumer lists %v, want nothing", h.LoadContentsInputs)
	}
	if got := byStep["loading"][0].RuntimeHints.LoadContentsInputs; !slices.Equal(got, []string{"f"}) {
		t.Errorf("loading consumer lists %v, want [f]", got)
	}
	assertNoMark(t, sched, subID)
	assertNoSecret(t, sched, subID)
}

// A mark taken from outside (submitted inputs, a step default) is dropped:
// nothing is listed for the worker and nothing is stored with it.
func TestMarks_FromOutsideNotTrusted(t *testing.T) {
	root, _, outside := lcFiles(t)
	doc := `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    inputs:
      f: File
    outputs: []
    steps:
      s:
        run: "#cat-tool"
        in:
          f: f
          g:
            default: {class: File, path: ` + outside + `, "` + loadcontents.UnavailableKey + `": true}
        out: []
  - id: cat-tool
    class: CommandLineTool
    baseCommand: cat
    inputs:
      f: File
      g: File
    outputs: []
`
	sched := lcSched(t, root)
	queueOnlyWorkerExecutor(sched, sched.store)
	forged := lcFile(outside)
	forged[loadcontents.UnavailableKey] = true
	subID := registerGraphWorkflowInputsAs(t, sched.store, doc, map[string]any{"f": forged}, nil, "mallory")
	if err := sched.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	tasks := hintsByStep(t, sched, subID)["s"]
	if len(tasks) != 1 {
		si := getStepInstancesByStep(t, sched.store, subID)["s"]
		t.Fatalf("tasks = %d (step %s %q), want 1", len(tasks), si.State, si.Error)
	}
	if h := tasks[0].RuntimeHints; h != nil && len(h.LoadContentsInputs) != 0 {
		t.Errorf("LoadContentsInputs = %v, want none", h.LoadContentsInputs)
	}
	data, _ := json.Marshal(tasks[0])
	if strings.Contains(string(data), loadcontents.UnavailableKey) {
		t.Errorf("task stores the mark: %s", data)
	}
}

// A non-scatter when sees step-level loadContents: the contents of a file
// the server may read, and a failure for one it may not.
func TestWhen_StepLevelLoadContents(t *testing.T) {
	root, inside, outside := lcFiles(t)
	doc := `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: InlineJavascriptRequirement
    inputs:
      f: File
    outputs: []
    steps:
      s:
        run: "#cat-tool"
        when: $(inputs.f.contents == "inside-ok")
        in:
          f:
            source: f
            loadContents: true
        out: []
  - id: cat-tool
    class: CommandLineTool
    baseCommand: cat
    inputs:
      f: File
    outputs: []
`
	for _, tc := range []struct {
		name, path string
		wantTask   bool
	}{
		{"below a root: contents seen", inside, true},
		{"outside: the step fails", outside, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sched := lcSched(t, root)
			queueOnlyWorkerExecutor(sched, sched.store)
			subID := registerGraphWorkflowInputsAs(t, sched.store, doc, map[string]any{"f": lcFile(tc.path)}, nil, "mallory")
			if err := sched.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			si := getStepInstancesByStep(t, sched.store, subID)["s"]
			tasks := hintsByStep(t, sched, subID)["s"]
			if tc.wantTask && len(tasks) != 1 {
				t.Errorf("tasks = %d (step %s %q), want 1", len(tasks), si.State, si.Error)
			}
			if !tc.wantTask && (si.State != model.StepStateFailed || !strings.HasSuffix(si.Error, lcUnavailable)) {
				t.Errorf("step = %s %q, want FAILED with the refusal", si.State, si.Error)
			}
			assertNoSecret(t, sched, subID)
		})
	}
}

// A non-scatter when over a step input with loadContents fails the step for
// a file over the limit instead of seeing truncated contents.
func TestWhen_StepLevelLoadContentsOverLimit(t *testing.T) {
	root, _, _ := lcFiles(t)
	big := filepath.Join(root, "big.txt")
	if err := os.WriteFile(big, []byte(strings.Repeat("x", loadcontents.MaxSize+1)), 0o644); err != nil {
		t.Fatal(err)
	}
	doc := `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: InlineJavascriptRequirement
    inputs:
      f: File
    outputs: []
    steps:
      s:
        run: "#cat-tool"
        when: $(inputs.f.contents.length > 0)
        in:
          f:
            source: f
            loadContents: true
        out: []
  - id: cat-tool
    class: CommandLineTool
    baseCommand: cat
    inputs:
      f: File
    outputs: []
`
	sched := lcSched(t, root)
	queueOnlyWorkerExecutor(sched, sched.store)
	subID := registerGraphWorkflowInputsAs(t, sched.store, doc, map[string]any{"f": lcFile(big)}, nil, "mallory")
	if err := sched.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	si := getStepInstancesByStep(t, sched.store, subID)["s"]
	if si.State != model.StepStateFailed || !strings.Contains(si.Error, loadcontents.ErrTooLarge.Error()) {
		t.Errorf("step = %s %q, want FAILED over the limit", si.State, si.Error)
	}
	if n := len(hintsByStep(t, sched, subID)["s"]); n != 0 {
		t.Errorf("tasks = %d, want 0", n)
	}
}

const lcScatterValueFromCWL = `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: ScatterFeatureRequirement
      - class: StepInputExpressionRequirement
      - class: InlineJavascriptRequirement
    inputs:
      fs:
        type: File[]
        loadContents: true
    outputs: []
    steps:
      s:
        run: "#cat-tool"
        scatter: f
        in:
          f:
            source: fs
            valueFrom: VALUEFROM
          n:
            source: fs
            valueFrom: $(self.length)
        out: []
  - id: cat-tool
    class: CommandLineTool
    baseCommand: cat
    inputs:
      f: File
      n: int
    outputs: []
`

// Scatter valueFrom sees a File whose contents the server did not load as
// the other evaluations do: an expression not reading the contents works,
// and only the iteration holding that File lists it for the worker; one
// reading them fails the step.
func TestMarks_ScatterValueFrom(t *testing.T) {
	root, inside, outside := lcFiles(t)
	inputs := map[string]any{"fs": []any{lcFile(inside), lcFile(outside)}}
	t.Run("not reading contents: mixed iterations", func(t *testing.T) {
		sched := lcSched(t, root)
		queueOnlyWorkerExecutor(sched, sched.store)
		doc := strings.Replace(lcScatterValueFromCWL, "VALUEFROM", "$(self)", 1)
		subID := registerGraphWorkflowInputsAs(t, sched.store, doc, inputs, nil, "mallory")
		if err := sched.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		tasks := hintsByStep(t, sched, subID)["s"]
		if len(tasks) != 2 {
			si := getStepInstancesByStep(t, sched.store, subID)["s"]
			t.Fatalf("tasks = %d (step %s %q), want 2", len(tasks), si.State, si.Error)
		}
		var loaded, listed int
		for _, task := range tasks {
			f, _ := task.Job["f"].(map[string]any)
			if f["contents"] == "inside-ok" {
				loaded++
			}
			if task.RuntimeHints != nil && slices.Equal(task.RuntimeHints.LoadContentsInputs, []string{"f"}) {
				listed++
				if _, has := f["contents"]; has {
					t.Errorf("listed task has contents: %v", f)
				}
			}
			if n, ok := task.Job["n"].(int64); ok && n != 2 {
				t.Errorf("n = %v, want 2", task.Job["n"])
			}
		}
		if loaded != 1 || listed != 1 {
			t.Errorf("loaded = %d, listed = %d; want 1 and 1", loaded, listed)
		}
		assertNoMark(t, sched, subID)
		assertNoSecret(t, sched, subID)
	})
	t.Run("reading contents: the step fails", func(t *testing.T) {
		sched := lcSched(t, root)
		queueOnlyWorkerExecutor(sched, sched.store)
		doc := strings.Replace(lcScatterValueFromCWL, "VALUEFROM", `"$(self.contents.length > 0 ? self : null)"`, 1)
		subID := registerGraphWorkflowInputsAs(t, sched.store, doc, inputs, nil, "mallory")
		if err := sched.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		si := getStepInstancesByStep(t, sched.store, subID)["s"]
		if si.State != model.StepStateFailed || !strings.HasSuffix(si.Error, lcUnavailable) {
			t.Errorf("step = %s %q, want FAILED with the refusal", si.State, si.Error)
		}
		if n := len(hintsByStep(t, sched, subID)["s"]); n != 0 {
			t.Errorf("tasks = %d, want 0", n)
		}
		assertNoSecret(t, sched, subID)
	})
}

// A cyclic expression result fails the step, also with a File whose
// contents the server did not load in the step (the evaluations then run
// guarded and the results are searched for marks): a valueFrom, a scatter
// valueFrom and an ExpressionTool.
func TestMarks_CyclicResultFailsStep(t *testing.T) {
	root, inside, outside := lcFiles(t)
	const cyclic = `'${ var o = {}; o.s = o; o.f = inputs.f; return o; }'`
	doc := func(scatter bool, run string) string {
		sc, xType := "", "Any?"
		fIn, fType := "f", "File"
		if scatter {
			sc = "\n        scatter: f"
			fType = "File[]"
		}
		return `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: ScatterFeatureRequirement
      - class: StepInputExpressionRequirement
      - class: InlineJavascriptRequirement
    inputs:
      f:
        type: ` + fType + `
        loadContents: true
    outputs: []
    steps:
      s:
        run: "#` + run + `"` + sc + `
        in:
          f: ` + fIn + `
          x:
            valueFrom: ` + cyclic + `
        out: []
  - id: tool
    class: CommandLineTool
    baseCommand: cat
    inputs:
      f: File
      x: ` + xType + `
    outputs: []
  - id: expr
    class: ExpressionTool
    requirements:
      - class: InlineJavascriptRequirement
    inputs:
      f: File
      x: Any?
    outputs:
      out: Any
    expression: ` + strings.Replace(cyclic, "return o;", `return {"out": o};`, 1) + `
`
	}
	for _, tc := range []struct {
		name    string
		doc     string
		inputs  map[string]any
		fromVal bool
	}{
		{"valueFrom", doc(false, "tool"), map[string]any{"f": lcFile(outside)}, true},
		{"scatter valueFrom", doc(true, "tool"), map[string]any{"f": []any{lcFile(inside), lcFile(outside)}}, true},
		{"expression tool", strings.Replace(doc(false, "expr"), "valueFrom: "+cyclic, "valueFrom: $(1)", 1), map[string]any{"f": lcFile(outside)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sched := lcSched(t, root)
			queueOnlyWorkerExecutor(sched, sched.store)
			subID := registerGraphWorkflowInputsAs(t, sched.store, tc.doc, tc.inputs, nil, "mallory")
			got := runToTerminal(t, sched, sched.store, subID, 5)
			si := getStepInstancesByStep(t, sched.store, subID)["s"]
			if got.State != model.SubmissionStateFailed || si.State != model.StepStateFailed || !strings.Contains(si.Error, "cyclic") {
				t.Errorf("submission %s, step %s %q; want both FAILED naming the cycle", got.State, si.State, si.Error)
			}
			assertNoSecret(t, sched, subID)
		})
	}
}

// ResolveTaskInputs writes a step default's file literal into the
// submission's private literal directory, not a shared one.
func TestResolveTaskInputs_DefaultLiteralPrivateDir(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	task := &model.Task{ID: "task_lit", SubmissionID: "sub_lit_default"}
	step := &model.Step{ID: "s", In: []model.StepInput{{ID: "lit",
		Default: map[string]any{"class": "File", "basename": "l.txt", "contents": "hello"}}}}
	if err := ResolveTaskInputs(task, step, map[string]any{}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	lit, _ := task.Inputs["lit"].(map[string]any)
	p, _ := lit["path"].(string)
	if want := serverfs.LiteralRoot("sub_lit_default") + string(filepath.Separator); !strings.HasPrefix(p, want) {
		t.Errorf("literal path = %q, want below %s", p, want)
	}
}

// A mark made by an expression (a valueFrom result) on an input without
// loadContents is dropped: never listed for the worker, never stored.
func TestMarks_ExpressionResultNotTrusted(t *testing.T) {
	root, _, outside := lcFiles(t)
	doc := `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: InlineJavascriptRequirement
      - class: StepInputExpressionRequirement
    inputs:
      f: File
    outputs: []
    steps:
      s:
        run: "#cat-tool"
        in:
          f:
            source: f
            valueFrom: '${ return {"class": "File", "path": self.path, "` + loadcontents.UnavailableKey + `": true}; }'
        out: []
  - id: cat-tool
    class: CommandLineTool
    baseCommand: cat
    inputs:
      f: File
    outputs: []
`
	sched := lcSched(t, root)
	queueOnlyWorkerExecutor(sched, sched.store)
	subID := registerGraphWorkflowInputsAs(t, sched.store, doc, map[string]any{"f": lcFile(outside)}, nil, "mallory")
	if err := sched.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	tasks := hintsByStep(t, sched, subID)["s"]
	if len(tasks) != 1 {
		si := getStepInstancesByStep(t, sched.store, subID)["s"]
		t.Fatalf("tasks = %d (step %s %q), want 1", len(tasks), si.State, si.Error)
	}
	if h := tasks[0].RuntimeHints; h != nil && len(h.LoadContentsInputs) != 0 {
		t.Errorf("LoadContentsInputs = %v, want none", h.LoadContentsInputs)
	}
	assertNoMark(t, sched, subID)
}
