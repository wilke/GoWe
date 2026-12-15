package scheduler

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/me/gowe/internal/serverfs"
	"github.com/me/gowe/pkg/model"
)

const sfOneInputCWL = `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    inputs:
      f:
        type: File
        secondaryFiles: [.fai]
    outputs: {}
    steps: {}
`

// Only a refused local path leaves companions to the worker: a remote
// primary (staged alone on the worker) is not listed, as before.
func TestWorkflowSecondaryFiles_RemotePrimaryNotListed(t *testing.T) {
	root, _, outside := lcFiles(t)
	wf := &model.Workflow{RawCWL: sfOneInputCWL}
	files := serverfs.Confined(root)
	for _, tc := range []struct {
		location string
		want     bool
	}{
		{"ws:///user@bvbrc/home/ref.fa", false},
		{"https://example.org/ref.fa", false},
		{"http://example.org/ref.fa", false},
		{"s3://bucket/ref.fa", false},
		{"shock://shock.example.org/node/abc", false},
		{"file://" + outside, true},
	} {
		t.Run(tc.location, func(t *testing.T) {
			f := map[string]any{"class": "File", "location": tc.location}
			_, refused := ResolveWorkflowSecondaryFiles(wf, map[string]any{"f": f}, "", files, nil)
			if got := len(refused) == 1; got != tc.want {
				t.Errorf("listed = %v (%+v), want %v", got, refused, tc.want)
			}
			// An array mixing a remote file with a refused local one is not
			// listed either.
			arr := []any{map[string]any{"class": "File", "location": tc.location}, lcFile(outside)}
			_, refused = ResolveWorkflowSecondaryFiles(&model.Workflow{RawCWL: strings.Replace(sfOneInputCWL, "type: File", "type: File[]", 1)},
				map[string]any{"f": arr}, "", files, nil)
			if got := len(refused) == 1; got != tc.want {
				t.Errorf("array: listed = %v (%+v), want %v", got, refused, tc.want)
			}
		})
	}
}

// sfStepShapesCWL: step inputs fed by a refused workflow input other than
// unchanged.
const sfStepShapesCWL = `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: StepInputExpressionRequirement
      - class: InlineJavascriptRequirement
      - class: MultipleInputFeatureRequirement
    inputs:
      a:
        type: File
        secondaryFiles: [.fai]
      b: File
    outputs: []
    steps:
      plain:
        run: "#cat-tool"
        in:
          f: a
        out: [out]
      merged:
        run: "#cat-many"
        in:
          f:
            source: [a, b]
            linkMerge: merge_flattened
        out: [out]
      picked:
        run: "#cat-tool"
        in:
          f:
            source: [a, b]
            pickValue: first_non_null
        out: [out]
      transformed:
        run: "#cat-tool"
        in:
          f:
            source: a
            valueFrom: $(inputs.f)
        out: [out]
      nested:
        run: "#cat-many"
        in:
          f:
            source: a
            linkMerge: merge_nested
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
  - id: cat-many
    class: CommandLineTool
    baseCommand: cat
    inputs:
      f:
        type: File[]
        inputBinding:
          position: 1
    outputs:
      out:
        type: string
`

// A workflow input's patterns are listed only for a step input that
// passes it on unchanged (one source, no valueFrom, pickValue or
// linkMerge): the worker never applies them to other files.
func TestWorkflowSecondaryFiles_OnlyUnchangedStepInput(t *testing.T) {
	root, _, outside := lcFiles(t)
	other := filepath.Join(filepath.Dir(outside), "other.txt")
	if err := os.WriteFile(other, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	sched := lcSched(t, root)
	queueOnlyWorkerExecutor(sched, sched.store)
	subID := registerGraphWorkflowInputsAs(t, sched.store, sfStepShapesCWL,
		map[string]any{"a": lcFile(outside), "b": lcFile(other)}, nil, "mallory")
	if err := sched.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	byStep := hintsByStep(t, sched, subID)
	for step, want := range map[string]bool{"plain": true, "merged": false, "picked": false, "transformed": false, "nested": false} {
		tasks := byStep[step]
		if len(tasks) != 1 {
			si := getStepInstancesByStep(t, sched.store, subID)[step]
			t.Errorf("%s: tasks = %d (step %s %q), want 1", step, len(tasks), si.State, si.Error)
			continue
		}
		var got []model.SecondaryFilesInput
		if h := tasks[0].RuntimeHints; h != nil {
			got = h.SecondaryFilesInputs
		}
		if (len(got) > 0) != want {
			t.Errorf("%s: SecondaryFilesInputs = %+v, want listed %v", step, got, want)
		}
	}
}

// Record-field entries are not carried into a child submission, whose
// input may be declared differently; top-level entries are.
func TestInheritedSecondaryFiles_NoRecordFields(t *testing.T) {
	ctx := context.Background()
	sched := lcSched(t)
	st := sched.store
	parentID := registerGraphWorkflowInputsAs(t, st, sfOneInputCWL, nil, nil, "mallory")
	proxy := &model.Task{ID: "task_sf_proxy", SubmissionID: parentID, StepID: "s", State: model.TaskStateRunning,
		RuntimeHints: &model.RuntimeHints{SecondaryFilesInputs: []model.SecondaryFilesInput{
			{Input: "f", Patterns: []model.SecondaryFilePattern{{Pattern: ".fai"}}},
			{Input: "r", Field: "ref", Patterns: []model.SecondaryFilePattern{{Pattern: ".fai"}}},
		}}}
	if err := st.CreateTask(ctx, proxy); err != nil {
		t.Fatal(err)
	}
	got := sched.inheritedSecondaryFiles(ctx, &model.Submission{ID: "sub_sf_child", ParentTaskID: proxy.ID})
	if len(got) != 1 || got[0].Input != "f" || got[0].Field != "" {
		t.Errorf("inherited = %+v, want only f", got)
	}
}
