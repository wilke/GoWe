//go:build unix

package iwdr

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/me/gowe/pkg/cwl"
)

func boundsTool(listing any) *cwl.CommandLineTool {
	return &cwl.CommandLineTool{Requirements: map[string]any{
		"InitialWorkDirRequirement": map[string]any{"listing": listing},
	}}
}

func fillDir(t *testing.T, dir string, n int) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if err := os.WriteFile(filepath.Join(dir, "f"+string(rune('a'+i))), []byte("0123456789"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// A Directory whose tree contains the destination (an ancestor of the
// working directory) is refused before anything is copied, on every run.
func TestStage_CopyTreeContainingDestination(t *testing.T) {
	src := t.TempDir()
	fillDir(t, src, 2)
	workDir := filepath.Join(src, "task")
	if err := os.Mkdir(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	inputs := map[string]any{"d": map[string]any{"class": "Directory", "path": src, "location": "file://" + src}}
	tool := boundsTool([]any{map[string]any{"entryname": "copy", "entry": "$(inputs.d)", "writable": true}})
	for _, trust := range []bool{false, true} {
		_, err := Stage(tool, inputs, workDir, StageOptions{TrustSources: trust})
		if err == nil || !strings.Contains(err.Error(), "contains the destination") {
			t.Errorf("trust=%v: err = %v, want the refusal of a tree containing the destination", trust, err)
		}
	}
}

// A Directory containing the task's working directory is refused also when
// the destination lies elsewhere (the mount staging directory).
func TestCopyTree_AvoidWorkDir(t *testing.T) {
	src := t.TempDir()
	fillDir(t, src, 1)
	workDir := filepath.Join(src, "task")
	if err := os.Mkdir(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	err := copyTree(src, filepath.Join(t.TempDir(), "dst"), treeOptions{avoid: []string{workDir}})
	if err == nil || !strings.Contains(err.Error(), "working directory") {
		t.Fatalf("err = %v, want the refusal of a tree containing the working directory", err)
	}
}

func lowerLiteralCopyLimits(t *testing.T, entries, bytes int64) {
	t.Helper()
	oe, ob := maxLiteralCopyEntries, maxLiteralCopyBytes
	maxLiteralCopyEntries, maxLiteralCopyBytes = entries, bytes
	t.Cleanup(func() { maxLiteralCopyEntries, maxLiteralCopyBytes = oe, ob })
}

// On a confined run the copies of entries written in the tool document are
// bounded (entries and bytes, per Stage call); a writable Directory input is
// not, and a trusted run is not.
func TestStage_ToolLiteralCopyBudget(t *testing.T) {
	lowerLiteralCopyLimits(t, 3, 1000)
	big := filepath.Join(t.TempDir(), "big")
	fillDir(t, big, 5)
	literal := boundsTool([]any{map[string]any{"class": "Directory", "location": big}})

	if _, err := Stage(literal, map[string]any{}, t.TempDir(), StageOptions{}); err == nil || !strings.Contains(err.Error(), "entries to copy") {
		t.Errorf("confined tool literal: err = %v, want the entry limit", err)
	}
	if _, err := Stage(literal, map[string]any{}, t.TempDir(), StageOptions{TrustSources: true}); err != nil {
		t.Errorf("trusted tool literal: %v", err)
	}
	input := map[string]any{"d": map[string]any{"class": "Directory", "path": big, "location": "file://" + big}}
	writable := boundsTool([]any{map[string]any{"entryname": "copy", "entry": "$(inputs.d)", "writable": true}})
	if _, err := Stage(writable, input, t.TempDir(), StageOptions{}); err != nil {
		t.Errorf("writable Directory input: %v", err)
	}

	// Bytes, summed over the entries of one Stage call.
	lowerLiteralCopyLimits(t, 100, 15)
	f1 := filepath.Join(t.TempDir(), "one.txt")
	f2 := filepath.Join(t.TempDir(), "two.txt")
	for _, f := range []string{f1, f2} {
		if err := os.WriteFile(f, []byte("0123456789"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	files := boundsTool([]any{map[string]any{"class": "File", "location": f1}, map[string]any{"class": "File", "location": f2}})
	if _, err := Stage(files, map[string]any{}, t.TempDir(), StageOptions{}); err == nil || !strings.Contains(err.Error(), "bytes to copy") {
		t.Errorf("confined tool literal files: err = %v, want the byte limit", err)
	}
}
