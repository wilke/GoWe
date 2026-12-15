package bundle

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/me/gowe/pkg/cwl"
	"gopkg.in/yaml.v3"
)

// Result holds the output of bundling a workflow.
type Result struct {
	Packed    []byte // The packed $graph YAML document
	Name      string // Workflow name (derived from filename)
	ProcessID string // Process ID from #fragment (e.g., "main" from "file.cwl#main")
}

// Bundle reads a workflow CWL file, resolves all run: references relative
// to its location, and produces a packed $graph document.
// If workflowPath contains a #fragment (e.g., "file.cwl#main"), the fragment
// is extracted and returned in Result.ProcessID for process selection.
func Bundle(workflowPath string) (*Result, error) {
	// Parse #fragment from path (like cwl-runner does).
	var processID string
	if idx := strings.Index(workflowPath, "#"); idx != -1 {
		processID = workflowPath[idx+1:]
		workflowPath = workflowPath[:idx]
	}

	absPath, err := filepath.Abs(workflowPath)
	if err != nil {
		return nil, fmt.Errorf("resolve path: %w", err)
	}
	baseDir := filepath.Dir(absPath)

	data, err := os.ReadFile(absPath)
	if err != nil {
		return nil, fmt.Errorf("read workflow: %w", err)
	}

	var doc map[string]any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse workflow YAML: %w", err)
	}

	// Resolve $import directives before further processing.
	resolved, err := resolveImports(doc, absPath)
	if err != nil {
		return nil, fmt.Errorf("resolve imports: %w", err)
	}
	doc = resolved.(map[string]any)

	// If already a $graph document, propagate DockerRequirement and return.
	if graphItems, ok := doc["$graph"].([]any); ok {
		// Find the workflow and extract its DockerRequirement.
		var workflowDockerReq map[string]any
		for _, item := range graphItems {
			if itemMap, ok := item.(map[string]any); ok {
				if itemMap["class"] == "Workflow" {
					workflowDockerReq = getDockerRequirement(itemMap)
					break
				}
			}
		}

		// Propagate DockerRequirement to tools that don't have one.
		if workflowDockerReq != nil {
			for _, item := range graphItems {
				if itemMap, ok := item.(map[string]any); ok {
					class, _ := itemMap["class"].(string)
					if class == "CommandLineTool" || class == "ExpressionTool" {
						if !hasDockerRequirement(itemMap) {
							injectDockerRequirement(itemMap, workflowDockerReq)
						}
					}
				}
			}
		}

		resolveGraphInputDefaults(graphItems, baseDir)
		resolveIWDListingPaths(graphItems, baseDir)

		packed, err := yaml.Marshal(doc)
		if err != nil {
			return nil, fmt.Errorf("marshal packed document: %w", err)
		}
		return &Result{Packed: packed, Name: nameFromPath(workflowPath), ProcessID: processID}, nil
	}

	class, _ := doc["class"].(string)
	if class == "CommandLineTool" || class == "ExpressionTool" {
		// Wrap bare tool in a synthetic single-step workflow
		return bundleBareTool(doc, workflowPath, processID)
	}
	if class != "Workflow" {
		return nil, fmt.Errorf("expected class: Workflow, CommandLineTool, or ExpressionTool, got %q", class)
	}

	// Extract workflow-level DockerRequirement to propagate to tools.
	workflowDockerReq := getDockerRequirement(doc)

	// Collect all tools referenced by steps
	graph := []any{}
	toolIDs := map[string]string{} // original ref → assigned ID

	// Steps can be a map or an array (including empty array for pass-through workflows).
	var steps map[string]any
	switch s := doc["steps"].(type) {
	case map[string]any:
		steps = s
	case []any:
		// Convert array-style steps to map, or handle empty array.
		steps = make(map[string]any)
		for _, item := range s {
			if stepMap, ok := item.(map[string]any); ok {
				if id, ok := stepMap["id"].(string); ok {
					// Strip any prefix like "#main/"
					id = strings.TrimPrefix(id, "#")
					if idx := strings.LastIndex(id, "/"); idx >= 0 {
						id = id[idx+1:]
					}
					steps[id] = stepMap
				}
			}
		}
	default:
		return nil, fmt.Errorf("workflow has no steps")
	}

	if err := resolveStepRuns(steps, baseDir, &graph, toolIDs, workflowDockerReq); err != nil {
		return nil, err
	}

	// Add the workflow itself to the graph
	wfDoc := make(map[string]any)
	for k, v := range doc {
		if k == "cwlVersion" {
			continue
		}
		wfDoc[k] = v
	}
	wfDoc["id"] = "main"
	graph = append(graph, wfDoc)

	// Resolve File/Directory objects in input defaults to absolute paths.
	// This ensures uploadPackedCWLFiles can find and upload them.
	resolveGraphInputDefaults(graph, baseDir)

	// Resolve relative paths in InitialWorkDirRequirement listings.
	resolveIWDListingPaths(graph, baseDir)

	// Build the packed document
	packed := map[string]any{
		"cwlVersion": doc["cwlVersion"],
		"$graph":     graph,
	}

	// Extract and merge $namespaces from document and all tools.
	allNamespaces := make(map[string]string)
	if ns, ok := doc["$namespaces"].(map[string]any); ok {
		for k, v := range ns {
			if s, ok := v.(string); ok {
				allNamespaces[k] = s
			}
		}
	}
	for _, item := range graph {
		if itemMap, ok := item.(map[string]any); ok {
			if ns, ok := itemMap["$namespaces"].(map[string]any); ok {
				for k, v := range ns {
					if s, ok := v.(string); ok {
						allNamespaces[k] = s
					}
				}
				// Remove from tool itself (it belongs at root level).
				delete(itemMap, "$namespaces")
			}
		}
	}
	if len(allNamespaces) > 0 {
		packed["$namespaces"] = allNamespaces
	}

	out, err := yaml.Marshal(packed)
	if err != nil {
		return nil, fmt.Errorf("marshal packed document: %w", err)
	}

	return &Result{
		Packed:    out,
		Name:      nameFromPath(workflowPath),
		ProcessID: processID,
	}, nil
}

// nameFromPath derives a workflow name from its file path.
func nameFromPath(path string) string {
	base := filepath.Base(path)
	name := strings.TrimSuffix(base, filepath.Ext(base))
	return name
}

// resolveGraphInputDefaults resolves File/Directory objects in input defaults
// across all graph entries to absolute paths. This ensures uploadPackedCWLFiles
// can find and upload files referenced in workflow/tool input defaults.
func resolveGraphInputDefaults(graph []any, baseDir string) {
	for _, item := range graph {
		itemMap, ok := item.(map[string]any)
		if !ok {
			continue
		}

		// Process inputs — can be map or array form.
		switch inputs := itemMap["inputs"].(type) {
		case map[string]any:
			for _, inp := range inputs {
				if inpMap, ok := inp.(map[string]any); ok {
					if def, ok := inpMap["default"]; ok {
						inpMap["default"] = ResolveFilePaths(def, baseDir)
					}
				}
			}
		case []any:
			for _, inp := range inputs {
				if inpMap, ok := inp.(map[string]any); ok {
					if def, ok := inpMap["default"]; ok {
						inpMap["default"] = ResolveFilePaths(def, baseDir)
					}
				}
			}
		}
	}
}

// resolveIWDListingPaths resolves relative File/Directory locations in
// InitialWorkDirRequirement listings to absolute paths. Without this,
// relative paths like "../testdir" can't be resolved at execution time
// because the CWL file directory context is lost after bundling.
func resolveIWDListingPaths(graph []any, baseDir string) {
	for _, item := range graph {
		itemMap, ok := item.(map[string]any)
		if !ok {
			continue
		}
		// Check requirements for InitialWorkDirRequirement.
		reqs, _ := itemMap["requirements"].(map[string]any)
		if reqs == nil {
			// Also check array-form requirements.
			if reqArr, ok := itemMap["requirements"].([]any); ok {
				for _, req := range reqArr {
					reqMap, ok := req.(map[string]any)
					if !ok {
						continue
					}
					if class, _ := reqMap["class"].(string); class == "InitialWorkDirRequirement" {
						resolveIWDListing(reqMap, baseDir)
					}
				}
			}
			continue
		}
		if iwdReq, ok := reqs["InitialWorkDirRequirement"].(map[string]any); ok {
			resolveIWDListing(iwdReq, baseDir)
		}
	}
}

// resolveIWDListing resolves File/Directory paths in an IWD listing.
func resolveIWDListing(iwdReq map[string]any, baseDir string) {
	listing, ok := iwdReq["listing"].([]any)
	if !ok {
		return
	}
	for i, item := range listing {
		listing[i] = ResolveFilePaths(item, baseDir)
	}
}

// bundleBareTool wraps a bare CommandLineTool or ExpressionTool in a synthetic
// single-step workflow, producing a packed $graph document.
func bundleBareTool(toolDoc map[string]any, toolPath string, processID string) (*Result, error) {
	toolID := "tool"
	cwlVersion := toolDoc["cwlVersion"]

	// Get the base directory for resolving relative paths.
	absPath, err := filepath.Abs(toolPath)
	if err != nil {
		return nil, fmt.Errorf("resolve path: %w", err)
	}
	baseDir := filepath.Dir(absPath)

	// Parse tool inputs
	inputs := normalizeToMap(toolDoc["inputs"])
	outputs := normalizeToMap(toolDoc["outputs"])

	// Build workflow inputs (same as tool inputs)
	wfInputs := make(map[string]any)
	stepIn := make(map[string]any)
	for id, inp := range inputs {
		// Extract type from input definition
		var inputType any
		switch v := inp.(type) {
		case string:
			inputType = v
		case map[string]any:
			inputType = v["type"]
			wfDef := map[string]any{"type": inputType}
			// Copy secondaryFiles to synthetic workflow input so the
			// workflow-level secondaryFiles resolution picks them up.
			if sf, ok := v["secondaryFiles"]; ok {
				wfDef["secondaryFiles"] = sf
			}
			// Copy default if present, resolving File/Directory locations.
			if def, ok := v["default"]; ok {
				wfDef["default"] = ResolveFilePaths(def, baseDir)
			}
			wfInputs[id] = wfDef
			stepIn[id] = id
			continue
		}
		wfInputs[id] = map[string]any{"type": inputType}
		stepIn[id] = id
	}

	// Build workflow outputs (same as tool outputs, with outputSource).
	// Iterate output IDs in sorted order: outputs may originate from a map
	// (Go's random iteration order), and stepOut is a slice appended into
	// the packed step's "out" list, so an unsorted range here would make
	// the packed bytes nondeterministic across runs (#201).
	wfOutputs := make(map[string]any)
	outputIDs := make([]string, 0, len(outputs))
	for id := range outputs {
		outputIDs = append(outputIDs, id)
	}
	sort.Strings(outputIDs)

	stepOut := []string{}
	for _, id := range outputIDs {
		out := outputs[id]
		var outputType any
		switch v := out.(type) {
		case string:
			outputType = v
		case map[string]any:
			outputType = v["type"]
		}
		wfOutputs[id] = map[string]any{
			"type":         outputType,
			"outputSource": "run_tool/" + id,
		}
		stepOut = append(stepOut, id)
	}

	// Create synthetic workflow.
	// Propagate SchemaDefRequirement so the workflow parser can resolve
	// type references (e.g., RecordTestType) for secondaryFiles on record fields.
	workflow := map[string]any{
		"id":      "main",
		"class":   "Workflow",
		"inputs":  wfInputs,
		"outputs": wfOutputs,
		"steps": map[string]any{
			"run_tool": map[string]any{
				"run": "#" + toolID,
				"in":  stepIn,
				"out": stepOut,
			},
		},
	}
	if toolReqs, ok := toolDoc["requirements"].(map[string]any); ok {
		if sd, ok := toolReqs["SchemaDefRequirement"]; ok {
			workflow["requirements"] = map[string]any{
				"SchemaDefRequirement": sd,
			}
		}
	}

	// Prepare tool for graph (remove cwlVersion, add id, resolve paths).
	toolForGraph := make(map[string]any)
	for k, v := range toolDoc {
		if k == "cwlVersion" {
			continue
		}
		// Resolve file paths in inputs (for default Files/Directories).
		if k == "inputs" {
			toolForGraph[k] = ResolveFilePaths(v, baseDir)
		} else {
			toolForGraph[k] = v
		}
	}
	toolForGraph["id"] = toolID

	// Extract $namespaces from the tool (it belongs at root level).
	var namespaces map[string]string
	if ns, ok := toolDoc["$namespaces"].(map[string]any); ok {
		namespaces = make(map[string]string)
		for k, v := range ns {
			if s, ok := v.(string); ok {
				namespaces[k] = s
			}
		}
		// Remove from tool copy (it's at root level).
		delete(toolForGraph, "$namespaces")
	}

	// Resolve relative paths in InitialWorkDirRequirement listings.
	resolveIWDListingPaths([]any{toolForGraph}, baseDir)

	// Build packed document
	packed := map[string]any{
		"cwlVersion": cwlVersion,
		"$graph":     []any{toolForGraph, workflow},
	}
	if len(namespaces) > 0 {
		packed["$namespaces"] = namespaces
	}

	out, err := yaml.Marshal(packed)
	if err != nil {
		return nil, fmt.Errorf("marshal packed document: %w", err)
	}

	return &Result{
		Packed:    out,
		Name:      nameFromPath(toolPath),
		ProcessID: processID,
	}, nil
}

// ResolveFilePaths resolves relative File/Directory locations to absolute paths.
// For File/Directory objects, it also ensures that the 'path' property is set
// from 'location' if not already present, which is required for CWL expressions
// like $(inputs.file1.path) to work correctly.
func ResolveFilePaths(v any, baseDir string) any {
	switch val := v.(type) {
	case map[string]any:
		class, _ := val["class"].(string)
		if class == "File" || class == "Directory" {
			// Make a copy and resolve the location.
			result := make(map[string]any)
			for k, v := range val {
				result[k] = v
			}

			// Resolve location to absolute path.
			// URL-decode the location first (handle %23 -> # etc).
			var absLocation string
			if loc, ok := result["location"].(string); ok {
				// Decode URL-encoded characters in the location.
				decoded := cwl.DecodeLocation(loc)
				scheme, _ := cwl.ParseLocationScheme(decoded)

				switch {
				case scheme == cwl.SchemeFile || strings.HasPrefix(decoded, "file://"):
					// Strip file:// prefix and resolve to a local path.
					localPath := strings.TrimPrefix(decoded, "file://")
					if !filepath.IsAbs(localPath) {
						localPath = filepath.Join(baseDir, localPath)
					}
					absLocation = localPath
					result["location"] = "file://" + localPath
				case scheme != "":
					// Remote/non-local URI (http, https, ws, shock, …): preserve the
					// location verbatim and derive no local path. ws:// in particular
					// must reach the BV-BRC executor intact so it can be flattened to a
					// workspace path (issue #117).
				default:
					// Relative or absolute local path.
					if !filepath.IsAbs(decoded) {
						absLocation = filepath.Join(baseDir, decoded)
					} else {
						absLocation = decoded
					}
					result["location"] = absLocation
				}
			}

			// Resolve path to absolute, or set from location if not present.
			var resolvedPath string
			if path, ok := result["path"].(string); ok {
				// Decode URL-encoded characters in the path.
				path = cwl.DecodePath(path)
				if !filepath.IsAbs(path) && !strings.HasPrefix(path, "file://") {
					resolvedPath = filepath.Join(baseDir, path)
				} else {
					resolvedPath = path
				}
				result["path"] = resolvedPath
			} else if absLocation != "" {
				// Set path from resolved location (required for CWL expressions).
				resolvedPath = absLocation
				result["path"] = absLocation
			}

			// For File objects, compute basename, nameroot, and nameext from path.
			if class == "File" && resolvedPath != "" {
				basename := filepath.Base(resolvedPath)
				if _, ok := result["basename"]; !ok {
					result["basename"] = basename
				}
				ext := filepath.Ext(basename)
				if _, ok := result["nameext"]; !ok {
					result["nameext"] = ext
				}
				if _, ok := result["nameroot"]; !ok {
					result["nameroot"] = strings.TrimSuffix(basename, ext)
				}
			}

			// For Directory objects, compute basename from path.
			if class == "Directory" && resolvedPath != "" {
				if _, ok := result["basename"]; !ok {
					result["basename"] = filepath.Base(resolvedPath)
				}
			}

			// Recursively resolve secondary files.
			if sf, ok := result["secondaryFiles"].([]any); ok {
				resolved := make([]any, len(sf))
				for i, item := range sf {
					resolved[i] = ResolveFilePaths(item, baseDir)
				}
				result["secondaryFiles"] = resolved
			}

			// Recursively resolve listing entries for directories.
			if listing, ok := result["listing"].([]any); ok {
				resolved := make([]any, len(listing))
				for i, item := range listing {
					resolved[i] = ResolveFilePaths(item, baseDir)
				}
				result["listing"] = resolved
			}
			return result
		}
		// For other maps, recursively process.
		result := make(map[string]any)
		for k, v := range val {
			result[k] = ResolveFilePaths(v, baseDir)
		}
		return result
	case []any:
		result := make([]any, len(val))
		for i, item := range val {
			result[i] = ResolveFilePaths(item, baseDir)
		}
		return result
	default:
		return v
	}
}

// normalizeToMap converts array-style CWL definitions to map-style.
func normalizeToMap(v any) map[string]any {
	switch val := v.(type) {
	case map[string]any:
		return val
	case []any:
		result := make(map[string]any)
		for _, item := range val {
			if m, ok := item.(map[string]any); ok {
				if id, ok := m["id"].(string); ok {
					// Strip packed format prefix if present
					if idx := strings.LastIndex(id, "/"); idx >= 0 {
						id = id[idx+1:]
					}
					id = strings.TrimPrefix(id, "#")
					result[id] = m
				}
			}
		}
		return result
	}
	return make(map[string]any)
}

// getDockerRequirement extracts DockerRequirement from a workflow's requirements or hints.
// Returns the DockerRequirement map if found, nil otherwise.
func getDockerRequirement(doc map[string]any) map[string]any {
	// Check requirements first (higher priority).
	if reqs, ok := doc["requirements"].([]any); ok {
		for _, req := range reqs {
			if reqMap, ok := req.(map[string]any); ok {
				if reqMap["class"] == "DockerRequirement" {
					return reqMap
				}
			}
		}
	}
	if reqs, ok := doc["requirements"].(map[string]any); ok {
		if dr, ok := reqs["DockerRequirement"].(map[string]any); ok {
			return dr
		}
	}

	// Check hints.
	if hints, ok := doc["hints"].([]any); ok {
		for _, hint := range hints {
			if hintMap, ok := hint.(map[string]any); ok {
				if hintMap["class"] == "DockerRequirement" {
					return hintMap
				}
			}
		}
	}
	if hints, ok := doc["hints"].(map[string]any); ok {
		if dr, ok := hints["DockerRequirement"].(map[string]any); ok {
			return dr
		}
	}

	return nil
}

// hasDockerRequirement checks if a tool already has a DockerRequirement.
func hasDockerRequirement(toolDoc map[string]any) bool {
	// Check requirements.
	if reqs, ok := toolDoc["requirements"].([]any); ok {
		for _, req := range reqs {
			if reqMap, ok := req.(map[string]any); ok {
				if reqMap["class"] == "DockerRequirement" {
					return true
				}
			}
		}
	}
	if reqs, ok := toolDoc["requirements"].(map[string]any); ok {
		if _, ok := reqs["DockerRequirement"]; ok {
			return true
		}
	}

	// Check hints.
	if hints, ok := toolDoc["hints"].([]any); ok {
		for _, hint := range hints {
			if hintMap, ok := hint.(map[string]any); ok {
				if hintMap["class"] == "DockerRequirement" {
					return true
				}
			}
		}
	}
	if hints, ok := toolDoc["hints"].(map[string]any); ok {
		if _, ok := hints["DockerRequirement"]; ok {
			return true
		}
	}

	return false
}

// injectDockerRequirement adds a DockerRequirement to a tool's hints.
// The requirement is added as a hint (not requirement) to preserve CWL semantics.
func injectDockerRequirement(toolDoc map[string]any, dockerReq map[string]any) {
	// Create the hint to inject (copy to avoid mutating original).
	hint := map[string]any{"class": "DockerRequirement"}
	if pull, ok := dockerReq["dockerPull"]; ok {
		hint["dockerPull"] = pull
	}
	if outputDir, ok := dockerReq["dockerOutputDirectory"]; ok {
		hint["dockerOutputDirectory"] = outputDir
	}

	// Add to existing hints or create new hints array.
	switch hints := toolDoc["hints"].(type) {
	case []any:
		toolDoc["hints"] = append(hints, hint)
	case map[string]any:
		hints["DockerRequirement"] = hint
	default:
		toolDoc["hints"] = []any{hint}
	}
}

// RemapPaths rewrites file paths in inputs using the provided path mappings.
// pathMap is a map from source prefix to destination prefix.
// For example: {"/Users/me/project/testdata": "/testdata"}
// This is useful for distributed execution where host paths need to be
// translated to container paths.
func RemapPaths(v any, pathMap map[string]string) any {
	if len(pathMap) == 0 {
		return v
	}

	switch val := v.(type) {
	case map[string]any:
		result := make(map[string]any)
		for k, v := range val {
			result[k] = RemapPaths(v, pathMap)
		}

		// Remap location and path fields for File/Directory objects.
		class, _ := result["class"].(string)
		if class == "File" || class == "Directory" {
			if loc, ok := result["location"].(string); ok {
				result["location"] = remapPath(loc, pathMap)
			}
			if path, ok := result["path"].(string); ok {
				result["path"] = remapPath(path, pathMap)
			}
		}
		return result

	case []any:
		result := make([]any, len(val))
		for i, item := range val {
			result[i] = RemapPaths(item, pathMap)
		}
		return result

	case string:
		// Check if this looks like an absolute path that should be remapped.
		if filepath.IsAbs(val) {
			return remapPath(val, pathMap)
		}
		return val

	default:
		return v
	}
}

// remapPath applies path mappings to a single path string.
func remapPath(path string, pathMap map[string]string) string {
	// Handle file:// URLs.
	hasFilePrefix := strings.HasPrefix(path, "file://")
	if hasFilePrefix {
		path = strings.TrimPrefix(path, "file://")
	}

	// Apply mappings (longest match first for correctness).
	for src, dst := range pathMap {
		if strings.HasPrefix(path, src) {
			path = dst + strings.TrimPrefix(path, src)
			break
		}
	}

	if hasFilePrefix {
		return "file://" + path
	}
	return path
}

// ParsePathMap parses a GOWE_PATH_MAP environment variable value.
// Format: "src1=dst1:src2=dst2" (colon-separated key=value pairs)
// Example: "/Users/me/project/testdata=/testdata"
func ParsePathMap(s string) map[string]string {
	if s == "" {
		return nil
	}

	result := make(map[string]string)
	for _, pair := range strings.Split(s, ":") {
		parts := strings.SplitN(pair, "=", 2)
		if len(parts) == 2 {
			result[parts[0]] = parts[1]
		}
	}
	return result
}

// maxImportDepth bounds how deeply $import directives may nest.
const maxImportDepth = 64

// resolveImports recursively resolves $import directives in a CWL document
// read from docPath. It loads referenced files and replaces the $import
// directive with the file contents. A file imported again while it is
// being resolved (a cycle, the document itself included) and nesting deeper
// than maxImportDepth are errors.
func resolveImports(v any, docPath string) (any, error) {
	abs, err := filepath.Abs(docPath)
	if err != nil {
		return nil, fmt.Errorf("resolve path: %w", err)
	}
	return resolveImportsFrom(v, filepath.Dir(abs), []string{abs})
}

// resolveImportsFrom resolves v, read from the last file of chain (the
// files on the current import path), relative to baseDir.
func resolveImportsFrom(v any, baseDir string, chain []string) (any, error) {
	switch val := v.(type) {
	case map[string]any:
		// Check if this is an $import directive.
		if importPath, ok := val["$import"].(string); ok && len(val) == 1 {
			// Resolve the import path relative to baseDir.
			fullPath := importPath
			if !filepath.IsAbs(importPath) {
				fullPath = filepath.Join(baseDir, importPath)
			}
			fullPath = filepath.Clean(fullPath)
			for _, p := range chain {
				if p == fullPath {
					return nil, fmt.Errorf("import %q: import cycle: %s", importPath, strings.Join(append(chain[:len(chain):len(chain)], fullPath), " -> "))
				}
			}
			if len(chain) > maxImportDepth {
				return nil, fmt.Errorf("import %q: more than %d nested imports", importPath, maxImportDepth)
			}

			// Read and parse the imported file.
			data, err := os.ReadFile(fullPath)
			if err != nil {
				return nil, fmt.Errorf("read import %q: %w", importPath, err)
			}

			var imported any
			if err := yaml.Unmarshal(data, &imported); err != nil {
				return nil, fmt.Errorf("parse import %q: %w", importPath, err)
			}

			// Recursively resolve imports in the imported content.
			importDir := filepath.Dir(fullPath)
			return resolveImportsFrom(imported, importDir, append(chain[:len(chain):len(chain)], fullPath))
		}

		// Check if this is an $include directive.
		// $include loads external text as a string (unlike $import which loads YAML/JSON).
		if includePath, ok := val["$include"].(string); ok && len(val) == 1 {
			fullPath := includePath
			if !filepath.IsAbs(includePath) {
				fullPath = filepath.Join(baseDir, includePath)
			}
			data, err := os.ReadFile(fullPath)
			if err != nil {
				return nil, fmt.Errorf("read include %q: %w", includePath, err)
			}
			return string(data), nil
		}

		// Recursively process all values in the map.
		result := make(map[string]any)
		for k, v := range val {
			resolved, err := resolveImportsFrom(v, baseDir, chain)
			if err != nil {
				return nil, err
			}
			result[k] = resolved
		}
		return result, nil

	case []any:
		// Recursively process all elements in the array.
		result := make([]any, len(val))
		for i, item := range val {
			resolved, err := resolveImportsFrom(item, baseDir, chain)
			if err != nil {
				return nil, err
			}
			result[i] = resolved
		}
		return result, nil

	default:
		// Primitive values are returned as-is.
		return v, nil
	}
}

// resolveStepRuns resolves run: references in workflow steps.
// For each step with a string run: reference (not a fragment), it loads the referenced file,
// adds it to the graph, and replaces the reference with a fragment.
// If the loaded file is itself a Workflow, its steps are recursively resolved.
func resolveStepRuns(steps map[string]any, baseDir string, graph *[]any, toolIDs map[string]string, workflowDockerReq map[string]any) error {
	// Iterate steps in a deterministic (sorted) order. Go randomizes map
	// iteration order per run; since this loop appends resolved tools to
	// *graph, an unsorted range here produces byte-different packed output
	// for identical input on every invocation, defeating content-hash
	// dedup (#201).
	stepNames := make([]string, 0, len(steps))
	for stepName := range steps {
		stepNames = append(stepNames, stepName)
	}
	sort.Strings(stepNames)

	for _, stepName := range stepNames {
		stepVal := steps[stepName]
		step, ok := stepVal.(map[string]any)
		if !ok {
			continue
		}

		// Resolve file paths in step input defaults.
		if stepIn, ok := step["in"].(map[string]any); ok {
			for _, inputVal := range stepIn {
				if inputMap, ok := inputVal.(map[string]any); ok {
					if def, ok := inputMap["default"]; ok {
						inputMap["default"] = ResolveFilePaths(def, baseDir)
					}
				}
			}
		} else if stepInArr, ok := step["in"].([]any); ok {
			for _, inputItem := range stepInArr {
				if inputMap, ok := inputItem.(map[string]any); ok {
					if def, ok := inputMap["default"]; ok {
						inputMap["default"] = ResolveFilePaths(def, baseDir)
					}
				}
			}
		}

		runRef, ok := step["run"].(string)
		if !ok {
			// Handle inline workflow definitions (run: is a map, not a string).
			// Recursively resolve external tool references within the inline workflow's steps.
			if runMap, isMap := step["run"].(map[string]any); isMap {
				class, _ := runMap["class"].(string)
				if class == "Workflow" {
					subSteps := extractSteps(runMap)
					if subSteps != nil {
						if err := resolveStepRuns(subSteps, baseDir, graph, toolIDs, workflowDockerReq); err != nil {
							return fmt.Errorf("step %q: resolve inline workflow: %w", stepName, err)
						}
					}
				}
			}
			continue
		}

		// Skip if already a fragment reference.
		if strings.HasPrefix(runRef, "#") {
			continue
		}

		// Check if we've already loaded this tool.
		if _, seen := toolIDs[runRef]; seen {
			step["run"] = "#" + toolIDs[runRef]
			continue
		}

		// Resolve and read the tool file.
		toolPath := filepath.Join(baseDir, runRef)
		toolData, err := os.ReadFile(toolPath)
		if err != nil {
			return fmt.Errorf("step %q: read tool %q: %w", stepName, runRef, err)
		}

		var toolDoc map[string]any
		if err := yaml.Unmarshal(toolData, &toolDoc); err != nil {
			return fmt.Errorf("step %q: parse tool %q: %w", stepName, runRef, err)
		}
		// Resolve the tool's own $import/$include directives, relative to
		// the tool file: the server parses only self-contained documents.
		resolvedTool, err := resolveImports(toolDoc, toolPath)
		if err != nil {
			return fmt.Errorf("step %q: resolve imports in %q: %w", stepName, runRef, err)
		}
		toolDoc, ok = resolvedTool.(map[string]any)
		if !ok {
			return fmt.Errorf("step %q: tool %q is not a mapping", stepName, runRef)
		}

		// Assign an ID to the tool (use filename without extension).
		toolID := strings.TrimSuffix(filepath.Base(runRef), filepath.Ext(runRef))
		toolDoc["id"] = toolID
		toolIDs[runRef] = toolID

		// Keep cwlVersion on individual tools for version-specific validation.
		// Tools from older versions may use only features valid for their version.

		// Propagate workflow's DockerRequirement to tool if tool doesn't have one.
		if workflowDockerReq != nil && !hasDockerRequirement(toolDoc) {
			injectDockerRequirement(toolDoc, workflowDockerReq)
		}

		// Resolve IWD listing paths relative to the tool's directory.
		toolBaseDir := filepath.Dir(toolPath)
		resolveIWDListingPaths([]any{toolDoc}, toolBaseDir)

		// If the loaded file is a Workflow, recursively resolve its run: references.
		class, _ := toolDoc["class"].(string)
		if class == "Workflow" {
			subBaseDir := filepath.Dir(toolPath)
			subSteps := extractSteps(toolDoc)
			if subSteps != nil {
				if err := resolveStepRuns(subSteps, subBaseDir, graph, toolIDs, workflowDockerReq); err != nil {
					return fmt.Errorf("step %q: resolve sub-workflow %q: %w", stepName, runRef, err)
				}
			}
		}

		*graph = append(*graph, toolDoc)

		// Replace run: with fragment reference.
		step["run"] = "#" + toolID
	}
	return nil
}

// extractSteps extracts the steps map from a workflow document.
// Handles both map-style and array-style step definitions.
func extractSteps(doc map[string]any) map[string]any {
	switch s := doc["steps"].(type) {
	case map[string]any:
		return s
	case []any:
		steps := make(map[string]any)
		for _, item := range s {
			if stepMap, ok := item.(map[string]any); ok {
				if id, ok := stepMap["id"].(string); ok {
					id = strings.TrimPrefix(id, "#")
					if idx := strings.LastIndex(id, "/"); idx >= 0 {
						id = id[idx+1:]
					}
					steps[id] = stepMap
				}
			}
		}
		return steps
	}
	return nil
}
