// Package exprtool provides shared CWL ExpressionTool execution logic.
// ExpressionTools evaluate JavaScript expressions to produce outputs.
// Unlike CommandLineTools, they don't run external commands.
package exprtool

import (
	"errors"
	"fmt"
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

	// Files decides which local files loadContents reads (nil: none). An
	// input whose File it may not read fails the evaluation.
	Files *serverfs.Policy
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
	for inputID, inputDef := range tool.Inputs {
		if inputDef.LoadContents {
			if val, exists := processedInputs[inputID]; exists && val != nil {
				loaded, err := applyLoadContents(val, opts.CWLDir, opts.Files)
				if err != nil {
					return nil, fmt.Errorf("input %s: %w", inputID, err)
				}
				processedInputs[inputID] = loaded
			}
		}
	}

	// Create expression context with processed inputs.
	ctx := cwlexpr.NewContext(processedInputs)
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
// feature for File objects. A File that cannot be read is left unchanged; a
// File the policy does not allow, and that carries no contents yet, is an
// error wrapping serverfs.ErrNotPermitted.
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
			data, err := loadcontents.Read(files, path)
			if err != nil {
				if errors.Is(err, serverfs.ErrNotPermitted) && !loadcontents.HasContents(v) {
					return nil, err
				}
				return value, nil // Return unchanged if we can't read.
			}
			if len(data) > loadcontents.MaxSize {
				data = data[:loadcontents.MaxSize]
			}

			// Create a new map with contents field.
			result := make(map[string]any, len(v)+1)
			for k, val := range v {
				result[k] = val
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
