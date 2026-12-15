package scheduler

import (
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"

	"github.com/me/gowe/internal/loadcontents"
	"github.com/me/gowe/internal/parser"
	"github.com/me/gowe/internal/secondaryfiles"
	"github.com/me/gowe/internal/serverfs"
	"github.com/me/gowe/internal/stepinput"
	"github.com/me/gowe/pkg/cwl"
	"github.com/me/gowe/pkg/model"
)

// ResolveTaskInputs populates task.Inputs by resolving each StepInput source
// against either the submission-level workflow inputs or the outputs of upstream
// tasks. It also injects reserved keys (_base_command, _output_globs) from the
// step's inline tool definition when present.
//
// Uses the shared stepinput package to implement full CWL semantics including:
// - Multiple sources (MultipleInputFeatureRequirement)
// - Default values
// - loadContents
// - valueFrom expressions (StepInputExpressionRequirement)
func ResolveTaskInputs(
	task *model.Task,
	step *model.Step,
	submissionInputs map[string]any,
	tasksByStepID map[string]*model.Task,
	expressionLib []string,
	files *serverfs.Policy,
) error {
	// Build stepOutputs from completed upstream tasks.
	stepOutputs := make(map[string]map[string]any)
	for stepID, t := range tasksByStepID {
		if t.State == model.TaskStateSuccess && t.Outputs != nil {
			stepOutputs[stepID] = t.Outputs
		}
	}

	// Convert model.StepInput to stepinput.InputDef.
	inputs := make([]stepinput.InputDef, len(step.In))
	for i, si := range step.In {
		inputs[i] = stepinput.InputDefFromModel(
			si.ID,
			si.Sources,
			si.Source,
			si.Default,
			si.ValueFrom,
			si.LoadContents,
			si.LinkMerge,
			si.PickValue,
		)
	}

	// Use shared resolution logic.
	opts := stepinput.Options{
		ExpressionLib: expressionLib,
		Files:         files,
	}
	if task.SubmissionID != "" {
		// File literals of step defaults go to the submission's private
		// directory (serverfs.LiteralDir).
		opts.LiteralDir = func() (string, error) { return serverfs.LiteralDir(task.SubmissionID) }
	}
	resolved, err := stepinput.ResolveInputs(inputs, submissionInputs, stepOutputs, opts)
	if err != nil {
		return fmt.Errorf("resolve inputs for task %s: %w", task.ID, err)
	}

	// Inject reserved keys from the inline tool definition.
	if step.ToolInline != nil {
		// _base_command: convert []string to []any for JSON compatibility.
		if len(step.ToolInline.BaseCommand) > 0 {
			cmd := make([]any, len(step.ToolInline.BaseCommand))
			for i, s := range step.ToolInline.BaseCommand {
				cmd[i] = s
			}
			resolved["_base_command"] = cmd
		}

		// _output_globs: map output ID → glob pattern for outputs with globs.
		globs := make(map[string]any)
		for _, out := range step.ToolInline.Outputs {
			if out.Glob != "" {
				globs[out.ID] = out.Glob
			}
		}
		if len(globs) > 0 {
			resolved["_output_globs"] = globs
		}
	}

	// _docker_image: inject from step hints if present.
	if step.Hints != nil && step.Hints.DockerImage != "" {
		resolved["_docker_image"] = step.Hints.DockerImage
	}

	// _bvbrc_app_id: inject from step hints if present.
	if step.Hints != nil && step.Hints.BVBRCAppID != "" {
		resolved["_bvbrc_app_id"] = step.Hints.BVBRCAppID
	}

	// Normalize typed values (e.g., wrap string → CWL Directory object).
	if step.ToolInline != nil {
		execType := ""
		if step.Hints != nil {
			execType = string(step.Hints.ExecutorType)
		}
		typeMap := buildInputTypeMap(step.ToolInline.Inputs)
		for k, v := range resolved {
			if cwlType, ok := typeMap[k]; ok {
				resolved[k] = normalizeValue(v, cwlType, execType)
			}
		}
	}

	task.Inputs = resolved
	return nil
}

// buildInputTypeMap creates an ID → CWL type lookup from tool inputs.
func buildInputTypeMap(inputs []model.ToolInput) map[string]string {
	m := make(map[string]string, len(inputs))
	for _, inp := range inputs {
		m[inp.ID] = inp.Type
	}
	return m
}

// normalizeValue wraps raw values in CWL typed objects when needed.
func normalizeValue(val any, cwlType, execType string) any {
	if val == nil {
		return nil
	}
	baseType := strings.TrimSuffix(cwlType, "?")
	if baseType == "Directory" {
		return normalizeDirectory(val, execType)
	}
	return val
}

// normalizeDirectory ensures a value becomes a CWL Directory object
// with a proper URI-schemed location.
//   - string "ws:///path"         → {class: Directory, location: "ws:///path"}
//   - string "/bare/path"         → infer scheme from executor → {class: Directory, location: "ws:///bare/path"}
//   - map with class: "Directory" → pass-through
func normalizeDirectory(val any, execType string) any {
	switch v := val.(type) {
	case string:
		if v == "" {
			return nil
		}
		scheme, _ := cwl.ParseLocationScheme(v)
		if scheme == "" {
			v = cwl.BuildLocation(cwl.InferScheme(execType), v)
		}
		return map[string]any{"class": "Directory", "location": v}
	case map[string]any:
		if v["class"] == "Directory" {
			return v
		}
		if loc, ok := v["location"]; ok {
			return map[string]any{"class": "Directory", "location": loc}
		}
		return val
	default:
		return val
	}
}

// AreDependenciesSatisfied checks whether all upstream dependencies of the
// given task have completed successfully.
//
// Returns:
//   - satisfied=true,  blocked=false  — all deps are SUCCESS (or no deps).
//   - satisfied=false, blocked=true   — a dep is missing, FAILED, or SKIPPED.
//   - satisfied=false, blocked=false  — deps exist but are not yet finished.
func AreDependenciesSatisfied(
	task *model.Task,
	tasksByStepID map[string]*model.Task,
) (satisfied bool, blocked bool) {
	if len(task.DependsOn) == 0 {
		return true, false
	}

	for _, depStepID := range task.DependsOn {
		dep, ok := tasksByStepID[depStepID]
		if !ok {
			return false, true
		}

		switch dep.State {
		case model.TaskStateFailed, model.TaskStateSkipped:
			return false, true
		case model.TaskStateSuccess:
			continue
		default:
			// Still pending, running, etc.
			return false, false
		}
	}

	return true, false
}

// BuildTasksByStepID creates a lookup map from step ID to task pointer.
func BuildTasksByStepID(tasks []*model.Task) map[string]*model.Task {
	m := make(map[string]*model.Task, len(tasks))
	for _, t := range tasks {
		m[t.StepID] = t
	}
	return m
}

// MergeWorkflowInputDefaults merges workflow input defaults with submission inputs.
// Returns a new map with defaults applied for any missing inputs.
func MergeWorkflowInputDefaults(wf *model.Workflow, submissionInputs map[string]any) map[string]any {
	if wf == nil || len(wf.Inputs) == 0 {
		return submissionInputs
	}

	merged := make(map[string]any)

	// Copy provided inputs.
	for k, v := range submissionInputs {
		merged[k] = v
	}

	// Add defaults for missing inputs.
	for _, inp := range wf.Inputs {
		if _, exists := merged[inp.ID]; !exists && inp.Default != nil {
			merged[inp.ID] = inp.Default
		}
	}

	return merged
}

// ResolveWorkflowSecondaryFiles resolves secondaryFiles for workflow inputs based
// on the workflow's input declarations. This should be called after MergeWorkflowInputDefaults.
// Files are looked up only as files allows: one it may not see is not added.
// inherited holds the patterns a parent step listed for a child submission
// (by the child's input names), applied as declared ones.
//
// The second result lists, by workflow input (and record field), the
// patterns the server could not apply because files refused a lookup (not
// a file simply absent below a root): the worker applies them
// (RuntimeHints.SecondaryFilesInputs, stepContents).
func ResolveWorkflowSecondaryFiles(wf *model.Workflow, inputs map[string]any, cwlDir string, files *serverfs.Policy, inherited []model.SecondaryFilesInput) (map[string]any, []model.SecondaryFilesInput) {
	if wf == nil || wf.RawCWL == "" {
		return inputs, nil
	}

	// Parse the workflow to get full CWL input definitions with secondaryFiles.
	p := parser.New(slog.Default())
	graphDoc, err := p.ParseGraph([]byte(wf.RawCWL))
	if err != nil {
		// If parsing fails, return inputs unchanged.
		return inputs, nil
	}

	// Get the workflow definition.
	if graphDoc.Workflow == nil {
		return inputs, nil
	}
	cwlWorkflow := graphDoc.Workflow

	result := make(map[string]any)
	for k, v := range inputs {
		result[k] = v
	}

	var refused []model.SecondaryFilesInput
	resolve := func(inputID, field string, val any, schemas []cwl.SecondaryFileSchema) any {
		schemas = withInherited(schemas, inherited, inputID, field)
		if len(schemas) == 0 {
			return val
		}
		out := secondaryfiles.ResolveForValueStat(val, schemas, cwlDir, nil, files.Stat)
		// Left to the worker only when the server may not look at a
		// primary file itself (a local absolute path the policy refuses);
		// a companion lookup that fails (an expression the server cannot
		// evaluate, a name it cannot stat) is no reason.
		if primaryRefused(val, files) {
			if hasRemoteFile(val) {
				// Remote files are staged alone on the worker: as before,
				// their companions are not resolved.
				slog.Debug("secondaryFiles not left to the worker: the input holds a remote file", "input", inputID)
			} else {
				refused = append(refused, model.SecondaryFilesInput{Input: inputID, Field: field, Patterns: toModelPatterns(schemas)})
			}
		}
		return out
	}

	// Resolve secondaryFiles for each input based on workflow declarations.
	ids := make([]string, 0, len(result))
	for id := range result {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, inputID := range ids {
		val := result[inputID]
		if val == nil {
			continue
		}
		inputDef := cwlWorkflow.Inputs[inputID]

		// Handle secondaryFiles at the input level.
		if len(inputDef.SecondaryFiles) > 0 || len(inputDef.RecordFields) == 0 {
			result[inputID] = resolve(inputID, "", val, inputDef.SecondaryFiles)
			continue
		}

		// Handle record types with field-level secondaryFiles.
		recordVal, ok := val.(map[string]any)
		if !ok {
			continue
		}

		// Create a copy to avoid modifying the original.
		resolvedRecord := make(map[string]any)
		for k, v := range recordVal {
			resolvedRecord[k] = v
		}

		// Resolve secondaryFiles for each field.
		for _, field := range inputDef.RecordFields {
			if fieldVal, exists := resolvedRecord[field.Name]; exists && fieldVal != nil {
				resolvedRecord[field.Name] = resolve(inputID, field.Name, fieldVal, field.SecondaryFiles)
			}
		}
		result[inputID] = resolvedRecord
	}

	return result, refused
}

// primaryRefused reports whether v (a File, or an array of them) holds a
// File with a local absolute path (path, or a file:// location) that files
// refuses.
func primaryRefused(v any, files *serverfs.Policy) bool {
	switch x := v.(type) {
	case []any:
		for _, item := range x {
			if primaryRefused(item, files) {
				return true
			}
		}
	case map[string]any:
		if x["class"] != "File" {
			return false
		}
		p, _ := x["path"].(string)
		if p == "" {
			p, _ = x["location"].(string)
		}
		p = strings.TrimPrefix(p, "file://")
		if p == "" || strings.Contains(p, "://") || !filepath.IsAbs(p) {
			return false
		}
		_, err := files.Stat(p)
		return errors.Is(err, serverfs.ErrNotPermitted)
	}
	return false
}

// hasRemoteFile reports whether v (a File, or an array of them) holds a
// File whose location or path is not a local path (a scheme other than
// file://).
func hasRemoteFile(v any) bool {
	switch x := v.(type) {
	case []any:
		for _, item := range x {
			if hasRemoteFile(item) {
				return true
			}
		}
	case map[string]any:
		if x["class"] != "File" {
			return false
		}
		for _, k := range []string{"location", "path"} {
			if s, ok := x[k].(string); ok && strings.Contains(s, "://") && !strings.HasPrefix(s, "file://") {
				return true
			}
		}
	}
	return false
}

// withInherited returns schemas with the patterns of inherited for
// inputID/field added, without repeating a pattern.
func withInherited(schemas []cwl.SecondaryFileSchema, inherited []model.SecondaryFilesInput, inputID, field string) []cwl.SecondaryFileSchema {
	for _, in := range inherited {
		if in.Input != inputID || in.Field != field {
			continue
		}
		for _, p := range in.Patterns {
			dup := false
			for _, s := range schemas {
				if s.Pattern == p.Pattern {
					dup = true
					break
				}
			}
			if !dup {
				schemas = append(append([]cwl.SecondaryFileSchema(nil), schemas...), cwl.SecondaryFileSchema{Pattern: p.Pattern, Required: p.Required})
			}
		}
	}
	return schemas
}

func toModelPatterns(schemas []cwl.SecondaryFileSchema) []model.SecondaryFilePattern {
	out := make([]model.SecondaryFilePattern, len(schemas))
	for i, s := range schemas {
		out[i] = model.SecondaryFilePattern{Pattern: s.Pattern, Required: s.Required}
	}
	return out
}

// ResolveWorkflowLoadContents applies loadContents for workflow inputs that have it enabled.
// This reads file contents into the File object's "contents" field (64KB limit per CWL spec),
// only from the files the policy allows (nil: none). A File the server
// cannot load (not allowed, not a local file) is passed on marked
// loadcontents.UnavailableKey (loadcontents.ApplyOrMark); a missing or too
// large file leaves the input unchanged, as before. inherited names inputs
// treated as having loadContents (those a parent step listed for a child
// submission). The second result holds every input loadContents applies to.
func ResolveWorkflowLoadContents(wf *model.Workflow, inputs map[string]any, cwlDir string, files *serverfs.Policy, inherited []string) (map[string]any, map[string]bool) {
	withContents := make(map[string]bool)
	for _, id := range inherited {
		withContents[id] = true
	}
	if wf != nil && wf.RawCWL != "" {
		p := parser.New(slog.Default())
		if graphDoc, err := p.ParseGraph([]byte(wf.RawCWL)); err == nil && graphDoc.Workflow != nil {
			for inputID, inputDef := range graphDoc.Workflow.Inputs {
				if inputDef.LoadContents {
					withContents[inputID] = true
				}
			}
		}
	}
	if len(withContents) == 0 {
		return inputs, withContents
	}

	result := make(map[string]any)
	for k, v := range inputs {
		result[k] = v
	}

	for inputID := range withContents {
		val, exists := result[inputID]
		if !exists || val == nil {
			continue
		}
		processed, err := loadcontents.ApplyOrMark(files, val, cwlDir)
		if err != nil {
			slog.Default().Error("loadContents failed", "input_id", inputID, "error", err)
			continue
		}
		if loadcontents.HasUnavailable(processed) {
			slog.Default().Info("loadContents left to the worker: the file is not one the server may read", "input_id", inputID)
		}
		result[inputID] = processed
	}

	return result, withContents
}
