// Package stepinput provides shared step input resolution logic for CWL workflows.
// It implements the CWL semantics for resolving step inputs including:
// - Source resolution from workflow inputs or upstream step outputs
// - Default value fallback
// - loadContents for reading file contents
// - valueFrom expression evaluation
package stepinput

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/me/gowe/internal/cwlexpr"
	"github.com/me/gowe/internal/cwloutput"
	"github.com/me/gowe/internal/fileliteral"
	"github.com/me/gowe/internal/loadcontents"
	"github.com/me/gowe/internal/serverfs"
)

// InputDef represents a step input definition with all CWL semantics.
type InputDef struct {
	ID           string   // Input parameter ID
	Sources      []string // Source references (workflow inputs or step/output)
	Default      any      // Default value if sources resolve to nil
	ValueFrom    string   // Expression to transform input
	LoadContents bool     // Read file contents before valueFrom
	LinkMerge    string   // merge_nested (default) or merge_flattened
	PickValue    string   // "first_non_null", "the_only_non_null", or "all_non_null"
}

// Options configures step input resolution.
type Options struct {
	CWLDir           string   // Directory for resolving relative paths
	ExpressionLib    []string // JavaScript library from InlineJavascriptRequirement
	SkipAllValueFrom bool     // Skip all valueFrom evaluation (used for scatter steps)

	// Files decides which local files loadContents reads (nil: none).
	Files *serverfs.Policy
	// LiteralDir, when set, gives the directory below which a file literal
	// in a step input default is materialized (each in a fresh
	// subdirectory) instead of the shared $TMPDIR/cwl-literals; on error
	// the literal is left with its contents only (tool execution writes it).
	LiteralDir func() (string, error)
}

// ResolveInputs resolves step inputs following CWL semantics:
// 1. Resolve source(s) from workflow inputs or upstream step outputs
// 2. Apply default if value is nil
// 3. Apply loadContents to read file contents
// 4. Evaluate valueFrom expression
//
// Returns a map of input ID to resolved value.
func ResolveInputs(
	inputs []InputDef,
	workflowInputs map[string]any,
	stepOutputs map[string]map[string]any,
	opts Options,
) (map[string]any, error) {
	resolved := make(map[string]any, len(inputs))

	// First pass: resolve sources, apply pickValue, and apply defaults.
	//
	// pickValue is resolved here — before defaults and before any scatter
	// split — so that: (1) a nil source is never masked by a default that
	// should not apply once pickValue has made a selection, and (2) scatter
	// steps (which read the resolved value straight out of this map, see
	// scheduler.dispatchScatterStep) see the final flat picked value/array
	// rather than the raw multi-source shape (e.g. `[null, [...]]`).
	for _, inp := range inputs {
		var value any
		if len(inp.Sources) == 1 {
			// Single source - value is the resolved source. A single source
			// with pickValue set means the (possibly scattered) producer's
			// output is itself an array to pick across (CWL "pickValue on a
			// single source" case, mirroring cwloutput.CollectWorkflowOutputs).
			v := ResolveSource(inp.Sources[0], workflowInputs, stepOutputs)
			if inp.PickValue != "" {
				values := []any{v}
				if arr, ok := v.([]any); ok {
					values = arr
				}
				picked, err := cwloutput.ApplyPickValue(values, inp.PickValue)
				if err != nil {
					return nil, fmt.Errorf("input %s: %w", inp.ID, err)
				}
				v = picked
			} else if inp.LinkMerge != "" {
				// An explicit linkMerge applies even to a single source
				// (CWL v1.2 WorkflowStepInput; cwltool applies linkMerge
				// whenever it is set): merge_nested wraps the value in a
				// one-element list, merge_flattened flattens it. Without
				// this, `source: [x]` + `linkMerge: merge_nested` handed a
				// File to a File[] input (conformance count-lines19-wf,
				// exposed by input type validation, #273).
				v = cwloutput.ApplyLinkMerge([]any{v}, inp.LinkMerge)
			}
			value = v
		} else if len(inp.Sources) > 1 {
			// Multiple sources (MultipleInputFeatureRequirement) - value is array of resolved sources.
			values := make([]any, len(inp.Sources))
			for i, src := range inp.Sources {
				values[i] = ResolveSource(src, workflowInputs, stepOutputs)
			}
			// Apply linkMerge: merge_flattened flattens nested arrays into a single array.
			// Default (merge_nested) keeps them as-is.
			merged := cwloutput.ApplyLinkMerge(values, inp.LinkMerge)
			if inp.PickValue != "" {
				picked, err := cwloutput.ApplyPickValue(merged, inp.PickValue)
				if err != nil {
					return nil, fmt.Errorf("input %s: %w", inp.ID, err)
				}
				value = picked
			} else {
				value = merged
			}
		}

		// Apply default if source resolved to nil.
		if value == nil && inp.Default != nil {
			// A mark in a default is never trusted.
			value = resolveDefaultValueIn(loadcontents.StripUnavailable(inp.Default), opts.CWLDir, opts.LiteralDir)
		}

		resolved[inp.ID] = value
	}

	// Second pass: apply loadContents before valueFrom.
	// This happens before valueFrom so expressions can access self.contents.
	// A File the server cannot read is passed on marked
	// loadcontents.UnavailableKey (see ApplyLoadContents).
	for _, inp := range inputs {
		if inp.LoadContents {
			if val := resolved[inp.ID]; val != nil {
				loaded, err := ApplyLoadContents(val, opts.CWLDir, opts.Files)
				if err != nil {
					return nil, fmt.Errorf("input %s: %w", inp.ID, err)
				}
				resolved[inp.ID] = loaded
			}
		}
	}

	// Third pass: evaluate valueFrom expressions.
	// Per CWL spec, `inputs` provides the source-resolved values (before valueFrom transformation),
	// so all valueFrom expressions see the same snapshot of input values. See CWL v1.2,
	// section "WorkflowStepInput" and the definition of "valueFrom" for the precise semantics.
	if err := evaluateValueFromExpressions(inputs, resolved, workflowInputs, opts); err != nil {
		return nil, err
	}

	return resolved, nil
}

// ResolveSource resolves a source reference to its value.
// Handles both workflow input references ("input_id") and
// step output references ("step_id/output_id").
func ResolveSource(source string, workflowInputs map[string]any, stepOutputs map[string]map[string]any) any {
	if source == "" {
		return nil
	}

	// Check if it's a step output reference (step_id/output_id).
	if idx := strings.Index(source, "/"); idx >= 0 {
		stepID := source[:idx]
		outputID := source[idx+1:]
		if outputs, ok := stepOutputs[stepID]; ok {
			return outputs[outputID]
		}
		return nil
	}

	// Otherwise it's a workflow input reference.
	return workflowInputs[source]
}

// ResolveDefaultValue resolves a default value, handling File/Directory objects specially.
// File and Directory paths are resolved relative to the CWL file directory.
func ResolveDefaultValue(v any, cwlDir string) any {
	return resolveDefaultValueIn(v, cwlDir, nil)
}

// resolveDefaultValueIn is ResolveDefaultValue with literals materialized
// below literalDir (Options.LiteralDir) when it is set.
func resolveDefaultValueIn(v any, cwlDir string, literalDir func() (string, error)) any {
	switch val := v.(type) {
	case map[string]any:
		if class, ok := val["class"].(string); ok {
			if class == "File" || class == "Directory" {
				// Resolve File/Directory paths relative to CWL file.
				return resolveFileObject(val, cwlDir, literalDir)
			}
		}
		// Recursively resolve nested maps.
		resolved := make(map[string]any)
		for k, v := range val {
			resolved[k] = resolveDefaultValueIn(v, cwlDir, literalDir)
		}
		return resolved
	case []any:
		resolved := make([]any, len(val))
		for i, item := range val {
			resolved[i] = resolveDefaultValueIn(item, cwlDir, literalDir)
		}
		return resolved
	default:
		return v
	}
}

// resolveFileObject resolves paths in a File or Directory object relative to cwlDir.
// It also handles file literals (File objects with contents but no path/location).
func resolveFileObject(obj map[string]any, cwlDir string, literalDir func() (string, error)) map[string]any {
	result := make(map[string]any, len(obj))
	for k, v := range obj {
		result[k] = v
	}

	// Handle file literals: File objects with "contents" but no path/location.
	// These need to be materialized as actual files before execution.
	if literalDir != nil {
		if dir, err := literalDir(); err == nil {
			_, _ = fileliteral.MaterializeRecursiveIn(result, dir)
		}
	} else if _, err := fileliteral.MaterializeFileObject(result); err != nil {
		// Log error but continue - file literals are not critical.
		_ = err
	}

	// Resolve location or path.
	for _, key := range []string{"location", "path"} {
		if loc, ok := result[key].(string); ok && loc != "" {
			// Handle file:// URLs.
			path := loc
			if strings.HasPrefix(path, "file://") {
				path = strings.TrimPrefix(path, "file://")
			}
			// Make relative paths absolute.
			if !filepath.IsAbs(path) && cwlDir != "" {
				path = filepath.Join(cwlDir, path)
			}
			result[key] = path
			// Also set the other key for completeness.
			if key == "location" && result["path"] == nil {
				result["path"] = path
			} else if key == "path" && result["location"] == nil {
				result["location"] = "file://" + path
			}
		}
	}

	// Recursively resolve Directory listings (may contain file literals).
	if listing, ok := result["listing"].([]any); ok {
		for i, item := range listing {
			if itemMap, ok := item.(map[string]any); ok {
				listing[i] = resolveFileObject(itemMap, cwlDir, literalDir)
			}
		}
	}

	// Recursively resolve secondaryFiles.
	if sf, ok := result["secondaryFiles"].([]any); ok {
		resolved := make([]any, len(sf))
		for i, f := range sf {
			if fmap, ok := f.(map[string]any); ok {
				resolved[i] = resolveFileObject(fmap, cwlDir, literalDir)
			} else {
				resolved[i] = f
			}
		}
		result["secondaryFiles"] = resolved
	}

	return result
}

// ApplyLoadContents reads a file of at most 64 KiB and adds it to the contents field
// (a larger file is an error, loadcontents.ErrTooLarge),
// reading only the files the policy allows (a nil policy allows none).
// This implements CWL's loadContents feature for File objects.
//
// A File that does not exist is left unchanged. A File that cannot be read
// for another reason (not allowed by the policy, not a local file, not a
// regular file) and carries no contents yet is returned marked
// loadcontents.UnavailableKey: an expression reading its contents fails
// (cwlexpr.ErrContentsUnavailable), a worker task loads them itself
// (RuntimeHints.LoadContentsInputs).
func ApplyLoadContents(value any, cwlDir string, files *serverfs.Policy) (any, error) {
	switch v := value.(type) {
	case map[string]any:
		// Check if this is a File object.
		if class, ok := v["class"].(string); ok && class == "File" {
			// Candidate paths: "path" first, then "location" as fallback —
			// a worker task's local path may be gone (task-dir cleanup)
			// while the staged location is still readable.
			var candidates []string
			if p, ok := v["path"].(string); ok && p != "" {
				candidates = append(candidates, p)
			}
			if p, ok := v["location"].(string); ok && p != "" {
				candidates = append(candidates, p)
			}
			// A marked File is judged again (the mark is never trusted).
			if len(candidates) == 0 {
				return value, nil
			}

			// Read up to 64 KiB of the first readable candidate.
			var data []byte
			var err error
			var read string
			unreadable := false
			for _, path := range candidates {
				// Handle file:// URLs.
				path = strings.TrimPrefix(path, "file://")
				// Make path absolute if needed.
				if !filepath.IsAbs(path) && cwlDir != "" {
					path = filepath.Join(cwlDir, path)
				}
				if strings.Contains(path, "://") {
					err = serverfs.ErrNotLocal
				} else if data, err = loadcontents.Read(files, path); err == nil {
					read = path
					break
				}
				if !errors.Is(err, fs.ErrNotExist) {
					unreadable = true
				}
			}
			if err != nil {
				if unreadable && !loadcontents.HasContents(v) && !loadcontents.IsUnavailable(v) {
					marked := make(map[string]any, len(v)+1)
					for k, val := range v {
						marked[k] = val
					}
					marked[loadcontents.UnavailableKey] = true
					return marked, nil
				}
				return value, nil // Return unchanged if it does not exist.
			}
			if len(data) > loadcontents.MaxSize {
				return nil, fmt.Errorf("loadContents: file %q %w", read, loadcontents.ErrTooLarge)
			}

			// Create a new map with contents field.
			result := make(map[string]any, len(v)+1)
			for k, val := range v {
				if k == loadcontents.UnavailableKey {
					continue
				}
				result[k] = val
			}
			result["contents"] = string(data)
			return result, nil
		}
		return value, nil
	case []any:
		// Handle arrays of files.
		var firstErr error
		result := make([]any, len(v))
		for i, item := range v {
			var err error
			result[i], err = ApplyLoadContents(item, cwlDir, files)
			if err != nil && firstErr == nil {
				firstErr = err
			}
		}
		return result, firstErr
	default:
		return value, nil
	}
}

// evaluateValueFromExpressions evaluates valueFrom expressions on inputs.
func evaluateValueFromExpressions(
	inputs []InputDef,
	resolved map[string]any,
	workflowInputs map[string]any,
	opts Options,
) error {
	// For scatter steps, skip all valueFrom — it's applied per-iteration later.
	if opts.SkipAllValueFrom {
		return nil
	}

	// Check if any inputs have valueFrom.
	hasValueFrom := false
	for _, inp := range inputs {
		if inp.ValueFrom != "" {
			hasValueFrom = true
			break
		}
	}
	if !hasValueFrom {
		return nil
	}

	// Create evaluator.
	evaluator := cwlexpr.NewEvaluator(opts.ExpressionLib)

	// Build the inputs context: workflow inputs as base, step inputs override.
	// This snapshot is used for ALL valueFrom evaluations (not updated between them).
	inputsCtx := make(map[string]any)
	for k, v := range workflowInputs {
		inputsCtx[k] = v
	}
	for k, v := range resolved {
		inputsCtx[k] = v
	}

	// Files whose loadContents the server did not apply are looked for
	// once for all the step's expressions.
	marked := loadcontents.HasUnavailable(inputsCtx)

	// Evaluate each valueFrom expression.
	for _, inp := range inputs {
		if inp.ValueFrom == "" {
			continue
		}
		self := resolved[inp.ID]
		ctx := cwlexpr.NewContext(inputsCtx).WithSelf(self).WithUnavailable(marked)
		evaluated, err := evaluator.Evaluate(inp.ValueFrom, ctx)
		if err != nil {
			return fmt.Errorf("input %s valueFrom: %w", inp.ID, err)
		}
		resolved[inp.ID] = evaluated
		// Note: We intentionally do NOT update inputsCtx here.
		// Per CWL spec, `inputs` in valueFrom expressions should contain the
		// source-resolved values (before valueFrom), not transformed values.
	}
	return nil
}

// InputDefFromModel creates an InputDef from model.StepInput fields.
// This is a convenience function for converting from the model representation.
func InputDefFromModel(id string, sources []string, source string, defaultVal any, valueFrom string, loadContents bool, linkMerge string, pickValue string) InputDef {
	// Prefer Sources array, fall back to splitting comma-separated Source.
	srcs := sources
	if len(srcs) == 0 && source != "" {
		srcs = strings.Split(source, ",")
	}
	return InputDef{
		ID:           id,
		Sources:      srcs,
		Default:      defaultVal,
		ValueFrom:    valueFrom,
		LoadContents: loadContents,
		LinkMerge:    linkMerge,
		PickValue:    pickValue,
	}
}
