package worker

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/me/gowe/internal/parser"
	"github.com/me/gowe/pkg/model"
)

// An error of the task's preparation is redacted with the task's secrets:
// a secondaryFiles pattern that puts a secret input into a basename does
// not reveal it in the reported error.
func TestPrepareCWLJob_ErrorRedactsSecrets(t *testing.T) {
	const secret = "hunter2-secret-value"
	w := quietWorker(t)
	w.parser = parser.New(slog.Default())
	taskDir := filepath.Join(w.workDir, "task_1")
	tool := map[string]any{
		"cwlVersion": "v1.2", "class": "CommandLineTool", "baseCommand": "true",
		"requirements": []any{map[string]any{"class": "InlineJavascriptRequirement"}},
		"inputs":       map[string]any{"f": map[string]any{"type": "File"}, "pw": map[string]any{"type": "string"}},
		"outputs":      map[string]any{},
	}
	task := &model.Task{
		ID: "task_1", StepInstanceID: "si_1", Tool: tool,
		Job: map[string]any{"f": map[string]any{"class": "File", "path": "/etc/hostname", "basename": "hostname"}},
		RuntimeHints: &model.RuntimeHints{
			SecretInputs: []string{"pw=pw"},
			Secrets:      map[string]string{"pw": secret},
			SecondaryFilesInputs: []model.SecondaryFilesInput{{Input: "f", Patterns: []model.SecondaryFilePattern{{
				Pattern: "${ return {'class': 'File', 'path': '/x', 'basename': '../' + inputs.pw}; }", Required: false}}}},
		},
	}
	_, err := w.prepareCWLJob(context.Background(), task, taskDir, GPUConfig{})
	if err == nil {
		t.Fatal("err = nil, want the basename refusal")
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("error reveals the secret: %v", err)
	}
	if !strings.Contains(err.Error(), "plain file name") {
		t.Errorf("err = %v, want the basename refusal (redacted)", err)
	}
}
