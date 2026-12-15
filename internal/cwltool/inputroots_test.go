//go:build unix

package cwltool

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/me/gowe/internal/toolexec"
	"github.com/me/gowe/pkg/cwl"
)

// A tool default naming a local file outside the input roots is refused
// before anything reads or copies it (here: InitialWorkDirRequirement and
// loadContents).
func TestExecuteTool_DefaultOutsideInputRoots(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "x.txt")
	if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, loadContents := range map[string]bool{"staged": false, "loadContents": true} {
		t.Run(name, func(t *testing.T) {
			tool := &cwl.CommandLineTool{
				ID: "t", Class: "CommandLineTool", BaseCommand: []string{"true"},
				Inputs: map[string]cwl.ToolInputParam{
					"f": {Type: "File", LoadContents: loadContents, Default: map[string]any{"class": "File", "path": outside}},
				},
				Requirements: map[string]any{
					"InitialWorkDirRequirement": map[string]any{
						"listing": []any{map[string]any{"entryname": "got.txt", "entry": "$(inputs.f)"}},
					},
				},
			}
			workDir := t.TempDir()
			cfg := Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), InputRoots: toolexec.NewInputRoots(workDir)}
			_, err := ExecuteTool(context.Background(), cfg, tool, map[string]any{}, workDir)
			if !errors.Is(err, toolexec.ErrInputOutsideRoots) {
				t.Fatalf("err = %v, want the input-root refusal", err)
			}
			if _, err := os.Stat(filepath.Join(workDir, "got.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("got.txt exists (%v): the default was staged", err)
			}
		})
	}
}
