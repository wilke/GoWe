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

// sfWorkerCWL: workflow-level secondaryFiles on a File and on a scattered
// File array, feeding worker tools.
const sfWorkerCWL = `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: ScatterFeatureRequirement
    inputs:
      f:
        type: File
        secondaryFiles: [.fai, {pattern: .gzi, required: false}]
      fs:
        type: File[]
        secondaryFiles: [.fai]
    outputs: []
    steps:
      s:
        run: "#cat-tool"
        in:
          f: f
        out: [out]
      sc:
        run: "#cat-tool"
        scatter: f
        in:
          f: fs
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

// Companions the server may not look up are left to the worker: the task
// lists the workflow input's patterns (by step input name) and the job
// carries none. Below a root the server resolves them and lists nothing.
func TestWorkflowSecondaryFiles_LeftToWorker(t *testing.T) {
	root, inside, outside := lcFiles(t)
	for _, p := range []string{inside, outside} {
		if err := os.WriteFile(p+".fai", []byte(lcSecret), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name      string
		path      string
		wantHint  bool
		wantInJob bool
	}{
		{"outside a root: left to the worker", outside, true, false},
		{"below a root: resolved by the server", inside, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sched := lcSched(t, root)
			queueOnlyWorkerExecutor(sched, sched.store)
			subID := registerGraphWorkflowInputsAs(t, sched.store, sfWorkerCWL,
				map[string]any{"f": lcFile(tc.path), "fs": []any{lcFile(tc.path), lcFile(tc.path)}}, nil, "mallory")
			if err := sched.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			byStep := hintsByStep(t, sched, subID)
			if len(byStep["s"]) != 1 || len(byStep["sc"]) != 2 {
				t.Fatalf("tasks: s=%d sc=%d, want 1 and 2", len(byStep["s"]), len(byStep["sc"]))
			}
			for _, task := range append(byStep["s"], byStep["sc"]...) {
				f, _ := task.Job["f"].(map[string]any)
				_, inJob := f["secondaryFiles"]
				if inJob != tc.wantInJob {
					t.Errorf("task %s job f = %v, want secondaryFiles in the job: %v", task.ID, f, tc.wantInJob)
				}
				var got []model.SecondaryFilesInput
				if task.RuntimeHints != nil {
					got = task.RuntimeHints.SecondaryFilesInputs
				}
				if !tc.wantHint {
					if len(got) != 0 {
						t.Errorf("task %s SecondaryFilesInputs = %+v, want none", task.ID, got)
					}
					continue
				}
				if len(got) != 1 || got[0].Input != "f" || len(got[0].Patterns) == 0 || got[0].Patterns[0].Pattern != ".fai" {
					t.Errorf("task %s SecondaryFilesInputs = %+v, want f with .fai", task.ID, got)
				}
				if task.StepID == "s" && (len(got) != 1 || len(got[0].Patterns) != 2 || got[0].Patterns[1].Required != false) {
					t.Errorf("task %s: patterns = %+v, want .fai and optional .gzi", task.ID, got)
				}
			}
			if tc.wantHint {
				assertNoSecret(t, sched, subID)
			}
		})
	}
}

// lcWorkerListingCWL: a worker tool that lists its Directory input.
const lcWorkerListingCWL = `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    inputs:
      d: Directory
    outputs: []
    steps:
      s:
        run: "#ls-tool"
        in:
          d: d
        out: [out]
  - id: ls-tool
    class: CommandLineTool
    requirements:
      - class: LoadListingRequirement
        loadListing: deep_listing
    baseCommand: ls
    inputs:
      d:
        type: Directory
        loadListing: shallow_listing
        inputBinding:
          position: 1
    outputs:
      out:
        type: string
`

// The server builds no listing for a worker tool: a Directory it may not
// list reaches the worker task without any listing (the worker lists it).
func TestWorkerToolListing_NotBuiltOnServer(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, lcSecret), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	sched := lcSched(t, t.TempDir())
	queueOnlyWorkerExecutor(sched, sched.store)
	subID := registerGraphWorkflowInputsAs(t, sched.store, lcWorkerListingCWL,
		map[string]any{"d": map[string]any{"class": "Directory", "location": "file://" + outside, "path": outside}}, nil, "mallory")
	if err := sched.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	tasks := hintsByStep(t, sched, subID)["s"]
	if len(tasks) != 1 {
		si := getStepInstancesByStep(t, sched.store, subID)["s"]
		t.Fatalf("tasks = %d (step %s %q), want 1", len(tasks), si.State, si.Error)
	}
	if _, ok := tasks[0].Job["d"].(map[string]any)["listing"]; ok {
		t.Errorf("job d = %v, want no listing (built by the worker)", tasks[0].Job["d"])
	}
	assertNoSecret(t, sched, subID)
}

// refExprCWL: an ExpressionTool reading a file's contents and listing a
// directory, with a gowe:ResourceData hint naming the directory.
const refExprCWL = `
cwlVersion: v1.2
$namespaces:
  gowe: https://github.com/wilke/GoWe#
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: InlineJavascriptRequirement
    inputs:
      f: File
      d: Directory
    outputs:
      out:
        type: string
        outputSource: s/out
    steps:
      s:
        run: "#expr"
        in:
          f: f
          d: d
        out: [out]
  - id: expr
    class: ExpressionTool
    hints:
      gowe:ResourceData:
        datasets:
          - id: genomes
            path: REFDIR
            mode: prestage
    requirements:
      - class: InlineJavascriptRequirement
      - class: LoadListingRequirement
        loadListing: shallow_listing
    inputs:
      f:
        type: File
        loadContents: true
      d: Directory
    outputs:
      out: string
    expression: "${return {'out': inputs.f.contents + ':' + inputs.d.listing.length};}"
`

// Server-side expression steps of a submitter without the local executor
// read and list reference data only below a reference directory: a
// gowe:ResourceData path grants nothing. Reference directories hold for
// every submitter, anonymous included, and stay confined (a symlink out of
// one is not followed). As for every root, what lies below a reference
// directory is readable, not the directory itself.
func TestReferenceDirs_ServerSideReads(t *testing.T) {
	refRoot := t.TempDir()
	refs := filepath.Join(refRoot, "genomes")
	if err := os.Mkdir(refs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(refs, "ref.txt"), []byte("ref-ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, outside := lcFiles(t)
	if err := os.Symlink(outside, filepath.Join(refs, "escape.txt")); err != nil {
		t.Fatal(err)
	}
	cwlDoc := strings.ReplaceAll(refExprCWL, "REFDIR", refs)
	dir := map[string]any{"class": "Directory", "location": "file://" + refs, "path": refs}
	tests := []struct {
		name    string
		user    string
		refDirs []string
		file    string
		wantOut string // "" = step FAILED
	}{
		{"no reference dirs: the ResourceData path is not readable", "mallory", nil, "ref.txt", ""},
		{"reference dir: read and listed", "mallory", []string{refRoot}, "ref.txt", "ref-ok:2"},
		{"reference dir, service identity", "router@service.gowe", []string{refRoot}, "ref.txt", "ref-ok:2"},
		{"reference dir: symlink out of it not followed", "mallory", []string{refRoot}, "escape.txt", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sched := lcSched(t)
			sched.SetReferenceDirs(tt.refDirs)
			subID := registerGraphWorkflowInputsAs(t, sched.store, cwlDoc,
				map[string]any{"f": lcFile(filepath.Join(refs, tt.file)), "d": dir}, nil, tt.user)
			runToTerminal(t, sched, sched.store, subID, 5)
			si := getStepInstancesByStep(t, sched.store, subID)["s"]
			if tt.wantOut == "" {
				if si.State != model.StepStateFailed {
					t.Errorf("step = %s %q, want FAILED", si.State, si.Error)
				}
			} else if si.State != model.StepStateCompleted || si.Outputs["out"] != tt.wantOut {
				t.Errorf("step = %s %q outputs %v, want COMPLETED out=%q", si.State, si.Error, si.Outputs, tt.wantOut)
			}
			assertNoSecret(t, sched, subID)
		})
	}
}

// Reference data is not an output: a Workspace delivery of a file below a
// reference directory is refused for every submitter, admins included.
func TestRefusedOutputs_ReferenceDir(t *testing.T) {
	refs := t.TempDir()
	p := filepath.Join(refs, "ref.fa")
	if err := os.WriteFile(p, []byte(">x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outputs := map[string]any{"o": lcFile(p)}
	msg := refusedOutputs(outputs, serverfs.Unrestricted(), false, []string{refs})
	if !strings.Contains(msg, "reference data is not an output") {
		t.Errorf("msg = %q, want the reference data refusal", msg)
	}
	if msg := refusedOutputs(outputs, serverfs.Unrestricted(), false, nil); msg != "" {
		t.Errorf("without reference dirs: msg = %q, want none", msg)
	}
}

// A sub-workflow step passes the patterns the server could not apply on:
// the child's worker task lists them under its own input name.
func TestWorkflowSecondaryFiles_SubWorkflowConsumer(t *testing.T) {
	root, _, outside := lcFiles(t)
	if err := os.WriteFile(outside+".fai", []byte(lcSecret), 0o644); err != nil {
		t.Fatal(err)
	}
	cwlDoc := strings.Replace(lcSubwfCWL, "        loadContents: true\n", "        secondaryFiles: [.fai]\n", 1)
	sched := lcSched(t, root)
	queueOnlyWorkerExecutor(sched, sched.store)
	ctx := context.Background()
	subID := registerGraphWorkflowInputsAs(t, sched.store, cwlDoc,
		map[string]any{"f": lcFile(outside)}, nil, "mallory")
	var child *model.Submission
	for i := 0; i < 4 && child == nil; i++ {
		if err := sched.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		for _, proxy := range hintsByStep(t, sched, subID)["s"] {
			if kids, err := sched.store.GetChildSubmissions(ctx, proxy.ID); err == nil && len(kids) == 1 {
				child = kids[0]
			}
		}
	}
	if child == nil {
		si := getStepInstancesByStep(t, sched.store, subID)["s"]
		t.Fatalf("no child submission (step %s %q)", si.State, si.Error)
	}
	var cat []*model.Task
	for i := 0; i < 4 && len(cat) == 0; i++ {
		if err := sched.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		cat = hintsByStep(t, sched, child.ID)["cat"]
	}
	if len(cat) != 1 {
		t.Fatalf("child tasks = %d, want 1", len(cat))
	}
	var got []model.SecondaryFilesInput
	if cat[0].RuntimeHints != nil {
		got = cat[0].RuntimeHints.SecondaryFilesInputs
	}
	if len(got) != 1 || got[0].Input != "f" || len(got[0].Patterns) != 1 || got[0].Patterns[0].Pattern != ".fai" {
		t.Errorf("child task SecondaryFilesInputs = %+v, want f with .fai", got)
	}
	assertNoSecret(t, sched, subID)
	assertNoSecret(t, sched, child.ID)
}
