package executor

import (
	"context"
	"testing"

	"github.com/me/gowe/pkg/bvbrc/bvbrctest"
	"github.com/me/gowe/pkg/model"
)

// directoryTestTask: a ModularStep-style tool with one Directory? output per port (glob = port name).
func directoryTestTask() *model.Task {
	return &model.Task{
		ID: "task_dir",
		Tool: map[string]any{
			"outputs": map[string]any{
				"alignment": map[string]any{"type": []any{"null", "Directory"}, "outputBinding": map[string]any{"glob": "alignment"}},
				"flagstat":  map[string]any{"type": "Directory?", "outputBinding": map[string]any{"glob": "flagstat"}},
				"missing":   map[string]any{"type": []any{"null", "Directory"}, "outputBinding": map[string]any{"glob": "missing"}},
				"report":    map[string]any{"type": "File", "outputBinding": map[string]any{"glob": "report.txt"}},
			},
		},
		RuntimeHints: &model.RuntimeHints{
			StagerOverrides: &model.StagerOverrides{
				HTTPCredential: &model.HTTPCredential{Token: "un=tester|sig=abc"},
			},
		},
	}
}

func TestResolveDirectoryOutputs_FromGlobs(t *testing.T) {
	f := bvbrctest.New(t)
	base := "/tester@bvbrc/home/results/.step"
	f.Put(bvbrctest.Object{Path: base + "/alignment", Type: "folder"})
	f.Put(bvbrctest.Object{Path: base + "/alignment/S1/aligned.bam", Type: "bam"})
	f.Put(bvbrctest.Object{Path: base + "/flagstat", Type: "folder"})
	f.Put(bvbrctest.Object{Path: base + "/report.txt", Type: "txt"})

	e := newWildcardTestExecutor(t, f)
	task := directoryTestTask()
	outputs, err := e.buildOutputsFromGlobs(context.Background(), task, "/tester@bvbrc/home/results", "step")
	if err != nil {
		t.Fatalf("buildOutputsFromGlobs: %v", err)
	}
	if _, ok := outputs["alignment"]; ok {
		t.Fatalf("buildOutputsFromGlobs set a Directory output as a File: %#v", outputs["alignment"])
	}
	if err := e.resolveDirectoryOutputs(context.Background(), task, outputs, "/tester@bvbrc/home/results", "step"); err != nil {
		t.Fatalf("resolveDirectoryOutputs: %v", err)
	}
	for _, id := range []string{"alignment", "flagstat"} {
		d, ok := outputs[id].(map[string]any)
		if !ok || d["class"] != "Directory" || d["location"] != "ws://"+base+"/"+id || d["basename"] != id {
			t.Errorf("outputs[%s] = %#v, want Directory ws://%s/%s", id, outputs[id], base, id)
		}
	}
	if _, ok := outputs["missing"]; ok {
		t.Errorf("an output folder that doesn't exist must stay unresolved: %#v", outputs["missing"])
	}
	if r, ok := outputs["report"].(map[string]any); !ok || r["class"] != "File" {
		t.Errorf("File outputs are unaffected: %#v", outputs["report"])
	}
}

func TestResolveDirectoryOutputs_ReplacesBasenameMatch(t *testing.T) {
	f := bvbrctest.New(t)
	base := "/tester@bvbrc/home/results/.step"
	f.Put(bvbrctest.Object{Path: base + "/alignment", Type: "folder"})
	e := newWildcardTestExecutor(t, f)
	task := directoryTestTask()
	outputs := map[string]any{"alignment": map[string]any{"class": "File", "location": "ws://" + base + "/x/alignment"}}
	if err := e.resolveDirectoryOutputs(context.Background(), task, outputs, "/tester@bvbrc/home/results", "step"); err != nil {
		t.Fatal(err)
	}
	if d := outputs["alignment"].(map[string]any); d["class"] != "Directory" {
		t.Errorf("outputs[alignment] = %#v, want the Directory", d)
	}
}

func TestOutputTypeIsDirectory(t *testing.T) {
	for _, c := range []struct {
		typ  any
		want bool
	}{
		{"Directory", true}, {"Directory?", true}, {[]any{"null", "Directory"}, true},
		{"File", false}, {"Directory[]", false}, {[]any{"null", "File"}, false}, {[]any{"File", "Directory"}, false}, {nil, false},
	} {
		if got := outputTypeIsDirectory(map[string]any{"type": c.typ}); got != c.want {
			t.Errorf("outputTypeIsDirectory(%#v) = %v, want %v", c.typ, got, c.want)
		}
	}
}
