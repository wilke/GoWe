// Package secondaryfiles provides resolution and validation of CWL secondary files.
// This is used by both cwl-runner and the distributed execution engine.
package secondaryfiles

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/me/gowe/internal/cwlexpr"
	"github.com/me/gowe/pkg/cwl"
)

// ResolveForTool resolves secondary files for all tool inputs based on tool declarations.
// It discovers secondary files on disk based on patterns defined in the tool.
func ResolveForTool(tool *cwl.CommandLineTool, inputs map[string]any, cwlDir string) map[string]any {
	result := make(map[string]any)

	// Copy all inputs first.
	for k, v := range inputs {
		result[k] = v
	}

	// Build a map of SchemaDefRequirement type names to their record fields.
	schemaTypes := extractSchemaRecordFields(tool)

	// Resolve secondaryFiles for each input based on tool's input definitions.
	for inputID, inputDef := range tool.Inputs {
		val, exists := result[inputID]
		if !exists || val == nil {
			continue
		}

		// Handle secondaryFiles at the input level.
		if len(inputDef.SecondaryFiles) > 0 {
			// Pass all inputs so expressions can reference other inputs.
			result[inputID] = ResolveForValueWithInputs(val, inputDef.SecondaryFiles, cwlDir, result)
			continue
		}

		// Handle record types with field-level secondaryFiles.
		recordFields := inputDef.RecordFields
		if len(recordFields) == 0 {
			// Look up SchemaDefRequirement types if the input references one.
			if sf, found := schemaTypes[inputDef.Type]; found {
				recordFields = sf
			}
		}

		if len(recordFields) > 0 {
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
			for _, field := range recordFields {
				if len(field.SecondaryFiles) == 0 {
					continue
				}
				if fieldVal, exists := resolvedRecord[field.Name]; exists && fieldVal != nil {
					resolvedRecord[field.Name] = ResolveForValueWithInputs(fieldVal, field.SecondaryFiles, cwlDir, result)
				}
			}
			result[inputID] = resolvedRecord
		}
	}

	return result
}

// extractSchemaRecordFields builds a map of type name → record fields
// from the tool's SchemaDefRequirement.
func extractSchemaRecordFields(tool *cwl.CommandLineTool) map[string][]cwl.RecordField {
	schemaTypes := make(map[string][]cwl.RecordField)

	reqRaw, ok := tool.Requirements["SchemaDefRequirement"]
	if !ok {
		return schemaTypes
	}

	reqMap, ok := reqRaw.(map[string]any)
	if !ok {
		return schemaTypes
	}

	types, ok := reqMap["types"].([]any)
	if !ok {
		return schemaTypes
	}

	for _, t := range types {
		typeDef, ok := t.(map[string]any)
		if !ok {
			continue
		}

		typeName, _ := typeDef["name"].(string)
		typeType, _ := typeDef["type"].(string)
		if typeName == "" || typeType != "record" {
			continue
		}

		fields, ok := typeDef["fields"].(map[string]any)
		if !ok {
			// Fields might be an array.
			if fieldsArr, ok := typeDef["fields"].([]any); ok {
				fields = make(map[string]any)
				for _, f := range fieldsArr {
					if fm, ok := f.(map[string]any); ok {
						if name, ok := fm["name"].(string); ok {
							fields[name] = fm
						}
					}
				}
			}
		}
		if fields == nil {
			continue
		}

		var recordFields []cwl.RecordField
		for fieldName, fieldDef := range fields {
			fm, ok := fieldDef.(map[string]any)
			if !ok {
				continue
			}

			var secFiles []cwl.SecondaryFileSchema
			if sf := fm["secondaryFiles"]; sf != nil {
				secFiles = parseSecondaryFilesRaw(sf)
			}

			if len(secFiles) > 0 {
				recordFields = append(recordFields, cwl.RecordField{
					Name:           fieldName,
					SecondaryFiles: secFiles,
				})
			}
		}

		if len(recordFields) > 0 {
			schemaTypes[typeName] = recordFields
		}
	}

	return schemaTypes
}

// parseSecondaryFilesRaw parses secondaryFiles from a raw value.
func parseSecondaryFilesRaw(v any) []cwl.SecondaryFileSchema {
	switch sf := v.(type) {
	case string:
		return []cwl.SecondaryFileSchema{{Pattern: sf}}
	case map[string]any:
		pattern, _ := sf["pattern"].(string)
		if pattern != "" {
			return []cwl.SecondaryFileSchema{{Pattern: pattern}}
		}
	case []any:
		var result []cwl.SecondaryFileSchema
		for _, item := range sf {
			result = append(result, parseSecondaryFilesRaw(item)...)
		}
		return result
	}
	return nil
}

// ResolveForInputDefs resolves secondary files using workflow InputParam definitions.
// This is the workflow/generic equivalent of ResolveForTool.
func ResolveForInputDefs(inputDefs map[string]cwl.InputParam, inputs map[string]any, cwlDir string) map[string]any {
	result := make(map[string]any)
	for k, v := range inputs {
		result[k] = v
	}

	for inputID, inputDef := range inputDefs {
		val, exists := result[inputID]
		if !exists || val == nil {
			continue
		}

		if len(inputDef.SecondaryFiles) > 0 {
			result[inputID] = ResolveForValueWithInputs(val, inputDef.SecondaryFiles, cwlDir, result)
			continue
		}

		if len(inputDef.RecordFields) > 0 {
			recordVal, ok := val.(map[string]any)
			if !ok {
				continue
			}
			resolvedRecord := make(map[string]any)
			for k, v := range recordVal {
				resolvedRecord[k] = v
			}
			for _, field := range inputDef.RecordFields {
				if len(field.SecondaryFiles) == 0 {
					continue
				}
				if fieldVal, exists := resolvedRecord[field.Name]; exists && fieldVal != nil {
					resolvedRecord[field.Name] = ResolveForValueWithInputs(fieldVal, field.SecondaryFiles, cwlDir, result)
				}
			}
			result[inputID] = resolvedRecord
		}
	}

	return result
}

// ResolveForValue resolves secondary files for a File or array of Files.
// This can be used for both tool inputs and workflow inputs.
func ResolveForValue(val any, schemas []cwl.SecondaryFileSchema, cwlDir string) any {
	return ResolveForValueWithInputs(val, schemas, cwlDir, nil)
}

// ResolveForValueWithInputs resolves secondary files with access to all inputs.
// This is needed for expressions that reference $(inputs.xxx).
func ResolveForValueWithInputs(val any, schemas []cwl.SecondaryFileSchema, cwlDir string, inputs map[string]any) any {
	return ResolveForValueStat(val, schemas, cwlDir, inputs, os.Stat)
}

// ResolveForValueStat is ResolveForValueWithInputs looking files up through
// stat only. The server passes its file policy's Stat, so that it learns
// nothing about files outside the directories it may read.
func ResolveForValueStat(val any, schemas []cwl.SecondaryFileSchema, cwlDir string, inputs map[string]any, stat func(string) (fs.FileInfo, error)) any {
	switch v := val.(type) {
	case map[string]any:
		if class, ok := v["class"].(string); ok && class == "File" {
			return resolveForFileStat(v, schemas, cwlDir, inputs, stat)
		}
		return v

	case []any:
		result := make([]any, len(v))
		for i, item := range v {
			result[i] = ResolveForValueStat(item, schemas, cwlDir, inputs, stat)
		}
		return result

	default:
		return val
	}
}

// resolveForFile adds secondary files to a File object based on patterns.
func resolveForFile(fileObj map[string]any, schemas []cwl.SecondaryFileSchema, cwlDir string) map[string]any {
	return resolveForFileWithInputs(fileObj, schemas, cwlDir, nil)
}

// ResolveForFileWithInputs adds secondary files to a File object based on patterns.
// The inputs parameter is used for expressions that reference $(inputs.xxx).
func ResolveForFileWithInputs(fileObj map[string]any, schemas []cwl.SecondaryFileSchema, cwlDir string, inputs map[string]any) map[string]any {
	return resolveForFileWithInputs(fileObj, schemas, cwlDir, inputs)
}

// resolveForFileWithInputs is the internal implementation.
func resolveForFileWithInputs(fileObj map[string]any, schemas []cwl.SecondaryFileSchema, cwlDir string, inputs map[string]any) map[string]any {
	return resolveForFileStat(fileObj, schemas, cwlDir, inputs, os.Stat)
}

func resolveForFileStat(fileObj map[string]any, schemas []cwl.SecondaryFileSchema, cwlDir string, inputs map[string]any, stat func(string) (fs.FileInfo, error)) map[string]any {
	// Create a copy to avoid modifying the original.
	result := make(map[string]any)
	for k, v := range fileObj {
		result[k] = v
	}

	// Get the file's path or location.
	var filePath string
	if p, ok := result["path"].(string); ok {
		filePath = p
	} else if loc, ok := result["location"].(string); ok {
		filePath = strings.TrimPrefix(loc, "file://")
	}
	if filePath == "" {
		return result
	}

	// Resolve relative paths.
	if !filepath.IsAbs(filePath) {
		filePath = filepath.Join(cwlDir, filePath)
	}

	// Get existing secondary files (if any).
	var secondaryFiles []any
	if existing, ok := result["secondaryFiles"].([]any); ok {
		secondaryFiles = existing
	}

	// Add secondary files based on patterns.
	basename := filepath.Base(filePath)
	dir := filepath.Dir(filePath)

	for _, schema := range schemas {
		// Try to evaluate the pattern as an expression that returns File objects.
		if cwlexpr.IsExpression(schema.Pattern) {
			evaluator := cwlexpr.NewEvaluator(nil)
			ctx := cwlexpr.NewContext(inputs).WithSelf(result)
			exprResult, err := evaluator.Evaluate(schema.Pattern, ctx)
			if err == nil {
				// Handle expression results that return File objects.
				fileObjs := extractFileObjects(exprResult, cwlDir, stat)
				secondaryFiles = append(secondaryFiles, fileObjs...)
				continue
			}
			// Fall through to standard pattern handling if expression fails.
		}

		secFileName := ComputeSecondaryFileName(basename, schema.Pattern, result, inputs)

		// Skip empty names (expression evaluation failed or returned nil).
		if secFileName == "" {
			continue
		}

		secPath := filepath.Join(dir, secFileName)

		// Check if the secondary file exists.
		info, err := stat(secPath)
		if err != nil {
			// File doesn't exist - skip (validation will catch this later if required).
			continue
		}

		// Create the secondary file object.
		secFileObj := map[string]any{
			"class":    "File",
			"path":     secPath,
			"basename": secFileName,
			"location": "file://" + secPath,
		}

		// Add file metadata.
		secFileObj["size"] = info.Size()

		secondaryFiles = append(secondaryFiles, secFileObj)
	}

	if len(secondaryFiles) > 0 {
		result["secondaryFiles"] = secondaryFiles
	}

	return result
}

// extractFileObjects extracts File objects from an expression result.
// The result can be a single File object, an array of File objects, or nil.
func extractFileObjects(result any, cwlDir string, stat func(string) (fs.FileInfo, error)) []any {
	var files []any

	switch v := result.(type) {
	case nil:
		// Null result - no secondary files.
		return nil
	case map[string]any:
		// Single File object.
		if class, ok := v["class"].(string); ok && class == "File" {
			files = append(files, resolveFileObj(v, cwlDir, stat))
		}
	case []any:
		// Array of File objects.
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if class, ok := m["class"].(string); ok && class == "File" {
					files = append(files, resolveFileObj(m, cwlDir, stat))
				}
			}
		}
	}

	return files
}

// resolveFileObj resolves paths in a File object and adds metadata.
func resolveFileObj(fileObj map[string]any, cwlDir string, stat func(string) (fs.FileInfo, error)) map[string]any {
	result := make(map[string]any)
	for k, v := range fileObj {
		result[k] = v
	}

	// Resolve location to path.
	var filePath string
	if loc, ok := result["location"].(string); ok {
		filePath = strings.TrimPrefix(loc, "file://")
	} else if p, ok := result["path"].(string); ok {
		filePath = p
	}

	// Resolve relative paths.
	if filePath != "" && !filepath.IsAbs(filePath) {
		filePath = filepath.Join(cwlDir, filePath)
	}

	if filePath != "" {
		result["path"] = filePath
		result["location"] = "file://" + filePath

		// Use basename from object if provided, otherwise derive from path.
		if _, ok := result["basename"].(string); !ok {
			result["basename"] = filepath.Base(filePath)
		}

		// Add file metadata.
		if info, err := stat(filePath); err == nil {
			result["size"] = info.Size()
		}
	}

	return result
}

// ValidateInput checks that required secondary files are present for a tool input.
// It handles both direct file inputs and record fields with secondaryFiles requirements.
// allInputs is passed to evaluate expressions that reference $(inputs.xxx).
func ValidateInput(inputID string, inputDef cwl.ToolInputParam, val any, allInputs map[string]any) error {
	// Check if input parameter has secondaryFiles requirements.
	if len(inputDef.SecondaryFiles) > 0 {
		if err := checkFileHasSecondaryFiles(inputID, val, inputDef.SecondaryFiles, allInputs); err != nil {
			return err
		}
	}

	// Check if record fields have secondaryFiles requirements.
	if len(inputDef.RecordFields) > 0 {
		recordVal, ok := val.(map[string]any)
		if !ok {
			return nil // Not a record value, nothing to validate.
		}

		for _, field := range inputDef.RecordFields {
			if len(field.SecondaryFiles) == 0 {
				continue
			}

			fieldVal, exists := recordVal[field.Name]
			if !exists || fieldVal == nil {
				continue
			}

			fieldPath := inputID + "." + field.Name
			if err := checkFileHasSecondaryFiles(fieldPath, fieldVal, field.SecondaryFiles, allInputs); err != nil {
				return err
			}
		}
	}

	return nil
}

// checkFileHasSecondaryFiles validates that a File value has the required secondary files.
func checkFileHasSecondaryFiles(path string, val any, required []cwl.SecondaryFileSchema, allInputs map[string]any) error {
	switch v := val.(type) {
	case map[string]any:
		// Single File object.
		if class, ok := v["class"].(string); ok && class == "File" {
			return validateFileSecondaryFiles(path, v, required, allInputs)
		}
		return nil

	case []any:
		// Array of Files.
		for i, item := range v {
			itemPath := fmt.Sprintf("%s[%d]", path, i)
			if err := checkFileHasSecondaryFiles(itemPath, item, required, allInputs); err != nil {
				return err
			}
		}
		return nil

	default:
		return nil
	}
}

// validateFileSecondaryFiles checks that a single File object has the required secondary files.
func validateFileSecondaryFiles(path string, fileObj map[string]any, required []cwl.SecondaryFileSchema, allInputs map[string]any) error {
	// Get the list of secondary files attached to this file.
	// Prefer explicit "basename" property over derived basename from location/path.
	existingSecondary := make(map[string]bool)
	if secFiles, ok := fileObj["secondaryFiles"].([]any); ok {
		for _, sf := range secFiles {
			if sfMap, ok := sf.(map[string]any); ok {
				// Check for explicit basename first (expression-generated files may rename).
				if bn, ok := sfMap["basename"].(string); ok {
					existingSecondary[bn] = true
				} else if loc, ok := sfMap["location"].(string); ok {
					existingSecondary[filepath.Base(loc)] = true
				} else if p, ok := sfMap["path"].(string); ok {
					existingSecondary[filepath.Base(p)] = true
				}
			}
		}
	}

	// Get the basename of the primary file.
	var basename string
	if b, ok := fileObj["basename"].(string); ok {
		basename = b
	} else if loc, ok := fileObj["location"].(string); ok {
		basename = filepath.Base(loc)
	} else if p, ok := fileObj["path"].(string); ok {
		basename = filepath.Base(p)
	}

	// Check each required secondary file.
	for _, schema := range required {
		// Skip if required is explicitly false or evaluates to false.
		isRequired := true
		switch req := schema.Required.(type) {
		case bool:
			isRequired = req
		case nil:
			// nil means required (default behavior)
			isRequired = true
		case string:
			// Expression - evaluate it.
			if cwlexpr.IsExpression(req) {
				evaluator := cwlexpr.NewEvaluator(nil)
				ctx := cwlexpr.NewContext(allInputs).WithSelf(fileObj)
				result, err := evaluator.Evaluate(req, ctx)
				if err == nil {
					switch v := result.(type) {
					case bool:
						isRequired = v
					case nil:
						// Undefined/null result means not required
						isRequired = false
					default:
						// Treat truthy/falsy: only explicit false or nil means not required
						isRequired = result != nil && result != false
					}
				} else {
					// Expression evaluation failed - treat as not required
					isRequired = false
				}
			}
		}
		if !isRequired {
			continue
		}

		// Compute the expected secondary file name.
		expectedName := ComputeSecondaryFileName(basename, schema.Pattern, fileObj, allInputs)

		// Skip empty names (expression evaluation failed or returned nil).
		if expectedName == "" {
			continue
		}

		if !existingSecondary[expectedName] {
			return fmt.Errorf("input %q: missing required secondary file %q (pattern: %s)", path, expectedName, schema.Pattern)
		}
	}

	return nil
}

// ComputeSecondaryFileName computes the secondary file name from a base name and pattern.
// If the pattern is a JavaScript expression, it evaluates it with 'self' set to the file object.
// inputs is optional and used for expressions that reference $(inputs.xxx).
func ComputeSecondaryFileName(basename, pattern string, fileObj map[string]any, inputs map[string]any) string {
	// Check if this is a JavaScript expression.
	if cwlexpr.IsExpression(pattern) {
		// Evaluate the expression with 'self' set to the file object.
		evaluator := cwlexpr.NewEvaluator(nil)
		ctx := cwlexpr.NewContext(inputs).WithSelf(fileObj)
		result, err := evaluator.Evaluate(pattern, ctx)
		if err != nil {
			// Fall back to treating it as a literal if evaluation fails.
			return basename + pattern
		}

		// Handle the result.
		switch v := result.(type) {
		case string:
			return v
		case map[string]any:
			// File object returned - extract the path.
			if p, ok := v["path"].(string); ok {
				return filepath.Base(p)
			}
			if bn, ok := v["basename"].(string); ok {
				return bn
			}
		case []any:
			// Array of results - take the first string.
			for _, item := range v {
				if s, ok := item.(string); ok {
					return s
				}
				if m, ok := item.(map[string]any); ok {
					if bn, ok := m["basename"].(string); ok {
						return bn
					}
				}
			}
		}
		// If we can't extract a name, return empty.
		return ""
	}

	// Handle caret pattern (replace extension).
	if strings.HasPrefix(pattern, "^") {
		// Count carets and remove that many extensions.
		carets := 0
		for strings.HasPrefix(pattern[carets:], "^") {
			carets++
		}
		suffix := pattern[carets:]

		// Remove extensions.
		name := basename
		for i := 0; i < carets; i++ {
			ext := filepath.Ext(name)
			if ext == "" {
				break
			}
			name = name[:len(name)-len(ext)]
		}
		return name + suffix
	}

	// Simple suffix pattern.
	return basename + pattern
}
