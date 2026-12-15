package toolexec

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/me/gowe/internal/cmdline"
	"github.com/me/gowe/pkg/cwl"
)

// TestExecute_ConfinesStdinAndOutputs runs host tools through Execute: with
// TrustPaths false (worker, server executors) stdin and every collected
// output must resolve inside the task's directories or to an input; with
// TrustPaths (cwl-runner) the same tools succeed.
func TestExecute_ConfinesStdinAndOutputs(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	ext := t.TempDir()
	extFile := filepath.Join(ext, "data.txt")
	if err := os.WriteFile(extFile, []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}

	fileOut := func(b *cwl.OutputBinding) map[string]cwl.ToolOutputParam {
		return map[string]cwl.ToolOutputParam{"o": {Type: "File", OutputBinding: b}}
	}
	tests := []struct {
		name    string
		script  string
		stdin   string
		outputs map[string]cwl.ToolOutputParam
		inputs  map[string]any
		wantErr string // "" = success even when confined
	}{
		{
			name:    "glob through a directory link",
			script:  "ln -s " + ext + " lnk",
			outputs: map[string]cwl.ToolOutputParam{"o": {Type: "File[]", OutputBinding: &cwl.OutputBinding{Glob: "lnk/*", LoadContents: true}}},
			wantErr: "resolves outside",
		},
		{
			name:    "cwl.output.json names a host file",
			script:  `printf '{"o":{"class":"File","path":"` + extFile + `"}}' > cwl.output.json`,
			outputs: fileOut(nil),
			wantErr: "resolves outside",
		},
		{
			name:    "outputEval returns a host file",
			script:  "true",
			outputs: fileOut(&cwl.OutputBinding{OutputEval: `${return {"class": "File", "path": "` + extFile + `"};}`}),
			wantErr: "resolves outside",
		},
		{
			name:   "secondary file outside",
			script: "echo x > f.txt",
			outputs: map[string]cwl.ToolOutputParam{"o": {
				Type:           "File",
				OutputBinding:  &cwl.OutputBinding{Glob: "f.txt"},
				SecondaryFiles: []cwl.SecondaryFileSchema{{Pattern: `${return {"class": "File", "path": "` + extFile + `"};}`}},
			}},
			wantErr: "resolves outside",
		},
		{
			name:    "listing entry links outside",
			script:  "mkdir d && ln -s " + extFile + " d/x",
			outputs: map[string]cwl.ToolOutputParam{"o": {Type: "Directory", OutputBinding: &cwl.OutputBinding{Glob: "d"}}},
			wantErr: "resolves outside",
		},
		{
			name:    "cwl.output.json path through a link and ..",
			script:  "mkdir -p " + ext + "/sub && ln -s " + ext + "/sub lnk && " + `printf '{"o":{"class":"File","path":"%s/lnk/../data.txt"}}' "$(pwd)" > cwl.output.json`,
			outputs: fileOut(nil),
			wantErr: "resolves outside",
		},
		{
			name:    "outputEval path through a link and ..",
			script:  "mkdir -p " + ext + "/sub && ln -s " + ext + "/sub lnk",
			outputs: fileOut(&cwl.OutputBinding{OutputEval: `${return {"class": "File", "path": runtime.outdir + "/lnk/../data.txt"};}`}),
			wantErr: "resolves outside",
		},
		{
			name:    "unlisted directory holds a link outside",
			script:  "mkdir d && ln -s " + extFile + " d/x",
			outputs: map[string]cwl.ToolOutputParam{"o": {Type: "Directory", OutputBinding: &cwl.OutputBinding{Glob: "d", LoadListing: "no_listing"}}},
			wantErr: "resolves outside",
		},
		{
			name:    "shallow listing subdirectory holds a link outside",
			script:  "mkdir -p d/s && ln -s " + extFile + " d/s/x",
			outputs: map[string]cwl.ToolOutputParam{"o": {Type: "Directory", OutputBinding: &cwl.OutputBinding{Glob: "d", LoadListing: "shallow_listing"}}},
			wantErr: "resolves outside",
		},
		{
			name:    "stdin outside",
			script:  "cat > /dev/null",
			stdin:   extFile,
			outputs: map[string]cwl.ToolOutputParam{},
			wantErr: "resolves outside",
		},
		{
			name:    "input passed through and read as stdin",
			script:  "cat > /dev/null",
			stdin:   extFile,
			outputs: fileOut(&cwl.OutputBinding{OutputEval: `$(inputs.f)`}),
			inputs:  map[string]any{"f": map[string]any{"class": "File", "path": extFile, "location": "file://" + extFile}},
		},
		{
			name:    "own files",
			script:  "mkdir d && echo x > d/f && ln -s f d/g",
			outputs: map[string]cwl.ToolOutputParam{"o": {Type: "Directory", OutputBinding: &cwl.OutputBinding{Glob: "d"}}},
		},
	}
	for _, tc := range tests {
		for _, trust := range []bool{false, true} {
			name := tc.name
			if trust {
				name += "/trusted"
			}
			t.Run(name, func(t *testing.T) {
				workDir := filepath.Join(t.TempDir(), "task")
				if err := os.MkdirAll(workDir, 0o755); err != nil {
					t.Fatal(err)
				}
				inputs := tc.inputs
				if inputs == nil {
					inputs = map[string]any{}
				}
				opts := &Options{
					Tool:       &cwl.CommandLineTool{Outputs: tc.outputs},
					Command:    &cmdline.BuildResult{Command: []string{"sh", "-c", tc.script}, Stdin: tc.stdin},
					Inputs:     inputs,
					WorkDir:    workDir,
					OutDir:     workDir,
					Mode:       ModeLocal,
					TrustPaths: trust,
				}
				e := NewExecutor(slog.New(slog.NewTextHandler(io.Discard, nil)))
				_, err := e.Execute(context.Background(), opts)
				if trust || tc.wantErr == "" {
					if err != nil {
						t.Fatalf("Execute: %v", err)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Execute error = %v, want %q", err, tc.wantErr)
				}
			})
		}
	}
}

// TestCreateCapture: a stdout/stderr capture file is created only inside
// the working directory, never through a link.
func TestCreateCapture(t *testing.T) {
	ext := t.TempDir()
	target := filepath.Join(ext, "target")
	if err := os.WriteFile(target, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()
	if err := os.Symlink(target, filepath.Join(workDir, "out.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ext, filepath.Join(workDir, "sub")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"out.txt", "sub/new.txt", "../escape.txt", "/abs.txt"} {
		t.Run(name, func(t *testing.T) {
			f, err := createCapture(workDir, name, "stdout")
			if err == nil {
				f.Close()
				t.Fatal("capture file created")
			}
		})
	}
	if b, _ := os.ReadFile(target); string(b) != "keep" {
		t.Errorf("link target changed: %q", b)
	}
	if _, err := os.Stat(filepath.Join(ext, "new.txt")); err == nil {
		t.Error("file created through a directory link")
	}

	f, err := createCapture(workDir, "a/b.txt", "stdout")
	if err != nil {
		t.Fatalf("createCapture: %v", err)
	}
	f.Close()
	if _, err := os.Stat(filepath.Join(workDir, "a", "b.txt")); err != nil {
		t.Error(err)
	}
}

// TestExecuteLocal_StdoutNotThroughLink: the local executor moves its
// capture into place only inside the working directory.
func TestExecuteLocal_StdoutNotThroughLink(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	ext := t.TempDir()
	workDir := t.TempDir()
	if err := os.Symlink(ext, filepath.Join(workDir, "sub")); err != nil {
		t.Fatal(err)
	}
	opts := &Options{
		Tool:    &cwl.CommandLineTool{},
		Command: &cmdline.BuildResult{Command: []string{"sh", "-c", "echo hi"}, Stdout: "sub/out.txt"},
		Inputs:  map[string]any{},
		WorkDir: workDir,
		OutDir:  workDir,
	}
	_, err := NewExecutor(slog.New(slog.NewTextHandler(io.Discard, nil))).Execute(context.Background(), opts)
	if err == nil || !strings.Contains(err.Error(), "is a symlink") {
		t.Fatalf("Execute error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(ext, "out.txt")); err == nil {
		t.Error("stdout written through a directory link")
	}
}

// TestExecute_ScopeFixedBeforeRun: the scope returned with the result is
// the one built before the tool ran; replacing an input does not widen it.
func TestExecute_ScopeFixedBeforeRun(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	ext := t.TempDir()
	extFile := filepath.Join(ext, "data.txt")
	if err := os.WriteFile(extFile, []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(t.TempDir(), "task")
	in := filepath.Join(workDir, "in.txt")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(in, []byte("input"), 0o644); err != nil {
		t.Fatal(err)
	}
	opts := &Options{
		Tool:    &cwl.CommandLineTool{},
		Command: &cmdline.BuildResult{Command: []string{"sh", "-c", "rm in.txt && ln -s " + ext + " in.txt"}},
		Inputs:  map[string]any{"f": map[string]any{"class": "File", "path": in}},
		WorkDir: workDir,
		OutDir:  workDir,
		Mode:    ModeLocal,
	}
	res, err := NewExecutor(slog.New(slog.NewTextHandler(io.Discard, nil))).Execute(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Scope == nil || !res.Scope.Outside(extFile) {
		t.Fatal("scope widened by the tool")
	}
}
