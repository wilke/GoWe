// Package exprtool provides shared CWL ExpressionTool execution logic.
// ExpressionTools evaluate JavaScript expressions to produce outputs.
// Unlike CommandLineTools, they don't run external commands.
package exprtool

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/me/gowe/internal/cwlexpr"
	"github.com/me/gowe/internal/loadcontents"
	"github.com/me/gowe/internal/serverfs"
	"github.com/me/gowe/pkg/cwl"
)

// ExecuteOptions configures ExpressionTool execution.
type ExecuteOptions struct {
	// ExpressionLib contains JavaScript library code from InlineJavascriptRequirement.
	ExpressionLib []string

	// CWLDir is the directory containing the CWL file, used for resolving paths.
	CWLDir string

	// Files decides which local files loadContents reads (nil: none). A
	// File it may not read, or that is not a local file, is marked
	// loadcontents.UnavailableKey: the expression fails only if it reads
	// that File's contents (cwlexpr.ErrContentsUnavailable).
	Files *serverfs.Policy

	// Unavailable is set by a caller whose inputs may hold Files marked
	// loadcontents.UnavailableKey (decided once per step); a mark made by
	// this tool's own loadContents is seen without it.
	Unavailable bool
}

// Execute evaluates a CWL ExpressionTool and returns its outputs.
// ExpressionTools are pure JavaScript computations that don't run external commands.
func Execute(tool *cwl.ExpressionTool, inputs map[string]any, opts ExecuteOptions) (map[string]any, error) {
	// Merge input defaults with provided inputs.
	processedInputs := make(map[string]any)

	// First, apply defaults for inputs not provided.
	for inputID, inputDef := range tool.Inputs {
		if inputDef.Default != nil {
			processedInputs[inputID] = inputDef.Default
		}
	}

	// Then, override with user-provided inputs.
	// For Any type inputs, null means "use default" per CWL spec.
	for inputID, val := range inputs {
		if val == nil {
			// Check if this is an Any type with a default - if so, keep the default.
			if inputDef, ok := tool.Inputs[inputID]; ok {
				if inputDef.Type == "Any" && inputDef.Default != nil {
					continue // Keep the default value.
				}
			}
		}
		processedInputs[inputID] = val
	}

	// Apply loadContents for inputs that have it enabled.
	marked := opts.Unavailable
	for inputID, inputDef := range tool.Inputs {
		if inputDef.LoadContents {
			if val, exists := processedInputs[inputID]; exists && val != nil {
				loaded, err := applyLoadContents(val, opts.CWLDir, opts.Files)
				if err != nil {
					return nil, fmt.Errorf("input %s: %w", inputID, err)
				}
				processedInputs[inputID] = loaded
				marked = marked || loadcontents.HasUnavailable(loaded)
			}
		}
	}

	// Create expression context with processed inputs.
	ctx := cwlexpr.NewContext(processedInputs).WithUnavailable(marked)
	evaluator := cwlexpr.NewEvaluator(opts.ExpressionLib)

	// Evaluate the expression.
	result, err := evaluator.Evaluate(tool.Expression, ctx)
	if err != nil {
		return nil, fmt.Errorf("evaluate expression: %w", err)
	}

	// The expression should return an object with output field names.
	outputs, ok := result.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expression did not return an object, got %T", result)
	}

	return outputs, nil
}

// applyLoadContents reads the first 64 KiB of a file and adds it to the contents field,
// reading only the files the policy allows. This implements CWL's loadContents
// feature for File objects. A File that does not exist is left unchanged; a
// File that cannot be read for another reason (not allowed by the policy,
// not a local file, not a regular file) and carries no contents yet is
// returned marked loadcontents.UnavailableKey.
func applyLoadContents(value any, cwlDir string, files *serverfs.Policy) (any, error) {
	switch v := value.(type) {
	case map[string]any:
		// Check if this is a File object.
		if class, ok := v["class"].(string); ok && class == "File" {
			// Get the file path.
			path := ""
			if p, ok := v["path"].(string); ok {
				path = p
			} else if p, ok := v["location"].(string); ok {
				path = p
			}
			// A marked File is judged again (the mark is never trusted).
			if path == "" {
				return value, nil
			}

			// Handle file:// URLs.
			if strings.HasPrefix(path, "file://") {
				path = strings.TrimPrefix(path, "file://")
			}

			// Make path absolute if needed.
			if !filepath.IsAbs(path) && cwlDir != "" {
				path = filepath.Join(cwlDir, path)
			}

			// Read up to 64 KiB of the file.
			var data []byte
			var err error
			if strings.Contains(path, "://") {
				err = serverfs.ErrNotLocal
			} else {
				data, err = loadcontents.Read(files, path)
			}
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) || loadcontents.HasContents(v) || loadcontents.IsUnavailable(v) {
					return value, nil // Return unchanged if it does not exist.
				}
				marked := make(map[string]any, len(v)+1)
				for k, val := range v {
					marked[k] = val
				}
				marked[loadcontents.UnavailableKey] = true
				return marked, nil
			}
			if len(data) > loadcontents.MaxSize {
				data = data[:loadcontents.MaxSize]
			}

			// Create a new map with contents field.
			result := make(map[string]any, len(v)+1)
			for k, val := range v {
				if k != loadcontents.UnavailableKey {
					result[k] = val
				}
			}
			result["contents"] = string(data)
			return result, nil
		}
		return value, nil
	case []any:
		// Handle arrays of files.
		result := make([]any, len(v))
		for i, item := range v {
			loaded, err := applyLoadContents(item, cwlDir, files)
			if err != nil {
				return nil, err
			}
			result[i] = loaded
		}
		return result, nil
	default:
		return value, nil
	}
}
