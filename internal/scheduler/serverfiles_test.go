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

// The scheduler applies loadContents to the files of a submitter who may not
// use a server host executor only below the roots it was given
// (SetServerFileRoots) and the submission's workspace stage directories.

const lcSecret = "lc-outside-secret-7f3a"

// lcUnavailable ends the error of a step whose server-side expression read
// the contents of a file the server may not read.
const lcUnavailable = "are not available to the server"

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
	sched.SetServerFileRoots(roots)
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
				if si.State != model.StepStateFailed || !strings.Contains(si.Error, lcUnavailable) {
					t.Errorf("step = %s %q, want FAILED naming %q", si.State, si.Error, lcUnavailable)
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
		wantHint     []string
	}{
		{"outside a root: no contents, left to the worker", outside, nil, []string{"f"}},
		{"below a root: contents", inside, "inside-ok", nil},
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
			if got := tasks[0].RuntimeHints.LoadContentsInputs; !slices.Equal(got, tc.wantHint) {
				t.Errorf("LoadContentsInputs = %v, want %v", got, tc.wantHint)
			}
			if _, ok := tasks[0].Tool["inputs"].(map[string]any)["f"].(map[string]any)["loadContents"]; ok {
				t.Error("the tool document was changed (loadContents added)")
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
		if si.State != model.StepStateFailed || !strings.Contains(si.Error, lcUnavailable) {
			t.Errorf("step = %s %q, want FAILED naming %q", si.State, si.Error, lcUnavailable)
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
				if si.State != model.StepStateFailed || !strings.Contains(si.Error, lcUnavailable) {
					t.Errorf("step = %s %q, want FAILED naming %q", si.State, si.Error, lcUnavailable)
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

	t.Setenv("TMPDIR", t.TempDir())
	if err := serverfs.EnsurePrivateDir(serverfs.WSStageParent()); err != nil {
		t.Fatal(err)
	}
	write := func(subID string) string {
		dir := serverfs.WSStageDir(subID)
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

	files := sched.serverFilePolicy(ctx, child)
	for _, p := range []string{parentFile, childFile} {
		if _, err := files.ReadLimited(p, 100); err != nil {
			t.Errorf("Read(%s) = %v, want allowed", p, err)
		}
	}
	if _, err := files.ReadLimited(otherFile, 100); err == nil {
		t.Errorf("another submission's stage directory must not be readable")
	}
	if _, err := sched.serverFilePolicy(ctx, parent).ReadLimited(childFile, 100); err == nil {
		t.Errorf("a child's stage directory must not be readable for its parent")
	}
}

// A stage or output parent directory that is not the server's own private
// directory is never used: not as a root, not to write into.
func TestCheckPrivateDir(t *testing.T) {
	base := t.TempDir()
	open := filepath.Join(base, "open")
	if err := os.Mkdir(open, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := serverfs.CheckPrivateDir(open); err != nil {
		t.Fatalf("own directory: %v", err)
	}
	if info, _ := os.Stat(open); info.Mode().Perm() != 0o700 {
		t.Errorf("mode = %v, want 0700", info.Mode().Perm())
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(open, link); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{link, file, filepath.Join(base, "missing")} {
		if err := serverfs.CheckPrivateDir(p); err == nil {
			t.Errorf("serverfs.CheckPrivateDir(%s) = nil, want refusal", p)
		}
	}
	if err := serverfs.EnsurePrivateDir(link); err == nil {
		t.Error("serverfs.EnsurePrivateDir(symlink) = nil, want refusal")
	}
	if os.Geteuid() != 0 {
		// A directory of another account (only root can create one here):
		// "/" stands in for it.
		if err := serverfs.CheckPrivateDir("/"); err == nil {
			t.Error("serverfs.CheckPrivateDir(/) = nil, want refusal (not owned by this account)")
		}
	}
}

// Pre-staging refuses a stage parent that is a symlink (pre-created by
// someone else): nothing is written through it and the pre-stage fails;
// such a parent is not a root either.
func TestPrestage_RefusesForeignStageParent(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(tmp, "gowe-ws-stage")); err != nil {
		t.Fatal(err)
	}
	l, st := testSetup(t)
	l.SetHostExecutorPolicy(testHostPolicy)
	l.SetWorkspaceStager(unreachableStager())
	ctx := context.Background()
	subID := wsInputSubmission(t, st)
	for i := 0; i < prestageFailThreshold; i++ {
		if err := l.prestageWorkspaceInputs(ctx, map[string]bool{}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.GetSubmission(ctx, subID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != model.SubmissionStateFailed || got.Error == nil || !strings.Contains(got.Error.Message, "stage directory") {
		t.Errorf("submission = %s %+v, want FAILED naming the stage directory", got.State, got.Error)
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Errorf("files were written through the foreign parent: %v", entries)
	}
	p := l.serverFilePolicy(ctx, got)
	staged := filepath.Join(elsewhere, subID, "x")
	if err := os.MkdirAll(filepath.Dir(staged), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staged, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ReadLimited(filepath.Join(serverfs.WSStageDir(subID), "x"), 10); err != serverfs.ErrNotPermitted {
		t.Errorf("read through a foreign stage parent = %v, want ErrNotPermitted", err)
	}
}

// A refusal reaches the user as one fixed text, whatever the reason; a file
// below a root that does not exist is not a refusal.
func TestLoadContents_RefusalTextIsFixed(t *testing.T) {
	root, _, outside := lcFiles(t)
	dead := filepath.Join(root, "dead")
	if err := os.Symlink(filepath.Join(filepath.Dir(outside), "no-such-file"), dead); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{outside, dead, filepath.Join(filepath.Dir(outside), "no-such-file")} {
		sched := lcSched(t, root)
		subID := registerGraphWorkflowInputsAs(t, sched.store, lcExprCWL,
			map[string]any{"f": lcFile(path)}, nil, "mallory")
		runToTerminal(t, sched, sched.store, subID, 5)
		si := getStepInstancesByStep(t, sched.store, subID)["s"]
		want := "expression tool: evaluate expression: contents of input f " + lcUnavailable
		if si.Error != want {
			t.Errorf("%s: step error = %q, want %q", path, si.Error, want)
		}
	}
	sched := lcSched(t, root)
	subID := registerGraphWorkflowInputsAs(t, sched.store, lcExprCWL,
		map[string]any{"f": lcFile(filepath.Join(root, "missing.txt"))}, nil, "mallory")
	runToTerminal(t, sched, sched.store, subID, 5)
	if si := getStepInstancesByStep(t, sched.store, subID)["s"]; strings.Contains(si.Error, lcUnavailable) || strings.Contains(si.Error, serverfs.ErrNotPermitted.Error()) {
		t.Errorf("missing file below a root: step error = %q, want no refusal", si.Error)
	}
}

// An ExpressionTool output naming a file outside the roots gets no size or
// checksum (no content oracle); one below a root does.
func TestExpressionToolOutput_FileMetadata(t *testing.T) {
	root, inside, outside := lcFiles(t)
	for _, tc := range []struct {
		name, path string
		wantMeta   bool
	}{
		{"outside a root", outside, false},
		{"below a root", inside, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sched := lcSched(t, root)
			subID := registerGraphWorkflowInputsAs(t, sched.store, lcStepOutputCWL,
				map[string]any{"p": tc.path}, nil, "mallory")
			runToTerminal(t, sched, sched.store, subID, 6)
			si := getStepInstancesByStep(t, sched.store, subID)["mk"]
			o, _ := si.Outputs["o"].(map[string]any)
			_, hasSum := o["checksum"]
			_, hasSize := o["size"]
			if o == nil || hasSum != tc.wantMeta || hasSize != tc.wantMeta {
				t.Errorf("mk output = %v (step %s %q), want metadata %v", si.Outputs, si.State, si.Error, tc.wantMeta)
			}
		})
	}
}

const lcListingCWL = `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: InlineJavascriptRequirement
    inputs:
      d: Directory
    outputs:
      out:
        type: string
        outputSource: s/out
    steps:
      s:
        run: "#expr"
        in:
          d: d
        out: [out]
  - id: expr
    class: ExpressionTool
    requirements:
      - class: InlineJavascriptRequirement
      - class: LoadListingRequirement
        loadListing: deep_listing
    inputs:
      d: Directory
    outputs:
      out: string
    expression: "${return {'out': inputs.d.listing.map(function(e){return e.basename;}).join(',')};}"
`

// An ExpressionTool's listing of a directory outside the roots is not built:
// the step fails and no name from it is recorded. Below a root it is.
func TestExpressionToolListing_Confined(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "a.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, lcSecret), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	dir := func(p string) map[string]any {
		return map[string]any{"class": "Directory", "location": "file://" + p, "path": p}
	}

	sched := lcSched(t, root)
	subID := registerGraphWorkflowInputsAs(t, sched.store, lcListingCWL, map[string]any{"d": dir(outside)}, nil, "mallory")
	runToTerminal(t, sched, sched.store, subID, 5)
	si := getStepInstancesByStep(t, sched.store, subID)["s"]
	if si.State != model.StepStateFailed || !strings.Contains(si.Error, serverfs.ErrNotPermitted.Error()) {
		t.Errorf("outside: step = %s %q, want FAILED with the refusal", si.State, si.Error)
	}
	assertNoSecret(t, sched, subID)

	sched = lcSched(t, root)
	subID = registerGraphWorkflowInputsAs(t, sched.store, lcListingCWL, map[string]any{"d": dir(sub)}, nil, "mallory")
	runToTerminal(t, sched, sched.store, subID, 5)
	if si := getStepInstancesByStep(t, sched.store, subID)["s"]; si.State != model.StepStateCompleted || si.Outputs["out"] != "a.txt" {
		t.Errorf("below a root: step = %s %q outputs %v, want a.txt", si.State, si.Error, si.Outputs)
	}
}

// Workflow-level secondaryFiles are looked up only below the roots: a
// secondary file next to an input outside them is not added.
func TestWorkflowSecondaryFiles_Confined(t *testing.T) {
	root, inside, outside := lcFiles(t)
	for _, p := range []string{inside, outside} {
		if err := os.WriteFile(p+".idx", []byte(lcSecret), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	wf := &model.Workflow{RawCWL: `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    inputs:
      f:
        type: File
        secondaryFiles: [.idx]
    outputs: {}
    steps: {}
`}
	files := serverfs.Confined(root)
	got, refused := ResolveWorkflowSecondaryFiles(wf, map[string]any{"f": lcFile(outside)}, "", files, nil)
	if sf := got["f"].(map[string]any)["secondaryFiles"]; sf != nil {
		t.Errorf("outside: secondaryFiles = %v, want none", sf)
	}
	if len(refused) != 1 || refused[0].Input != "f" || len(refused[0].Patterns) != 1 || refused[0].Patterns[0].Pattern != ".idx" {
		t.Errorf("outside: refused = %+v, want f with .idx (left to the worker)", refused)
	}
	got, refused = ResolveWorkflowSecondaryFiles(wf, map[string]any{"f": lcFile(inside)}, "", files, nil)
	if sf, _ := got["f"].(map[string]any)["secondaryFiles"].([]any); len(sf) != 1 {
		t.Errorf("below a root: secondaryFiles = %v, want the .idx file", sf)
	}
	if len(refused) != 0 {
		t.Errorf("below a root: refused = %+v, want none", refused)
	}
	// Absent below a root is not a refusal: nothing for the worker.
	if _, refused = ResolveWorkflowSecondaryFiles(wf, map[string]any{"f": lcFile(filepath.Join(root, "absent.txt"))}, "", files, nil); len(refused) != 0 {
		t.Errorf("absent below a root: refused = %+v, want none", refused)
	}
}

// A refused workflow-level loadContents input reaching something the
// server evaluates (a when, a valueFrom of the consuming step) fails the
// step with the fixed refusal; nothing of the file is recorded.
func TestLoadContents_WorkflowInputEvaluatedOnServer(t *testing.T) {
	root, _, outside := lcFiles(t)
	header := `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: InlineJavascriptRequirement
      - class: StepInputExpressionRequirement
    inputs:
      f:
        type: File
        loadContents: true
    outputs: []
    steps:
      s:
        run: "#echo-tool"
`
	tool := `
  - id: echo-tool
    class: CommandLineTool
    baseCommand: echo
    inputs:
      msg: string
    outputs: []
`
	docs := map[string]string{
		"when": header + `        when: $(inputs.f.contents == "x")
        in:
          f: f
          msg:
            default: hi
        out: []
` + tool,
		"valueFrom": header + `        in:
          msg:
            source: f
            valueFrom: $(self.contents)
        out: []
` + tool,
	}
	for name, doc := range docs {
		t.Run(name, func(t *testing.T) {
			sched := lcSched(t, root)
			queueOnlyWorkerExecutor(sched, sched.store)
			subID := registerGraphWorkflowInputsAs(t, sched.store, doc,
				map[string]any{"f": lcFile(outside)}, nil, "mallory")
			if err := sched.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			si := getStepInstancesByStep(t, sched.store, subID)["s"]
			if si.State != model.StepStateFailed || !strings.HasSuffix(si.Error, lcUnavailable) {
				t.Errorf("step = %s %q, want FAILED with the refusal", si.State, si.Error)
			}
			if tasks := hintsByStep(t, sched, subID)["s"]; len(tasks) != 0 {
				t.Errorf("tasks = %d, want none", len(tasks))
			}
			assertNoSecret(t, sched, subID)
		})
	}
}

// lcSubwfCWL: a refused workflow-level loadContents input feeds a
// sub-workflow step, whose steps the server would evaluate.
const lcSubwfCWL = `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: SubworkflowFeatureRequirement
    inputs:
      f:
        type: File
        loadContents: true
    outputs: []
    steps:
      s:
        run: "#inner"
        in:
          f: f
        out: []
  - id: inner
    class: Workflow
    inputs:
      f: File
    outputs: []
    steps:
      cat:
        run: "#cat-tool"
        in:
          f: f
        out: []
  - id: cat-tool
    class: CommandLineTool
    baseCommand: cat
    inputs:
      f:
        type: File
        inputBinding:
          position: 1
    outputs: []
`

// A sub-workflow step passes a File whose loadContents the server did not
// apply on to its child submission still marked: the child's worker task
// names it in LoadContentsInputs (the worker loads it), its job carries no
// mark, and nothing of the file is recorded anywhere.
func TestLoadContents_SubWorkflowConsumer(t *testing.T) {
	root, _, outside := lcFiles(t)
	sched := lcSched(t, root)
	queueOnlyWorkerExecutor(sched, sched.store)
	ctx := context.Background()
	subID := registerGraphWorkflowInputsAs(t, sched.store, lcSubwfCWL,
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
		si := getStepInstancesByStep(t, sched.store, child.ID)["cat"]
		t.Fatalf("child tasks = %d (step %v), want 1", len(cat), si)
	}
	if got := cat[0].RuntimeHints.LoadContentsInputs; !slices.Equal(got, []string{"f"}) {
		t.Errorf("child LoadContentsInputs = %v, want [f]", got)
	}
	if loadcontents.HasUnavailable(cat[0].Job) {
		t.Errorf("child job keeps the mark: %v", cat[0].Job)
	}
	assertNoSecret(t, sched, subID)
	assertNoSecret(t, sched, child.ID)
}

// A when or valueFrom that does not read the contents of a File the server
// may not read works: the step runs and the worker loads the contents.
func TestLoadContents_ExpressionsNotReadingContents(t *testing.T) {
	root, _, outside := lcFiles(t)
	header := `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: InlineJavascriptRequirement
      - class: StepInputExpressionRequirement
    inputs:
      f:
        type: File
        loadContents: true
    outputs: []
    steps:
      s:
        run: "#cat-tool"
`
	tool := `
  - id: cat-tool
    class: CommandLineTool
    baseCommand: cat
    inputs:
      f: File
      name: string?
    outputs: []
`
	docs := map[string]string{
		"when": header + `        when: $(inputs.f.path != null)
        in:
          f: f
        out: []
` + tool,
		"valueFrom": header + `        in:
          f: f
          name:
            source: f
            valueFrom: $(self.path)
        out: []
` + tool,
	}
	for name, doc := range docs {
		t.Run(name, func(t *testing.T) {
			sched := lcSched(t, root)
			queueOnlyWorkerExecutor(sched, sched.store)
			subID := registerGraphWorkflowInputsAs(t, sched.store, doc,
				map[string]any{"f": lcFile(outside)}, nil, "mallory")
			if err := sched.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			tasks := hintsByStep(t, sched, subID)["s"]
			if len(tasks) != 1 {
				si := getStepInstancesByStep(t, sched.store, subID)["s"]
				t.Fatalf("tasks = %d (step %s %q), want 1", len(tasks), si.State, si.Error)
			}
			if got := tasks[0].RuntimeHints.LoadContentsInputs; !slices.Equal(got, []string{"f"}) {
				t.Errorf("LoadContentsInputs = %v, want [f]", got)
			}
			assertNoSecret(t, sched, subID)
		})
	}
}

// A File with a remote location (not a local file) and loadContents is
// left to the worker like a file outside the roots.
func TestLoadContents_RemoteLocationLeftToWorker(t *testing.T) {
	root, _, _ := lcFiles(t)
	sched := lcSched(t, root)
	queueOnlyWorkerExecutor(sched, sched.store)
	remote := map[string]any{"class": "File", "location": "shock://shock.example.org/node/abc", "basename": "r.txt"}
	subID := registerGraphWorkflowInputsAs(t, sched.store, lcWorkflowInputCWL,
		map[string]any{"f": remote}, nil, "mallory")
	if err := sched.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	tasks := hintsByStep(t, sched, subID)["s"]
	if len(tasks) != 1 {
		si := getStepInstancesByStep(t, sched.store, subID)["s"]
		t.Fatalf("tasks = %d (step %s %q), want 1", len(tasks), si.State, si.Error)
	}
	if got := tasks[0].RuntimeHints.LoadContentsInputs; !slices.Equal(got, []string{"f"}) {
		t.Errorf("LoadContentsInputs = %v, want [f]", got)
	}
}

// An ExpressionTool whose output directory cannot be used (its parent is
// not the server's private directory) fails instead of completing with
// unmaterialised outputs.
func TestExpressionTool_OutputDirRefusedFailsStep(t *testing.T) {
	root, inside, _ := lcFiles(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	if err := os.Symlink(t.TempDir(), filepath.Join(tmp, "gowe-exprtool")); err != nil {
		t.Fatal(err)
	}
	sched := lcSched(t, root)
	subID := registerGraphWorkflowInputsAs(t, sched.store, lcExprCWL,
		map[string]any{"f": lcFile(inside)}, nil, "mallory")
	runToTerminal(t, sched, sched.store, subID, 5)
	si := getStepInstancesByStep(t, sched.store, subID)["s"]
	if si.State != model.StepStateFailed || !strings.Contains(si.Error, "output directory") {
		t.Errorf("step = %s %q, want FAILED naming the output directory", si.State, si.Error)
	}
}

const lcLiteralOutCWL = `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: InlineJavascriptRequirement
    inputs: []
    outputs:
      o:
        type: File
        outputSource: s/o
    steps:
      s:
        run: "#expr"
        in: []
        out: [o]
  - id: expr
    class: ExpressionTool
    requirements:
      - class: InlineJavascriptRequirement
    inputs: []
    outputs:
      o: File
    expression: "${return {'o': {'class': 'File', 'basename': 'x.txt', 'contents': 'literal-ok'}};}"
`

// A file an ExpressionTool writes goes to its own subdirectory below the
// submission tree's expression output root, so the server may read it for
// that tree (a downstream loadContents) and for no other submission.
func TestExpressionToolOutput_WrittenBelowRoot(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	sched := lcSched(t)
	subID := registerGraphWorkflowInputsAs(t, sched.store, lcLiteralOutCWL, map[string]any{}, nil, "mallory")
	runToTerminal(t, sched, sched.store, subID, 5)
	si := getStepInstancesByStep(t, sched.store, subID)["s"]
	o, _ := si.Outputs["o"].(map[string]any)
	p, _ := o["path"].(string)
	if si.State != model.StepStateCompleted || p == "" {
		t.Fatalf("step = %s %q, outputs %v", si.State, si.Error, si.Outputs)
	}
	if want := serverfs.ExprOutputRoot(subID) + string(filepath.Separator); !strings.HasPrefix(p, want) || !strings.Contains(p, string(filepath.Separator)+"out-") {
		t.Errorf("output path = %s, want an out-* directory below %s", p, want)
	}
	ctx := context.Background()
	sub, err := sched.store.GetSubmission(ctx, subID)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := sched.serverFilePolicy(ctx, sub).ReadLimited(p, 64); err != nil || string(data) != "literal-ok" {
		t.Errorf("own output = %q, %v; want readable", data, err)
	}
	other := sched.serverFilePolicy(ctx, &model.Submission{ID: "sub_other", SubmittedBy: "mallory"})
	if _, err := other.ReadLimited(p, 64); err == nil {
		t.Error("another submission may read the output")
	}
}
