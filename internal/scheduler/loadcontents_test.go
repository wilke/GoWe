package scheduler

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/me/gowe/internal/loadcontents"
	"github.com/me/gowe/pkg/model"
)

// The scheduler applies loadContents to the files of a submitter who may not
// use a server host executor only below the roots it was given
// (SetLoadContentsRoots) and the submission's workspace stage directories.

const lcSecret = "lc-outside-secret-7f3a"

// lcFiles returns an allowed root holding in.txt ("inside-ok"), and a file
// outside it holding lcSecret.
func lcFiles(t *testing.T) (root, inside, outside string) {
	t.Helper()
	root = t.TempDir()
	inside = filepath.Join(root, "in.txt")
	if err := os.WriteFile(inside, []byte("inside-ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside = filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte(lcSecret), 0o644); err != nil {
		t.Fatal(err)
	}
	return root, inside, outside
}

func lcFile(path string) map[string]any {
	return map[string]any{"class": "File", "location": "file://" + path, "path": path}
}

// lcSched is a scheduler wired like the server's: host executor policy
// (testHostPolicy: "root" admin, anonymous may use local) and roots.
func lcSched(t *testing.T, roots ...string) *Loop {
	t.Helper()
	sched, _ := testSetup(t)
	sched.config.MaxRetries = 0
	sched.SetHostExecutorPolicy(testHostPolicy)
	sched.SetLoadContentsRoots(roots)
	return sched
}

// assertNoSecret checks that lcSecret appears nowhere in the submission, its
// step instances or its tasks.
func assertNoSecret(t *testing.T, sched *Loop, subID string) {
	t.Helper()
	ctx := context.Background()
	var all []any
	sub, err := sched.store.GetSubmission(ctx, subID)
	if err != nil {
		t.Fatal(err)
	}
	all = append(all, sub)
	sis, err := sched.store.ListStepsBySubmission(ctx, subID)
	if err != nil {
		t.Fatal(err)
	}
	all = append(all, sis)
	tasks, err := sched.store.ListTasksBySubmission(ctx, subID)
	if err != nil {
		t.Fatal(err)
	}
	all = append(all, tasks)
	data, err := json.Marshal(all)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), lcSecret) {
		t.Errorf("the outside file's content reached the submission's data: %s", data)
	}
}

// lcExprCWL: an ExpressionTool whose own input declares loadContents.
const lcExprCWL = `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: InlineJavascriptRequirement
    inputs:
      f: File
    outputs:
      out:
        type: string
        outputSource: s/out
    steps:
      s:
        run: "#expr"
        in:
          f: f
        out: [out]
  - id: expr
    class: ExpressionTool
    requirements:
      - class: InlineJavascriptRequirement
    inputs:
      f:
        type: File
        loadContents: true
    outputs:
      out: string
    expression: "${return {'out': inputs.f.contents};}"
`

func TestLoadContents_ExpressionToolInput(t *testing.T) {
	root, inside, outside := lcFiles(t)
	link := filepath.Join(root, "link.txt")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name     string
		user     string
		path     string
		wantOut  string // "" = step FAILED
		wantSafe bool   // lcSecret must appear nowhere
	}{
		{"outside a root: step fails", "mallory", outside, "", true},
		{"symlink in a root to outside: step fails", "mallory", link, "", true},
		{"below a root: read", "mallory", inside, "inside-ok", true},
		{"admin: any file, as before", "root", outside, lcSecret, false},
		{"anonymous allowed the local executor: any file, as before", "anonymous", outside, lcSecret, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sched := lcSched(t, root)
			subID := registerGraphWorkflowInputsAs(t, sched.store, lcExprCWL,
				map[string]any{"f": lcFile(tt.path)}, nil, tt.user)
			runToTerminal(t, sched, sched.store, subID, 5)
			si := getStepInstancesByStep(t, sched.store, subID)["s"]
			if tt.wantOut == "" {
				if si.State != model.StepStateFailed || !strings.Contains(si.Error, loadcontents.ErrNotPermitted.Error()) {
					t.Errorf("step = %s %q, want FAILED naming %q", si.State, si.Error, loadcontents.ErrNotPermitted)
				}
			} else if si.State != model.StepStateCompleted || si.Outputs["out"] != tt.wantOut {
				t.Errorf("step = %s %q outputs %v, want COMPLETED out=%q", si.State, si.Error, si.Outputs, tt.wantOut)
			}
			if tt.wantSafe {
				assertNoSecret(t, sched, subID)
			}
		})
	}
}

// lcWorkflowInputCWL: workflow-level loadContents feeding a worker tool.
const lcWorkflowInputCWL = `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    inputs:
      f:
        type: File
        loadContents: true
    outputs: []
    steps:
      s:
        run: "#cat-tool"
        in:
          f: f
        out: [out]
  - id: cat-tool
    class: CommandLineTool
    baseCommand: cat
    inputs:
      f:
        type: File
        inputBinding:
          position: 1
    outputs:
      out:
        type: string
`

// A workflow input's loadContents on a file outside the roots is not applied
// by the server: the worker task gets the File without contents (its tool
// loads contents itself where it declares loadContents).
func TestLoadContents_WorkflowInput(t *testing.T) {
	root, inside, outside := lcFiles(t)
	for _, tc := range []struct {
		name, path   string
		wantContents any
	}{
		{"outside a root: no contents", outside, nil},
		{"below a root: contents", inside, "inside-ok"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sched := lcSched(t, root)
			queueOnlyWorkerExecutor(sched, sched.store)
			subID := registerGraphWorkflowInputsAs(t, sched.store, lcWorkflowInputCWL,
				map[string]any{"f": lcFile(tc.path)}, nil, "mallory")
			if err := sched.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			tasks := hintsByStep(t, sched, subID)["s"]
			if len(tasks) != 1 {
				si := getStepInstancesByStep(t, sched.store, subID)["s"]
				t.Fatalf("tasks = %d (step %s %q), want 1", len(tasks), si.State, si.Error)
			}
			f, _ := tasks[0].Job["f"].(map[string]any)
			if f == nil || f["contents"] != tc.wantContents {
				t.Errorf("job f = %v, want contents %v", tasks[0].Job["f"], tc.wantContents)
			}
			assertNoSecret(t, sched, subID)
		})
	}
}

// lcStepValueFromCWL: step-input loadContents used by the input's valueFrom.
const lcStepValueFromCWL = `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: StepInputExpressionRequirement
      - class: InlineJavascriptRequirement
    inputs:
      f: File
    outputs: []
    steps:
      s:
        run: "#echo-tool"
        in:
          msg:
            source: f
            loadContents: true
            valueFrom: $(self.contents)
        out: [out]
  - id: echo-tool
    class: CommandLineTool
    baseCommand: echo
    inputs:
      msg:
        type: string
        inputBinding:
          position: 1
    outputs:
      out:
        type: string
`

func TestLoadContents_StepInputValueFrom(t *testing.T) {
	root, inside, outside := lcFiles(t)

	t.Run("outside a root: step fails, no task", func(t *testing.T) {
		sched := lcSched(t, root)
		queueOnlyWorkerExecutor(sched, sched.store)
		subID := registerGraphWorkflowInputsAs(t, sched.store, lcStepValueFromCWL,
			map[string]any{"f": lcFile(outside)}, nil, "mallory")
		if err := sched.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		si := getStepInstancesByStep(t, sched.store, subID)["s"]
		if si.State != model.StepStateFailed || !strings.Contains(si.Error, loadcontents.ErrNotPermitted.Error()) {
			t.Errorf("step = %s %q, want FAILED naming %q", si.State, si.Error, loadcontents.ErrNotPermitted)
		}
		if tasks := hintsByStep(t, sched, subID)["s"]; len(tasks) != 0 {
			t.Errorf("tasks = %d, want none", len(tasks))
		}
		assertNoSecret(t, sched, subID)
	})
	t.Run("below a root: valueFrom sees the contents", func(t *testing.T) {
		sched := lcSched(t, root)
		queueOnlyWorkerExecutor(sched, sched.store)
		subID := registerGraphWorkflowInputsAs(t, sched.store, lcStepValueFromCWL,
			map[string]any{"f": lcFile(inside)}, nil, "mallory")
		if err := sched.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		tasks := hintsByStep(t, sched, subID)["s"]
		if len(tasks) != 1 || tasks[0].Job["msg"] != "inside-ok" {
			si := getStepInstancesByStep(t, sched.store, subID)["s"]
			t.Fatalf("tasks = %+v (step %s %q), want one task with msg inside-ok", tasks, si.State, si.Error)
		}
	})
}

// lcStepOutputCWL: step mk outputs a File naming any path (as a tool's
// cwl.output.json can); step s applies step-input loadContents to it and
// is an ExpressionTool, evaluated on the server.
const lcStepOutputCWL = `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: InlineJavascriptRequirement
    inputs:
      p: string
    outputs: []
    steps:
      mk:
        run: "#mk"
        in:
          p: p
        out: [o]
      s:
        run: "#use"
        in:
          f:
            source: mk/o
            loadContents: true
        out: [out]
  - id: mk
    class: ExpressionTool
    requirements:
      - class: InlineJavascriptRequirement
    inputs:
      p: string
    outputs:
      o: File
    expression: "${return {'o': {'class': 'File', 'path': inputs.p, 'location': 'file://' + inputs.p}};}"
  - id: use
    class: ExpressionTool
    requirements:
      - class: InlineJavascriptRequirement
    inputs:
      f: File
    outputs:
      out: string
    expression: "${return {'out': inputs.f.contents};}"
`

func TestLoadContents_StepOutputFile(t *testing.T) {
	root, inside, outside := lcFiles(t)
	for _, tc := range []struct {
		name, path string
		wantOut    string // "" = step s FAILED
	}{
		{"outside a root: step fails", outside, ""},
		{"below a root: read", inside, "inside-ok"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sched := lcSched(t, root)
			subID := registerGraphWorkflowInputsAs(t, sched.store, lcStepOutputCWL,
				map[string]any{"p": tc.path}, nil, "mallory")
			runToTerminal(t, sched, sched.store, subID, 6)
			si := getStepInstancesByStep(t, sched.store, subID)["s"]
			if tc.wantOut == "" {
				if si.State != model.StepStateFailed || !strings.Contains(si.Error, loadcontents.ErrNotPermitted.Error()) {
					t.Errorf("step = %s %q, want FAILED naming %q", si.State, si.Error, loadcontents.ErrNotPermitted)
				}
			} else if si.State != model.StepStateCompleted || si.Outputs["out"] != tc.wantOut {
				t.Errorf("step = %s %q outputs %v, want COMPLETED out=%q", si.State, si.Error, si.Outputs, tc.wantOut)
			}
			assertNoSecret(t, sched, subID)
		})
	}
}

// With server-side workspace staging, the stage directories of the
// submission and of its ancestors are roots; another submission's is not.
func TestLoadContentsPolicy_WorkspaceStageRoots(t *testing.T) {
	ctx := context.Background()
	sched := lcSched(t)
	sched.SetWorkspaceStager(unreachableStager())
	st := sched.store

	parentID := registerGraphWorkflowInputsAs(t, st, hostExprCWL, nil, nil, "mallory")
	parent, err := st.GetSubmission(ctx, parentID)
	if err != nil {
		t.Fatal(err)
	}
	proxy := &model.Task{ID: "task_lc_proxy", SubmissionID: parentID, StepID: "s", State: model.TaskStateRunning}
	if err := st.CreateTask(ctx, proxy); err != nil {
		t.Fatal(err)
	}
	child := &model.Submission{ID: "sub_lc_child", SubmittedBy: "mallory", ParentTaskID: proxy.ID}

	write := func(subID string) string {
		dir := wsStageDir(subID)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
		p := filepath.Join(dir, "staged.txt")
		if err := os.WriteFile(p, []byte("staged-"+subID), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	parentFile := write(parentID)
	childFile := write(child.ID)
	otherFile := write("sub_lc_other")

	files := sched.loadContentsPolicy(ctx, child)
	for _, p := range []string{parentFile, childFile} {
		if _, err := files.Read(p); err != nil {
			t.Errorf("Read(%s) = %v, want allowed", p, err)
		}
	}
	if _, err := files.Read(otherFile); err == nil {
		t.Errorf("another submission's stage directory must not be readable")
	}
	if _, err := sched.loadContentsPolicy(ctx, parent).Read(childFile); err == nil {
		t.Errorf("a child's stage directory must not be readable for its parent")
	}
}
