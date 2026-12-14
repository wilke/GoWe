package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/me/gowe/internal/cwltool"
	"github.com/me/gowe/internal/parser"
	"github.com/me/gowe/pkg/model"
)

func sfFile(p string) map[string]any { return map[string]any{"class": "File", "path": p} }

func sfBasenames(t *testing.T, f any) []string {
	t.Helper()
	m, _ := f.(map[string]any)
	sfs, _ := m["secondaryFiles"].([]any)
	var out []string
	for _, sf := range sfs {
		out = append(out, secondaryBasename(sf.(map[string]any)))
	}
	return out
}

// The worker applies the workflow-level secondaryFiles patterns the server
// left to it, with the server's resolver and the tool check's messages.
func TestResolveJobSecondaryFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(name string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	fa := write("ref.fa")
	write("ref.fa.fai")
	write("ref.dict")
	fb := write("other.fa")
	write("other.fa.fai")
	noIdx := write("noidx.fa")

	pat := func(p string, req any) model.SecondaryFilePattern {
		return model.SecondaryFilePattern{Pattern: p, Required: req}
	}
	t.Run("file: suffix, caret, optional missing skipped", func(t *testing.T) {
		job := map[string]any{"f": sfFile(fa), "g": sfFile(fb)}
		err := resolveJobSecondaryFiles(job, []model.SecondaryFilesInput{{Input: "f",
			Patterns: []model.SecondaryFilePattern{pat(".fai", nil), pat("^.dict", nil), pat(".gzi", false)}}}, "")
		if err != nil {
			t.Fatal(err)
		}
		if got := sfBasenames(t, job["f"]); strings.Join(got, ",") != "ref.fa.fai,ref.dict" {
			t.Errorf("f secondaryFiles = %v", got)
		}
		if got := sfBasenames(t, job["g"]); len(got) != 0 {
			t.Errorf("g (not listed) secondaryFiles = %v, want none", got)
		}
	})
	t.Run("required missing fails like the tool check", func(t *testing.T) {
		job := map[string]any{"f": sfFile(noIdx)}
		err := resolveJobSecondaryFiles(job, []model.SecondaryFilesInput{{Input: "f",
			Patterns: []model.SecondaryFilePattern{pat(".fai", true)}}}, "")
		if err == nil || !strings.Contains(err.Error(), `input "f": missing required secondary file`) {
			t.Errorf("err = %v, want the missing required secondary file message", err)
		}
	})
	t.Run("array, no duplicates with companions already present", func(t *testing.T) {
		withIdx := sfFile(fa)
		withIdx["secondaryFiles"] = []any{sfFile(fa + ".fai")}
		job := map[string]any{"fs": []any{withIdx, sfFile(fb)}}
		if err := resolveJobSecondaryFiles(job, []model.SecondaryFilesInput{{Input: "fs",
			Patterns: []model.SecondaryFilePattern{pat(".fai", nil)}}}, ""); err != nil {
			t.Fatal(err)
		}
		arr := job["fs"].([]any)
		if got := sfBasenames(t, arr[0]); strings.Join(got, ",") != "ref.fa.fai" {
			t.Errorf("fs[0] = %v, want one ref.fa.fai", got)
		}
		if got := sfBasenames(t, arr[1]); strings.Join(got, ",") != "other.fa.fai" {
			t.Errorf("fs[1] = %v", got)
		}
	})
	t.Run("record field", func(t *testing.T) {
		rec := map[string]any{"ref": sfFile(fa), "n": 3}
		job := map[string]any{"r": rec}
		if err := resolveJobSecondaryFiles(job, []model.SecondaryFilesInput{{Input: "r", Field: "ref",
			Patterns: []model.SecondaryFilePattern{pat(".fai", nil)}}}, ""); err != nil {
			t.Fatal(err)
		}
		if got := sfBasenames(t, job["r"].(map[string]any)["ref"]); strings.Join(got, ",") != "ref.fa.fai" {
			t.Errorf("r.ref = %v", got)
		}
		if _, ok := rec["ref"].(map[string]any)["secondaryFiles"]; ok && len(sfBasenames(t, rec["ref"])) == 0 {
			t.Error("unexpected empty secondaryFiles on the original record")
		}
	})
	t.Run("record field missing required", func(t *testing.T) {
		job := map[string]any{"r": map[string]any{"ref": sfFile(noIdx)}}
		err := resolveJobSecondaryFiles(job, []model.SecondaryFilesInput{{Input: "r", Field: "ref",
			Patterns: []model.SecondaryFilePattern{pat(".fai", nil)}}}, "")
		if err == nil || !strings.Contains(err.Error(), `input "r.ref"`) {
			t.Errorf("err = %v, want the missing required secondary file of r.ref", err)
		}
	})
	// Evaluated as the server's resolver evaluates it (without inputs).
	t.Run("expression pattern returning a File", func(t *testing.T) {
		job := map[string]any{"f": sfFile(fa)}
		if err := resolveJobSecondaryFiles(job, []model.SecondaryFilesInput{{Input: "f",
			Patterns: []model.SecondaryFilePattern{pat(`$({"class": "File", "path": self.path + ".fai"})`, nil)}}}, ""); err != nil {
			t.Fatal(err)
		}
		if got := sfBasenames(t, job["f"]); strings.Join(got, ",") != "ref.fa.fai" {
			t.Errorf("f = %v", got)
		}
	})
}

// sfDatasetTool reads both inputs through output expressions: the File's
// companions and the Directory's listing, as the worker's tool sees them.
const sfDatasetTool = `{
  "cwlVersion": "v1.2",
  "class": "CommandLineTool",
  "baseCommand": "true",
  "requirements": [
    {"class": "InlineJavascriptRequirement"},
    {"class": "LoadListingRequirement", "loadListing": "deep_listing"},
    {"class": "InitialWorkDirRequirement", "listing": [{"entry": "$(inputs.ref)", "writable": false}]}
  ],
  "inputs": {
    "ref": {"type": "File"},
    "db": {"type": "Directory"}
  },
  "outputs": {
    "companions": {"type": "string", "outputBinding": {"outputEval": "$(inputs.ref.secondaryFiles.map(function(f){return f.basename}).join(','))"}},
    "entries": {"type": "int", "outputBinding": {"outputEval": "$(inputs.db.listing.length)"}},
    "nested": {"type": "int", "outputBinding": {"outputEval": "$(inputs.db.listing.filter(function(e){return e.class == 'Directory'})[0].listing.length)"}}
  }
}`

// A task with a reference dataset: a File below the dataset directory gets
// its companions on the worker (the server could not look them up), and a
// Directory there gets its listing from the tool's LoadListingRequirement;
// both are used in place, including as a read-only InitialWorkDir entry.
func TestPrepareCWLJob_ReferenceDataset(t *testing.T) {
	data := t.TempDir()
	ds := filepath.Join(data, "genomes")
	if err := os.MkdirAll(filepath.Join(ds, "idx", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"ref.fa", "ref.fa.fai", "idx/a.bin", "idx/sub/b.bin"} {
		if err := os.WriteFile(filepath.Join(ds, f), []byte(f), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var tool map[string]any
	if err := json.Unmarshal([]byte(sfDatasetTool), &tool); err != nil {
		t.Fatal(err)
	}
	w := quietWorker(t)
	w.parser = parser.New(slog.Default())
	w.datasets = map[string]string{"genomes": ds}
	taskDir := filepath.Join(w.workDir, "task_1")
	task := &model.Task{
		ID:             "task_1",
		StepInstanceID: "si_1",
		Tool:           tool,
		Job: map[string]any{
			"ref": map[string]any{"class": "File", "location": "file://" + filepath.Join(ds, "ref.fa")},
			"db":  map[string]any{"class": "Directory", "location": "file://" + filepath.Join(ds, "idx")},
		},
		RuntimeHints: &model.RuntimeHints{
			RequiredDatasets: []model.DatasetRequirement{{ID: "genomes", Path: ds, Mode: "prestage"}},
			SecondaryFilesInputs: []model.SecondaryFilesInput{{Input: "ref",
				Patterns: []model.SecondaryFilePattern{{Pattern: ".fai"}}}},
		},
	}
	cj, err := w.prepareCWLJob(context.Background(), task, taskDir, GPUConfig{})
	if err != nil {
		t.Fatal(err)
	}
	cj.cfg.NoContainer = true
	res, err := cwltool.ExecuteTool(context.Background(), cj.cfg, cj.tool, cj.job, taskDir)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outputs["companions"] != "ref.fa.fai" {
		t.Errorf("companions = %v, want ref.fa.fai", res.Outputs["companions"])
	}
	if got := fmt.Sprint(res.Outputs["entries"]); got != "2" {
		t.Errorf("listing entries = %v, want 2", got)
	}
	if got := fmt.Sprint(res.Outputs["nested"]); got != "1" {
		t.Errorf("nested listing entries = %v, want 1 (deep_listing)", got)
	}
	// Used in place: nothing of the dataset was copied below the task dir.
	if _, err := os.Stat(filepath.Join(taskStagingDir(taskDir), "ref.fa")); err == nil {
		t.Error("the dataset file was copied into the staging dir")
	}
}
