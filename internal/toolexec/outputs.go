package toolexec

import (
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/me/gowe/internal/cwlexpr"
	"github.com/me/gowe/internal/cwloutput"
	"github.com/me/gowe/internal/validate"
	"github.com/me/gowe/pkg/cwl"
)

// CollectOutputs collects tool outputs from the working directory and then
// validates them against the declared output types (#279/#310): a missing or
// null required output, or a value that does not match its declared type,
// fails; undeclared cwl.output.json keys are dropped with a WARN.
// This function is exported so that both cwl-runner and worker can use it.
func (e *Executor) CollectOutputs(tool *cwl.CommandLineTool, workDir string, inputs map[string]any, exitCode int, outDir string, namespaces map[string]string) (map[string]any, error) {
	outputs, err := e.collectOutputs(tool, workDir, inputs, exitCode, outDir, namespaces)
	if err != nil {
		return nil, err
	}
	return validate.ToolOutputs(tool, outputs, e.logger)
}

// collectOutputs collects tool outputs from the working directory.
// exitCode is passed for use in outputEval via runtime.exitCode.
// (see CollectOutputs for the validated entry point)
func (e *Executor) collectOutputs(tool *cwl.CommandLineTool, workDir string, inputs map[string]any, exitCode int, outDir string, namespaces map[string]string) (map[string]any, error) {
	outputs := make(map[string]any)

	// Check for cwl.output.json first - per CWL spec, if this file exists,
	// it provides THE complete output object.
	cwlOutputPath := filepath.Join(workDir, "cwl.output.json")
	if data, err := os.ReadFile(cwlOutputPath); err == nil {
		if err := json.Unmarshal(data, &outputs); err != nil {
			return nil, fmt.Errorf("parse cwl.output.json: %w", err)
		}
		// Process File/Directory objects to resolve paths and add metadata.
		if err := e.processOutputObjects(outputs, workDir); err != nil {
			return nil, err
		}
		if err := e.checkOutputs(outputs, workDir); err != nil {
			return nil, err
		}
		// A hand-written cwl.output.json can declare a basename that
		// disagrees with the file it names on disk; honor basename (#212).
		if err := cwloutput.NormalizeOutputFiles(outputs, workDir); err != nil {
			return nil, fmt.Errorf("normalize output file basenames: %w", err)
		}
		// Check again what the renames left.
		if err := e.checkOutputs(outputs, workDir); err != nil {
			return nil, err
		}
		return outputs, nil
	}

	// Collect outputs based on type and outputBinding.
	for outputID, output := range tool.Outputs {

		// Handle stdout type - check tool.Stdout or use default filename
		if output.Type == "stdout" {
			stdoutFile := tool.Stdout
			if stdoutFile == "" {
				stdoutFile = "cwl.stdout.txt" // default CWL stdout filename
			} else if cwlexpr.IsExpression(stdoutFile) {
				// Evaluate stdout filename expression.
				ctx := cwlexpr.NewContext(inputs)
				evaluator := cwlexpr.NewEvaluator(nil)
				evaluated, err := evaluator.EvaluateString(stdoutFile, ctx)
				if err == nil {
					stdoutFile = evaluated
				}
			}
			stdoutPath := filepath.Join(workDir, stdoutFile)
			if err := e.refuse("stdout file", stdoutPath); err != nil {
				return nil, fmt.Errorf("output %s: %w", outputID, err)
			}
			if fileInfo, err := os.Stat(stdoutPath); err == nil && !fileInfo.IsDir() {
				fileObj, err := createFileObject(stdoutPath, false)
				if err != nil {
					return nil, fmt.Errorf("output %s: %w", outputID, err)
				}
				// Apply format if specified.
				applyOutputFormat(fileObj, output.Format, inputs, namespaces)
				outputs[outputID] = fileObj
				continue
			}
		}

		// Handle stderr type - check tool.Stderr or use default filename
		if output.Type == "stderr" {
			stderrFile := tool.Stderr
			if stderrFile == "" {
				stderrFile = "cwl.stderr.txt" // default CWL stderr filename
			} else if cwlexpr.IsExpression(stderrFile) {
				// Evaluate stderr filename expression.
				ctx := cwlexpr.NewContext(inputs)
				evaluator := cwlexpr.NewEvaluator(nil)
				evaluated, err := evaluator.EvaluateString(stderrFile, ctx)
				if err == nil {
					stderrFile = evaluated
				}
			}
			stderrPath := filepath.Join(workDir, stderrFile)
			if err := e.refuse("stderr file", stderrPath); err != nil {
				return nil, fmt.Errorf("output %s: %w", outputID, err)
			}
			if fileInfo, err := os.Stat(stderrPath); err == nil && !fileInfo.IsDir() {
				fileObj, err := createFileObject(stderrPath, false)
				if err != nil {
					return nil, fmt.Errorf("output %s: %w", outputID, err)
				}
				// Apply format if specified.
				applyOutputFormat(fileObj, output.Format, inputs, namespaces)
				outputs[outputID] = fileObj
				continue
			}
		}

		// Handle record type.
		// If the record has an outputBinding (with outputEval), use that.
		// Otherwise, fall back to field-level outputBindings.
		if output.Type == "record" {
			if output.OutputBinding != nil && output.OutputBinding.OutputEval != "" {
				// Record-level outputEval - evaluate it to get the whole record.
				collected, err := e.collectOutputBinding(output.OutputBinding, output.Type, workDir, inputs, tool, exitCode, outDir)
				if err != nil {
					return nil, fmt.Errorf("output %s: %w", outputID, err)
				}
				// Process File objects in the record to add checksum, size, etc.
				if recordMap, ok := collected.(map[string]any); ok {
					for fieldName, fieldValue := range recordMap {
						if fileMap, ok := fieldValue.(map[string]any); ok {
							if class, _ := fileMap["class"].(string); class == "File" {
								p, err := e.checkObject(fileMap, workDir)
								if err != nil {
									return nil, fmt.Errorf("output %s: %w", outputID, err)
								}
								if p != "" {
									// Read the path checked (a relative
									// one is taken in workDir).
									fileMap["path"] = p
								}
								processedFile, err := processOutputFileObject(fileMap)
								if err == nil {
									recordMap[fieldName] = processedFile
								}
							}
						}
					}
				}
				outputs[outputID] = collected
				continue
			}
			if len(output.OutputRecordFields) > 0 {
				recordOutput, err := e.collectRecordOutput(output.OutputRecordFields, workDir, inputs, tool, exitCode, outDir, namespaces)
				if err != nil {
					return nil, fmt.Errorf("output %s: %w", outputID, err)
				}
				outputs[outputID] = recordOutput
				continue
			}
		}

		// Handle standard outputBinding
		if output.OutputBinding == nil {
			outputs[outputID] = nil
			continue
		}

		// Long-form types (list unions, {type: array, ...} maps) leave Type
		// empty; fall back to the normalized TypeSchema so the optional /
		// array decisions see them. Shorthand types keep using Type.
		var outType any = output.Type
		if output.Type == "" && output.TypeSchema != nil {
			outType = output.TypeSchema
		}
		collected, err := e.collectOutputBinding(output.OutputBinding, outType, workDir, inputs, tool, exitCode, outDir)
		if err != nil {
			return nil, fmt.Errorf("output %s: %w", outputID, err)
		}

		// Add secondaryFiles to collected output.
		if len(output.SecondaryFiles) > 0 {
			collected, err = e.addSecondaryFilesToOutput(collected, output.SecondaryFiles, workDir, inputs)
			if err != nil {
				return nil, fmt.Errorf("output %s: %w", outputID, err)
			}
		}

		// Apply format to collected File objects.
		applyFormatToOutput(collected, output.Format, inputs, namespaces)
		outputs[outputID] = collected
	}

	// Every collected File/Directory must resolve inside the task's
	// directories or to an input of the job (outputEval results included).
	if err := e.checkOutputs(outputs, workDir); err != nil {
		return nil, err
	}

	// outputEval may have mutated a File's basename in memory without the
	// staged file following it (#212). Per the CWL spec basename is
	// authoritative for a materialized file, so rename on disk to match and
	// keep path/location/nameroot/nameext consistent. Scoped to workDir so
	// outputEval returning a passthrough input File (staged elsewhere) is
	// never renamed.
	if err := cwloutput.NormalizeOutputFiles(outputs, workDir); err != nil {
		return nil, fmt.Errorf("normalize output file basenames: %w", err)
	}
	// Check again what the renames left.
	if err := e.checkOutputs(outputs, workDir); err != nil {
		return nil, err
	}

	return outputs, nil
}

// collectRecordOutput collects output for a record type with field-level outputBindings.
func (e *Executor) collectRecordOutput(fields []cwl.OutputRecordField, workDir string, inputs map[string]any, tool *cwl.CommandLineTool, exitCode int, outDir string, namespaces map[string]string) (map[string]any, error) {
	record := make(map[string]any)

	for _, field := range fields {
		if field.OutputBinding == nil {
			record[field.Name] = nil
			continue
		}

		collected, err := e.collectOutputBinding(field.OutputBinding, field.Type, workDir, inputs, tool, exitCode, outDir)
		if err != nil {
			return nil, fmt.Errorf("field %s: %w", field.Name, err)
		}

		// Add secondaryFiles to collected File objects.
		if len(field.SecondaryFiles) > 0 {
			collected, err = e.addSecondaryFilesToOutput(collected, field.SecondaryFiles, workDir, inputs)
			if err != nil {
				return nil, fmt.Errorf("field %s: %w", field.Name, err)
			}
		}

		// Apply format to collected File objects.
		if field.Format != nil {
			applyFormatToOutput(collected, field.Format, inputs, namespaces)
		}

		record[field.Name] = collected
	}

	return record, nil
}

// addSecondaryFilesToOutput adds secondary files to File objects in the output.
func (e *Executor) addSecondaryFilesToOutput(output any, schemas []cwl.SecondaryFileSchema, workDir string, inputs map[string]any) (any, error) {
	switch v := output.(type) {
	case map[string]any:
		if class, ok := v["class"].(string); ok && class == "File" {
			// Add secondary files to this File object.
			if err := e.addSecondaryFiles(v, schemas, workDir, inputs); err != nil {
				return nil, err
			}
		}
		return v, nil

	case []map[string]any:
		// Process each File object in the array.
		for _, item := range v {
			if class, ok := item["class"].(string); ok && class == "File" {
				if err := e.addSecondaryFiles(item, schemas, workDir, inputs); err != nil {
					return nil, err
				}
			}
		}
		return v, nil

	case []any:
		// Process each item in the array.
		for i, item := range v {
			r, err := e.addSecondaryFilesToOutput(item, schemas, workDir, inputs)
			if err != nil {
				return nil, err
			}
			v[i] = r
		}
		return v, nil

	default:
		return output, nil
	}
}

// addSecondaryFiles adds secondary files to a File object. A secondary file
// that resolves outside the task's directories and the job's inputs is an
// error; a missing one is skipped.
func (e *Executor) addSecondaryFiles(fileObj map[string]any, schemas []cwl.SecondaryFileSchema, workDir string, inputs map[string]any) error {
	path, ok := fileObj["path"].(string)
	if !ok {
		return nil
	}

	var secondaryFiles []any
	for _, schema := range schemas {
		pattern := schema.Pattern
		if pattern == "" {
			continue
		}

		// Collect paths to add for this pattern (may be multiple for array results).
		var pathsToAdd []string

		// Check if pattern is a JavaScript expression.
		if cwlexpr.IsExpression(pattern) {
			// Evaluate the expression with 'self' set to the file object.
			evaluator := cwlexpr.NewEvaluator(nil)
			ctx := cwlexpr.NewContext(inputs).WithSelf(fileObj)
			result, err := evaluator.Evaluate(pattern, ctx)
			if err != nil {
				e.logger.Debug("failed to evaluate secondaryFiles expression", "pattern", pattern, "error", err)
				continue
			}

			// Extract the secondary file results from the expression.
			sfResults := extractSecondaryFileResults(result, filepath.Dir(path))
			for _, sfr := range sfResults {
				if sfr.path == "" {
					continue
				}
				if err := e.refuse("secondary file", sfr.path); err != nil {
					return err
				}

				// Check if secondary file/directory exists.
				info, err := os.Stat(sfr.path)
				if err != nil {
					continue // Skip missing secondary files.
				}

				// Create File or Directory object.
				var secObj map[string]any
				if info.IsDir() {
					secObj, err = e.createDirectoryObject(sfr.path)
				} else {
					secObj, err = createFileObject(sfr.path, false)
				}
				if err != nil {
					continue
				}

				// Apply custom basename if specified.
				if sfr.basename != "" && sfr.basename != filepath.Base(sfr.path) {
					dir := filepath.Dir(sfr.path)
					renamedPath := filepath.Join(dir, sfr.basename)

					// Create symlink with the renamed basename pointing to the actual file.
					// This ensures the file exists at the declared location.
					if _, err := os.Lstat(renamedPath); os.IsNotExist(err) {
						// Create symlink: renamedPath -> actual file
						if err := os.Symlink(filepath.Base(sfr.path), renamedPath); err != nil {
							e.logger.Debug("failed to create symlink for renamed secondary file",
								"from", renamedPath, "to", sfr.path, "error", err)
						}
					}

					// Update the object to use the renamed path.
					secObj["basename"] = sfr.basename
					secObj["path"] = renamedPath
					secObj["location"] = "file://" + renamedPath
					secObj["dirname"] = dir
					// Update nameroot and nameext based on custom basename.
					ext := filepath.Ext(sfr.basename)
					secObj["nameext"] = ext
					secObj["nameroot"] = strings.TrimSuffix(sfr.basename, ext)
				}

				secondaryFiles = append(secondaryFiles, secObj)
			}
			continue
		} else {
			// Apply pattern to derive secondary file path.
			// Pattern starting with ^ means remove extension first.
			secondaryPath := path
			for strings.HasPrefix(pattern, "^") {
				// Remove one extension.
				ext := filepath.Ext(secondaryPath)
				if ext != "" {
					secondaryPath = strings.TrimSuffix(secondaryPath, ext)
				}
				pattern = strings.TrimPrefix(pattern, "^")
			}
			secondaryPath = secondaryPath + pattern
			pathsToAdd = append(pathsToAdd, secondaryPath)
		}

		// Add each path as a secondary file or directory.
		for _, secondaryPath := range pathsToAdd {
			if secondaryPath == "" {
				continue
			}
			if err := e.refuse("secondary file", secondaryPath); err != nil {
				return err
			}

			// Check if secondary file/directory exists.
			info, err := os.Stat(secondaryPath)
			if err != nil {
				continue // Skip missing secondary files.
			}

			// Create File or Directory object.
			var secObj map[string]any
			if info.IsDir() {
				secObj, err = e.createDirectoryObject(secondaryPath)
			} else {
				secObj, err = createFileObject(secondaryPath, false)
			}
			if err != nil {
				continue
			}
			secondaryFiles = append(secondaryFiles, secObj)
		}
	}

	if len(secondaryFiles) > 0 {
		fileObj["secondaryFiles"] = secondaryFiles
	}
	return nil
}

// secondaryFileResult represents a secondary file from an expression result.
// It contains the path to the actual file and optionally a custom basename.
type secondaryFileResult struct {
	path     string // The actual file path on disk.
	basename string // Custom basename (if different from path's basename).
}

// extractSecondaryFileResults extracts secondary file info from an expression result.
// The result can be a string, File object, or array of strings/File objects.
func extractSecondaryFileResults(result any, baseDir string) []secondaryFileResult {
	var results []secondaryFileResult

	switch v := result.(type) {
	case string:
		// Result is a filename - construct full path in same directory.
		results = append(results, secondaryFileResult{
			path: filepath.Join(baseDir, v),
		})
	case map[string]any:
		// Result is a File object - extract path and basename.
		var filePath string
		if p, ok := v["path"].(string); ok {
			filePath = p
		} else if loc, ok := v["location"].(string); ok {
			filePath = strings.TrimPrefix(loc, "file://")
		} else if bn, ok := v["basename"].(string); ok {
			filePath = filepath.Join(baseDir, bn)
		}
		if filePath != "" {
			sfr := secondaryFileResult{path: filePath}
			// Preserve custom basename if different from derived basename.
			if bn, ok := v["basename"].(string); ok {
				sfr.basename = bn
			}
			results = append(results, sfr)
		}
	case []any:
		// Array of results - process each element.
		for _, item := range v {
			results = append(results, extractSecondaryFileResults(item, baseDir)...)
		}
	}

	return results
}

// extractSecondaryPaths extracts file paths from an expression result.
// The result can be a string, File object, or array of strings/File objects.
// Deprecated: Use extractSecondaryFileResults for full File object support.
func extractSecondaryPaths(result any, baseDir string) []string {
	var paths []string
	for _, sfr := range extractSecondaryFileResults(result, baseDir) {
		paths = append(paths, sfr.path)
	}
	return paths
}

// collectOutputBinding collects files matching an output binding.
func (e *Executor) collectOutputBinding(binding *cwl.OutputBinding, outputType any, workDir string, inputs map[string]any, tool *cwl.CommandLineTool, exitCode int, outDir string) (any, error) {
	// If there's an outputEval but no glob, evaluate it directly with self=null.
	if binding.Glob == nil {
		if binding.OutputEval != "" {
			ctx := cwlexpr.NewContext(inputs)
			ctx = ctx.WithSelf(nil)
			runtime := cwlexpr.DefaultRuntimeContext()
			// Per CWL spec, runtime.outdir is the designated output directory where
			// the command writes its outputs - this is workDir, not the top-level outDir.
			runtime.OutDir = workDir
			runtime.ExitCode = exitCode
			ctx = ctx.WithRuntime(runtime)
			ctx = ctx.WithOutputEval() // Enable exitCode access

			evaluator := cwlexpr.NewEvaluator(nil)
			return evaluator.Evaluate(binding.OutputEval, ctx)
		}
		return nil, nil
	}

	// Evaluate glob patterns.
	patterns := getGlobPatterns(binding.Glob, inputs, tool, workDir)
	if len(patterns) == 0 {
		return nil, nil
	}

	// Check if output type is Directory.
	expectDirectory := isDirectoryType(outputType)
	expectFile := isFileType(outputType)

	var collected []map[string]any
	for _, pattern := range patterns {
		// Determine the glob path - use absolute path if pattern is already absolute
		// or starts with workDir, otherwise join with workDir.
		var globPath string
		if filepath.IsAbs(pattern) {
			globPath = pattern
		} else if strings.HasPrefix(pattern, workDir) {
			globPath = pattern
		} else {
			globPath = filepath.Join(workDir, pattern)
		}
		matches, err := filepath.Glob(globPath)
		if err != nil {
			return nil, fmt.Errorf("glob %s: %w", pattern, err)
		}

		for _, match := range matches {
			// Per CWL spec, outputs must be captured from within the output directory.
			// Files outside the working directory should be rejected.
			absMatch, _ := filepath.Abs(match)
			absWorkDir, _ := filepath.Abs(workDir)
			if !strings.HasPrefix(absMatch, absWorkDir+string(filepath.Separator)) && absMatch != absWorkDir {
				return nil, fmt.Errorf("output glob %q matched path %q which is outside the output directory", pattern, match)
			}

			// CWL spec: if a tool creates a symlink in the output directory pointing
			// outside it, the engine must raise an error. Skip symlinks that existed
			// before tool execution (e.g., from IWDR staging).
			if linfo, lErr := os.Lstat(match); lErr == nil && linfo.Mode()&os.ModeSymlink != 0 {
				absMatchSym, _ := filepath.Abs(match)
				if !e.preExistingSymlinks[absMatchSym] {
					resolved, rErr := filepath.EvalSymlinks(match)
					if rErr == nil {
						absResolved, _ := filepath.Abs(resolved)
						if !strings.HasPrefix(absResolved, absWorkDir+string(filepath.Separator)) && absResolved != absWorkDir {
							return nil, fmt.Errorf("output glob %q matched symlink %q pointing to %q which is outside the output directory", pattern, match, resolved)
						}
					}
				}
			}

			// Worker and server executors: a match must resolve inside the
			// task's directories or to an input of the job (e.g. not through
			// a directory link the tool made).
			if err := e.refuse("match", match); err != nil {
				return nil, fmt.Errorf("output glob %q: %w", pattern, err)
			}

			info, statErr := os.Stat(match)
			if statErr != nil {
				return nil, statErr
			}

			// Type checking: raise error if types don't match.
			// Skip type check when outputEval is present, as the expression can transform the type.
			if binding.OutputEval == "" {
				if expectFile && info.IsDir() {
					return nil, fmt.Errorf("type error: output type is File but glob matched directory %q", match)
				}
				if expectDirectory && !info.IsDir() {
					return nil, fmt.Errorf("type error: output type is Directory but glob matched file %q", match)
				}
			}

			var obj map[string]any
			var err error
			if info.IsDir() {
				// Use loadListing from outputBinding if specified.
				loadListing := binding.LoadListing
				if loadListing == "" {
					loadListing = "deep_listing" // Default to deep_listing for directories.
				}
				obj, err = e.createDirectoryObjectWithListing(match, loadListing)
			} else {
				obj, err = createFileObject(match, binding.LoadContents)
			}
			if err != nil {
				return nil, err
			}
			collected = append(collected, obj)
		}
	}

	// Apply outputEval if present.
	if binding.OutputEval != "" {
		ctx := cwlexpr.NewContext(inputs)
		ctx = ctx.WithSelf(collected)
		runtime := cwlexpr.DefaultRuntimeContext()
		// Per CWL spec, runtime.outdir is the designated output directory.
		runtime.OutDir = workDir
		runtime.ExitCode = exitCode
		ctx = ctx.WithRuntime(runtime)
		ctx = ctx.WithOutputEval() // Enable exitCode access

		evaluator := cwlexpr.NewEvaluator(nil)
		return evaluator.Evaluate(binding.OutputEval, ctx)
	}

	// Check if output type is an array type.
	isArrayType := isArrayOutputType(outputType)

	// Return single file or array based on type.
	if isArrayType {
		// Always return array for array types (empty, never nil).
		if collected == nil {
			collected = []map[string]any{}
		}
		return collected, nil
	}
	if len(collected) == 0 && isOptionalType(outputType) {
		return nil, nil
	}
	if len(collected) > 0 && unionHasArray(outputType) {
		// Optional array ("File[]?", ["null", array]): a single match is
		// still a one-element array.
		return collected, nil
	}
	if len(collected) == 1 {
		return collected[0], nil
	}
	return collected, nil
}

// getGlobPatterns extracts glob patterns from the binding.
func getGlobPatterns(glob any, inputs map[string]any, tool *cwl.CommandLineTool, workDir string) []string {
	switch g := glob.(type) {
	case string:
		// Check if it's an expression.
		if cwlexpr.IsExpression(g) {
			ctx := cwlexpr.NewContext(inputs)
			runtime := cwlexpr.DefaultRuntimeContext()
			runtime.OutDir = workDir
			ctx = ctx.WithRuntime(runtime)
			evaluator := cwlexpr.NewEvaluator(nil)
			result, err := evaluator.Evaluate(g, ctx)
			if err != nil {
				return nil
			}
			return getGlobPatterns(result, inputs, tool, workDir)
		}
		return []string{g}
	case []string:
		return g
	case []any:
		var patterns []string
		for _, item := range g {
			if s, ok := item.(string); ok {
				patterns = append(patterns, s)
			}
		}
		return patterns
	}
	return nil
}

// createFileObject creates a CWL File object from a path.
func createFileObject(path string, loadContents bool) (map[string]any, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}

	absPath, _ := filepath.Abs(path)
	basename := filepath.Base(path)
	nameroot, nameext := splitNameExtension(basename)

	// Compute SHA1 checksum.
	checksum, err := computeChecksum(path)
	if err != nil {
		return nil, fmt.Errorf("compute checksum: %w", err)
	}

	obj := map[string]any{
		"class":    "File",
		"location": "file://" + absPath,
		"path":     absPath,
		"basename": basename,
		"dirname":  filepath.Dir(absPath),
		"nameroot": nameroot,
		"nameext":  nameext,
		"size":     info.Size(),
		"checksum": checksum,
	}

	if loadContents {
		// CWL spec: loadContents is limited to 64KB (65536 bytes).
		const maxLoadContentsSize = 64 * 1024
		if info.Size() > maxLoadContentsSize {
			return nil, fmt.Errorf("loadContents: file %q is %d bytes, exceeds 64KB limit", path, info.Size())
		}
		content, err := loadFileContents(path)
		if err != nil {
			return nil, err
		}
		obj["contents"] = content
	}

	return obj, nil
}

// computeChecksum computes the SHA1 checksum of a file.
func computeChecksum(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha1.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}

	return fmt.Sprintf("sha1$%x", h.Sum(nil)), nil
}

// processOutputFileObject processes a File object (e.g., from outputEval) to add missing fields.
// It adds checksum, size, location, etc. based on the path field.
func processOutputFileObject(fileObj map[string]any) (map[string]any, error) {
	// Get the file path.
	path, _ := fileObj["path"].(string)
	if path == "" {
		if loc, ok := fileObj["location"].(string); ok {
			path = strings.TrimPrefix(loc, "file://")
		}
	}
	if path == "" {
		return fileObj, nil // No path to process.
	}

	// Stat the file.
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}

	absPath, _ := filepath.Abs(path)

	// outputEval (or a hand-authored record-typed File object) may already
	// carry a basename/nameroot/nameext that intentionally differs from the
	// on-disk path — that's a rename NormalizeOutputFiles (invoked by the
	// caller after this function returns) honors by renaming the file on
	// disk. Only derive these from path when the object doesn't already
	// carry a non-empty value, so we don't silently discard the rename here
	// (#214; mirror image of #212's bug, which was in the opposite
	// direction).
	basename := filepath.Base(path)
	if v, ok := fileObj["basename"].(string); ok && v != "" {
		basename = v
	}
	nameroot, nameext := splitNameExtension(basename)
	if v, ok := fileObj["nameroot"].(string); ok && v != "" {
		nameroot = v
	}
	if v, ok := fileObj["nameext"].(string); ok && v != "" {
		nameext = v
	}

	// Compute checksum.
	checksum, err := computeChecksum(path)
	if err != nil {
		return nil, err
	}

	// Build the complete file object.
	result := map[string]any{
		"class":    "File",
		"location": "file://" + absPath,
		"path":     absPath,
		"basename": basename,
		"dirname":  filepath.Dir(absPath),
		"nameroot": nameroot,
		"nameext":  nameext,
		"size":     info.Size(),
		"checksum": checksum,
	}

	// Preserve any existing fields like format, secondaryFiles, etc.
	for k, v := range fileObj {
		if _, exists := result[k]; !exists {
			result[k] = v
		}
	}

	return result, nil
}

// splitNameExtension splits a filename into nameroot and nameext.
func splitNameExtension(basename string) (string, string) {
	for i := len(basename) - 1; i > 0; i-- {
		if basename[i] == '.' {
			return basename[:i], basename[i:]
		}
	}
	return basename, ""
}

// loadFileContents loads the first 64KB of a file.
func loadFileContents(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	// Read up to 64KB.
	buf := make([]byte, 64*1024)
	n, err := f.Read(buf)
	if err != nil && err != io.EOF {
		return "", err
	}
	return string(buf[:n]), nil
}

// processOutputObjects recursively processes File/Directory objects in outputs
// to resolve relative paths and add metadata (checksum, size, etc.).
// A File that resolves outside the task's directories and the job's inputs
// is an error (before anything is read from it).
func (e *Executor) processOutputObjects(outputs map[string]any, workDir string) error {
	for k, v := range outputs {
		r, err := e.processOutputValue(v, workDir)
		if err != nil {
			return fmt.Errorf("output %s: %w", k, err)
		}
		outputs[k] = r
	}
	return nil
}

// processOutputValue processes a single output value recursively.
func (e *Executor) processOutputValue(v any, workDir string) (any, error) {
	switch val := v.(type) {
	case map[string]any:
		if class, ok := val["class"].(string); ok && class == "File" {
			return e.processFileOutput(val, workDir)
		}
		if class, ok := val["class"].(string); ok && class == "Directory" {
			return processDirectoryOutput(val, workDir), nil
		}
		// Recursively process nested maps.
		for k, item := range val {
			r, err := e.processOutputValue(item, workDir)
			if err != nil {
				return nil, err
			}
			val[k] = r
		}
		return val, nil
	case []any:
		for i, item := range val {
			r, err := e.processOutputValue(item, workDir)
			if err != nil {
				return nil, err
			}
			val[i] = r
		}
		return val, nil
	default:
		return v, nil
	}
}

// processFileOutput processes a File object from cwl.output.json.
// Resolves relative paths and adds metadata.
func (e *Executor) processFileOutput(obj map[string]any, workDir string) (map[string]any, error) {
	// Translate container paths to host paths.
	// Standard CWL container working directory is /var/spool/cwl.
	containerWorkDir := "/var/spool/cwl"

	translatePath := func(p string) string {
		if strings.HasPrefix(p, containerWorkDir+"/") {
			return filepath.Join(workDir, strings.TrimPrefix(p, containerWorkDir+"/"))
		}
		if strings.HasPrefix(p, containerWorkDir) && len(p) == len(containerWorkDir) {
			return workDir
		}
		if !filepath.IsAbs(p) {
			return filepath.Join(workDir, p)
		}
		return p
	}

	// Resolve path (may be container path or relative path).
	if path, ok := obj["path"].(string); ok {
		obj["path"] = translatePath(path)
	}

	// Resolve location (may be container path, file:// URL, or relative path).
	if loc, ok := obj["location"].(string); ok {
		if strings.HasPrefix(loc, "file://") {
			// Handle file:// URLs with container paths.
			filePath := strings.TrimPrefix(loc, "file://")
			obj["location"] = "file://" + translatePath(filePath)
		} else if !strings.Contains(loc, "://") {
			obj["location"] = translatePath(loc)
		}
	}

	// If location is not set but path is, derive location.
	if _, hasLoc := obj["location"]; !hasLoc {
		if path, ok := obj["path"].(string); ok {
			obj["location"] = path
		}
	}

	// Get the actual path for metadata.
	path := ""
	if p, ok := obj["path"].(string); ok {
		path = p
	} else if loc, ok := obj["location"].(string); ok {
		path = loc
	}

	if path == "" {
		return obj, nil
	}
	if err := e.refuse("File", path); err != nil {
		return nil, err
	}

	// Add file metadata if not present.
	info, err := os.Stat(path)
	if err != nil {
		return obj, nil
	}

	if _, hasSize := obj["size"]; !hasSize {
		obj["size"] = info.Size()
	}

	if _, hasChecksum := obj["checksum"]; !hasChecksum {
		checksum, err := computeChecksum(path)
		if err == nil {
			obj["checksum"] = checksum
		}
	}

	if _, hasBasename := obj["basename"]; !hasBasename {
		obj["basename"] = filepath.Base(path)
	}

	return obj, nil
}

// processDirectoryOutput processes a Directory object from cwl.output.json.
func processDirectoryOutput(obj map[string]any, workDir string) map[string]any {
	// Translate container paths to host paths.
	containerWorkDir := "/var/spool/cwl"

	translatePath := func(p string) string {
		if strings.HasPrefix(p, containerWorkDir+"/") {
			return filepath.Join(workDir, strings.TrimPrefix(p, containerWorkDir+"/"))
		}
		if strings.HasPrefix(p, containerWorkDir) && len(p) == len(containerWorkDir) {
			return workDir
		}
		if !filepath.IsAbs(p) {
			return filepath.Join(workDir, p)
		}
		return p
	}

	// Resolve path (may be container path or relative path).
	if path, ok := obj["path"].(string); ok {
		obj["path"] = translatePath(path)
	}

	// Resolve location (may be container path, file:// URL, or relative path).
	if loc, ok := obj["location"].(string); ok {
		if strings.HasPrefix(loc, "file://") {
			// Handle file:// URLs with container paths.
			filePath := strings.TrimPrefix(loc, "file://")
			obj["location"] = "file://" + translatePath(filePath)
		} else if !strings.Contains(loc, "://") {
			obj["location"] = translatePath(loc)
		}
	}

	// If location is not set but path is, derive location.
	if _, hasLoc := obj["location"]; !hasLoc {
		if path, ok := obj["path"].(string); ok {
			obj["location"] = path
		}
	}

	return obj
}

// createDirectoryObject creates a CWL Directory object from a path.
// loadListing controls whether to populate the listing field:
// - "no_listing" or "": don't include listing
// - "shallow_listing": include only immediate children without recursive directory listings
// - "deep_listing": include full recursive listing
func (e *Executor) createDirectoryObject(path string) (map[string]any, error) {
	return e.createDirectoryObjectWithListing(path, "deep_listing")
}

// createDirectoryObjectWithListing creates a CWL Directory object with specified loadListing behavior.
// A listing entry that resolves outside the task's directories and the job's
// inputs is an error (before it is read).
func (e *Executor) createDirectoryObjectWithListing(path string, loadListing string) (map[string]any, error) {
	absPath, _ := filepath.Abs(path)
	basename := filepath.Base(path)

	obj := map[string]any{
		"class":    "Directory",
		"location": "file://" + absPath,
		"path":     absPath,
		"basename": basename,
	}

	// Handle loadListing behavior.
	if loadListing == "" || loadListing == "no_listing" {
		return obj, nil
	}

	// Build listing of directory contents.
	entries, err := os.ReadDir(path)
	if err != nil {
		return obj, nil // Return without listing if can't read directory.
	}

	var listing []map[string]any
	for _, entry := range entries {
		entryPath := filepath.Join(path, entry.Name())
		if err := e.refuse("Directory listing entry", entryPath); err != nil {
			return nil, err
		}
		if entry.IsDir() {
			var dirObj map[string]any
			var err error
			if loadListing == "deep_listing" {
				// Recursive listing for deep_listing.
				dirObj, err = e.createDirectoryObjectWithListing(entryPath, loadListing)
			} else {
				// shallow_listing: don't recurse into subdirectories.
				dirObj, err = e.createDirectoryObjectWithListing(entryPath, "no_listing")
			}
			if err == nil {
				listing = append(listing, dirObj)
			}
		} else {
			fileObj, err := createFileObject(entryPath, false)
			if err == nil {
				listing = append(listing, fileObj)
			}
		}
	}

	// Include listing (empty array if no contents).
	obj["listing"] = listing

	return obj, nil
}

// applyOutputFormat adds the format field to a File object.
// format can be a string (possibly with namespace prefix or expression) or nil.
// inputs is the resolved inputs for evaluating expressions.
func applyOutputFormat(fileObj map[string]any, format any, inputs map[string]any, namespaces map[string]string) {
	if format == nil {
		return
	}

	formatStr, ok := format.(string)
	if !ok {
		return
	}

	// Check if format is an expression (e.g., $(inputs.input.format)).
	if cwlexpr.IsExpression(formatStr) {
		ctx := cwlexpr.NewContext(inputs)
		evaluator := cwlexpr.NewEvaluator(nil)
		result, err := evaluator.Evaluate(formatStr, ctx)
		if err == nil {
			if resultStr, ok := result.(string); ok {
				formatStr = resultStr
			}
		}
	}

	// Resolve namespace prefix if present (e.g., "edam:format_2330").
	resolvedFormat := resolveNamespacePrefix(formatStr, namespaces)
	fileObj["format"] = resolvedFormat
}

// applyFormatToOutput applies format to collected output objects (single or array).
func applyFormatToOutput(output any, format any, inputs map[string]any, namespaces map[string]string) {
	if format == nil || output == nil {
		return
	}

	switch val := output.(type) {
	case map[string]any:
		if class, ok := val["class"].(string); ok && class == "File" {
			applyOutputFormat(val, format, inputs, namespaces)
		}
	case []map[string]any:
		for _, item := range val {
			if class, ok := item["class"].(string); ok && class == "File" {
				applyOutputFormat(item, format, inputs, namespaces)
			}
		}
	case []any:
		for _, item := range val {
			if itemMap, ok := item.(map[string]any); ok {
				if class, ok := itemMap["class"].(string); ok && class == "File" {
					applyOutputFormat(itemMap, format, inputs, namespaces)
				}
			}
		}
	}
}

// resolveNamespacePrefix resolves a namespace prefix to a full URI.
// e.g., "edam:format_2330" -> "http://edamontology.org/format_2330"
func resolveNamespacePrefix(s string, namespaces map[string]string) string {
	if namespaces == nil {
		return s
	}

	// Look for colon separator (but not http://, https://, file://).
	idx := strings.Index(s, ":")
	if idx <= 0 {
		return s
	}

	// Skip if it looks like a full URI.
	prefix := s[:idx]
	if prefix == "http" || prefix == "https" || prefix == "file" {
		return s
	}

	// Look up the prefix in namespaces.
	if uri, ok := namespaces[prefix]; ok {
		return uri + s[idx+1:]
	}

	return s
}
