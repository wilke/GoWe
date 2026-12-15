package toolexec

import (
	"context"
	"fmt"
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
	evalFile := func(js string) map[string]cwl.ToolOutputParam {
		return fileOut(&cwl.OutputBinding{OutputEval: "${return " + js + ";}"})
	}
	// A descriptor of the test process (Execute runs in it) whose file is
	// deleted: /proc/self/fd/N exists but names no path.
	deletedFD := ""
	if _, err := os.Stat("/proc/self/fd"); err == nil {
		del := filepath.Join(ext, "deleted.txt")
		if err := os.WriteFile(del, []byte("deleted"), 0o644); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(del)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		if err := os.Remove(del); err != nil {
			t.Fatal(err)
		}
		deletedFD = fmt.Sprintf("/proc/self/fd/%d", f.Fd())
	}
	tests := []struct {
		name         string
		script       string
		stdin        string
		outputs      map[string]cwl.ToolOutputParam
		inputs       map[string]any
		wantErr      string  // "" = success even when confined
		confinedOnly bool    // not run trusted (it would read a FIFO)
		needs        *string // skipped when it points to ""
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
			name:    "unlisted directory holds a dangling link",
			script:  "mkdir d && ln -s " + ext + "/missing d/x",
			outputs: map[string]cwl.ToolOutputParam{"o": {Type: "Directory", OutputBinding: &cwl.OutputBinding{Glob: "d", LoadListing: "no_listing"}}},
			wantErr: "does not resolve",
		},
		{
			name:    "listed directory holds a dangling link",
			script:  "mkdir d && ln -s " + ext + "/missing d/x",
			outputs: map[string]cwl.ToolOutputParam{"o": {Type: "Directory", OutputBinding: &cwl.OutputBinding{Glob: "d"}}},
			wantErr: "does not resolve",
		},
		{
			name:    "unlisted directory holds a FIFO",
			script:  "mkdir d && mkfifo d/p",
			outputs: map[string]cwl.ToolOutputParam{"o": {Type: "Directory", OutputBinding: &cwl.OutputBinding{Glob: "d", LoadListing: "no_listing"}}},
			wantErr: "not a regular file or directory",
		},
		{
			name:         "FIFO as a File output",
			script:       "mkfifo p",
			outputs:      fileOut(&cwl.OutputBinding{Glob: "p"}),
			wantErr:      "not a regular file or directory",
			confinedOnly: true,
		},
		{
			name:    "outputEval names a descriptor of a deleted file",
			script:  "true",
			outputs: evalFile(`{"class": "File", "path": "` + deletedFD + `"}`),
			wantErr: "does not resolve",
			needs:   &deletedFD,
		},
		{
			name:    "location names another host",
			script:  "true",
			outputs: evalFile(`{"class": "File", "location": "file://otherhost` + extFile + `"}`),
			wantErr: "names host",
		},
		{
			name:    "percent-encoded location outside",
			script:  "true",
			outputs: evalFile(`{"class": "File", "location": "file://` + strings.TrimSuffix(extFile, ".txt") + `%2Etxt"}`),
			wantErr: "resolves outside",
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
			if trust && tc.confinedOnly {
				continue
			}
			t.Run(name, func(t *testing.T) {
				if tc.needs != nil && *tc.needs == "" {
					t.Skip("not available here")
				}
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

// runLocal runs script through Execute in workDir and returns its outputs.
func runLocal(t *testing.T, workDir, script string, outputs map[string]cwl.ToolOutputParam, trust bool) (map[string]any, error) {
	t.Helper()
	opts := &Options{
		Tool:       &cwl.CommandLineTool{Outputs: outputs},
		Command:    &cmdline.BuildResult{Command: []string{"sh", "-c", script}},
		Inputs:     map[string]any{},
		WorkDir:    workDir,
		OutDir:     workDir,
		Mode:       ModeLocal,
		TrustPaths: trust,
	}
	res, err := NewExecutor(slog.New(slog.NewTextHandler(io.Discard, nil))).Execute(context.Background(), opts)
	if err != nil {
		return nil, err
	}
	return res.Outputs, nil
}

// TestExecute_OutputRename: an output renamed by its basename stays in its
// directory, and what the rename leaves is checked again.
func TestExecute_OutputRename(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	renameTo := func(name string) map[string]cwl.ToolOutputParam {
		return map[string]cwl.ToolOutputParam{"o": {Type: "File", OutputBinding: &cwl.OutputBinding{
			Glob: "f.txt", OutputEval: `${self[0].basename = "` + name + `"; return self[0];}`,
		}}}
	}
	for _, trust := range []bool{false, true} {
		t.Run(fmt.Sprintf("plain name/trusted=%v", trust), func(t *testing.T) {
			workDir := filepath.Join(t.TempDir(), "task")
			if err := os.MkdirAll(workDir, 0o755); err != nil {
				t.Fatal(err)
			}
			outs, err := runLocal(t, workDir, "echo x > f.txt", renameTo("renamed.txt"), trust)
			if err != nil {
				t.Fatal(err)
			}
			o := outs["o"].(map[string]any)
			if o["path"] != filepath.Join(workDir, "renamed.txt") || o["basename"] != "renamed.txt" {
				t.Fatalf("output = %v", o)
			}
			if b, err := os.ReadFile(filepath.Join(workDir, "renamed.txt")); err != nil || string(b) != "x\n" {
				t.Fatalf("renamed file: %q, %v", b, err)
			}
		})
		for _, name := range []string{"../escaped.txt", "sub/x.txt", ".."} {
			t.Run(fmt.Sprintf("%s/trusted=%v", name, trust), func(t *testing.T) {
				base := t.TempDir()
				workDir := filepath.Join(base, "task")
				if err := os.MkdirAll(filepath.Join(workDir, "sub"), 0o755); err != nil {
					t.Fatal(err)
				}
				_, err := runLocal(t, workDir, "echo x > f.txt", renameTo(name), trust)
				if err == nil || !strings.Contains(err.Error(), "cannot rename to basename") {
					t.Fatalf("Execute error = %v", err)
				}
				if _, err := os.Stat(filepath.Join(workDir, "f.txt")); err != nil {
					t.Errorf("output moved: %v", err)
				}
				if _, err := os.Stat(filepath.Join(base, "escaped.txt")); err == nil {
					t.Error("output moved out of the task directory")
				}
			})
		}
	}

	// The output is named through a link and "..": the rename takes place
	// in the directory the kernel resolves, so the relative link it moves
	// keeps its level and does not come to name a file outside.
	t.Run("named through a link and ..", func(t *testing.T) {
		base := t.TempDir()
		workDir := filepath.Join(base, "task")
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, "x"), []byte("outside"), 0o644); err != nil {
			t.Fatal(err)
		}
		script := "mkdir -p a/b && echo inside > x && ln -s ../x a/f && ln -s a/b lnk"
		outs, err := runLocal(t, workDir, script, map[string]cwl.ToolOutputParam{"o": {Type: "File", OutputBinding: &cwl.OutputBinding{
			OutputEval: `${return {"class": "File", "path": runtime.outdir + "/lnk/../f", "basename": "renamed"};}`,
		}}}, false)
		if err != nil {
			if !strings.Contains(err.Error(), "resolves outside") {
				t.Fatalf("Execute error = %v", err)
			}
			return
		}
		p := outs["o"].(map[string]any)["path"].(string)
		if b, err := os.ReadFile(p); err != nil || string(b) != "inside\n" {
			t.Fatalf("output %s reads %q, %v", p, b, err)
		}
	})
}

// TestExecute_LocationRewrittenFromPath: an output whose path and location
// name different files keeps the path; the location is rewritten from it.
func TestExecute_LocationRewrittenFromPath(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	extFile := filepath.Join(t.TempDir(), "data.txt")
	if err := os.WriteFile(extFile, []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(t.TempDir(), "task")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outs, err := runLocal(t, workDir, "echo x > f.txt", map[string]cwl.ToolOutputParam{"o": {Type: "File", OutputBinding: &cwl.OutputBinding{
		OutputEval: `${return {"class": "File", "path": runtime.outdir + "/f.txt", "location": "file://` + extFile + `"};}`,
	}}}, false)
	if err != nil {
		t.Fatal(err)
	}
	o := outs["o"].(map[string]any)
	if want := "file://" + filepath.Join(workDir, "f.txt"); o["location"] != want {
		t.Fatalf("location = %v, want %s", o["location"], want)
	}
}

// TestExecute_StdinConfinedToInputRoots: with input roots (a worker with
// --input-root) stdin is opened only inside the task's directories or an
// input that lies below a root. A listing entry of an input Directory is an
// input of the job, but one that links outside the roots (listings are
// filled in after the input-root check of the job) must not let stdin read
// the link's target.
func TestExecute_StdinConfinedToInputRoots(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	root := t.TempDir()
	ext := t.TempDir()
	extFile := filepath.Join(ext, "secret.txt")
	inFile := filepath.Join(root, "in.txt")
	for _, f := range []string{extFile, inFile} {
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(root, "d")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "lnk")
	if err := os.Symlink(extFile, link); err != nil {
		t.Fatal(err)
	}
	inputs := map[string]any{
		"f": map[string]any{"class": "File", "path": inFile, "location": "file://" + inFile},
		"d": map[string]any{"class": "Directory", "path": dir, "location": "file://" + dir,
			"listing": []any{map[string]any{"class": "File", "path": link, "location": "file://" + link}}},
		"outside": map[string]any{"class": "File", "path": extFile, "location": "file://" + extFile},
	}
	tests := []struct {
		name, stdin string
		wantErr     bool
	}{
		{"input below a root", inFile, false},
		{"listing entry linking outside the roots", link, true},
		{"input outside the roots", extFile, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			workDir := filepath.Join(t.TempDir(), "task")
			if err := os.MkdirAll(workDir, 0o755); err != nil {
				t.Fatal(err)
			}
			opts := &Options{
				Tool:       &cwl.CommandLineTool{Outputs: map[string]cwl.ToolOutputParam{}},
				Command:    &cmdline.BuildResult{Command: []string{"sh", "-c", "cat > /dev/null"}, Stdin: tc.stdin},
				Inputs:     inputs,
				WorkDir:    workDir,
				OutDir:     workDir,
				Mode:       ModeLocal,
				InputRoots: NewInputRoots(root),
			}
			_, err := NewExecutor(slog.New(slog.NewTextHandler(io.Discard, nil))).Execute(context.Background(), opts)
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("Execute: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "resolves outside") {
				t.Fatalf("Execute error = %v, want stdin refused", err)
			}
		})
	}
}
