package parser

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/me/gowe/internal/runtimearg"
	"github.com/me/gowe/pkg/cwl"
	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
	"gopkg.in/yaml.v3"
)

// Parser converts raw CWL YAML into typed CWL structs and domain models.
type Parser struct {
	logger  *slog.Logger
	baseDir string // Base directory for resolving relative file references

	// localFiles lets the parser read run: and $import references from the
	// local file system (WithLocalFiles). Off, a document must be
	// self-contained (a packed $graph, as the CLI's bundler produces);
	// anything referring to a local file is an error (ErrLocalReference).
	localFiles bool
}

// ErrLocalReference is returned by a parser without local file access
// (New) for a document that refers to another file: a run: path, $import,
// $include or $mixin.
var ErrLocalReference = errors.New("the document refers to another file; submit a self-contained (packed) document or use gowe:// references")

// New creates a Parser with the given logger. It never reads the local file
// system: the server and the scheduler parse documents submitted to them.
func New(logger *slog.Logger) *Parser {
	return &Parser{logger: logger.With("component", "parser")}
}

// WithLocalFiles lets p read run: and $import references from the local
// file system, resolved against the base directory (ParseGraphWithBase).
// Only for processes working on their own user's files: the standalone
// cwl-runner and the CLI. Returns p.
func (p *Parser) WithLocalFiles() *Parser {
	p.localFiles = true
	return p
}

// ParseGraphWithBase parses a CWL document and resolves $import directives.
// baseDir is used to resolve relative import paths and external tool references.
func (p *Parser) ParseGraphWithBase(data []byte, baseDir string) (*cwl.GraphDocument, error) {
	var raw map[string]any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("YAML parse error: %w", err)
	}

	// Resolve $import directives.
	if p.localFiles {
		resolved, err := resolveImports(raw, baseDir)
		if err != nil {
			return nil, fmt.Errorf("resolve imports: %w", err)
		}
		raw = resolved.(map[string]any)
	}

	// Store base directory for resolving external tool references.
	p.baseDir = baseDir

	return p.parseGraphFromRaw(raw)
}

// ParseGraph parses a packed $graph CWL document into a GraphDocument.
// The input can be:
//   - A packed YAML document containing a $graph array with a Workflow
//   - A bare CommandLineTool or ExpressionTool (auto-wrapped into a single-step Workflow)
func (p *Parser) ParseGraph(data []byte) (*cwl.GraphDocument, error) {
	var raw map[string]any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("YAML parse error: %w", err)
	}
	return p.parseGraphFromRaw(raw)
}

// checkFiniteNumbers refuses a NaN or infinite number anywhere in a decoded
// document (YAML .nan / .inf): JSON cannot represent one, so such a tool
// could be registered but never dispatched. A mapping with a key that is not
// a string (YAML `1: x`, decoded as map[any]any) is refused for the same
// reason.
func checkFiniteNumbers(v any, path string) error {
	switch val := v.(type) {
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return fmt.Errorf("%s: number %v is not finite", path, val)
		}
	case map[any]any:
		for k, nested := range val {
			if _, ok := k.(string); !ok {
				return fmt.Errorf("%s: mapping key %v is not a string", path, k)
			}
			if err := checkFiniteNumbers(nested, fmt.Sprintf("%s.%v", path, k)); err != nil {
				return err
			}
		}
	case map[string]any:
		for k, nested := range val {
			if err := checkFiniteNumbers(nested, path+"."+k); err != nil {
				return err
			}
		}
	case []any:
		for i, item := range val {
			if err := checkFiniteNumbers(item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	}
	return nil
}

// parseGraphFromRaw parses an already-unmarshaled CWL document.
func (p *Parser) parseGraphFromRaw(raw map[string]any) (*cwl.GraphDocument, error) {
	if err := checkFiniteNumbers(raw, "$"); err != nil {
		return nil, err
	}
	if !p.localFiles {
		if key := findFileDirective(raw); key != "" {
			return nil, fmt.Errorf("%s: %w", key, ErrLocalReference)
		}
	}
	version := stringField(raw, "cwlVersion")

	// Parse $namespaces for prefix resolution.
	namespaces := parseNamespaces(raw)

	// Check if this is a bare document (no $graph).
	if _, hasGraph := raw["$graph"]; !hasGraph {
		class := stringField(raw, "class")
		switch class {
		case "CommandLineTool", "ExpressionTool":
			graph, err := p.wrapToolAsWorkflow(raw, version)
			if err != nil {
				return nil, err
			}
			graph.Namespaces = namespaces
			return graph, nil
		case "Workflow":
			graph, err := p.parseBareWorkflow(raw, version, nil)
			if err != nil {
				return nil, err
			}
			graph.Namespaces = namespaces
			return graph, nil
		default:
			return nil, fmt.Errorf("missing $graph: document must be packed format or a bare CommandLineTool/ExpressionTool/Workflow")
		}
	}

	graphRaw := raw["$graph"]
	entries, ok := graphRaw.([]any)
	if !ok {
		return nil, fmt.Errorf("$graph must be an array")
	}

	graph := &cwl.GraphDocument{
		CWLVersion:    version,
		OriginalClass: "Workflow",
		Tools:         make(map[string]*cwl.CommandLineTool),
		Namespaces:    namespaces,
	}

	// Pre-pass: collect SchemaDefRequirement types from EVERY $graph entry
	// (Workflow, CommandLineTool, ExpressionTool; list-form and map-form
	// requirements) before parsing any entry, so a named type declared in
	// one entry's requirements is resolvable from another entry's inputs.
	globalDefs := newSchemaDefs()
	for _, entry := range entries {
		if m, ok := entry.(map[string]any); ok {
			// $graph siblings have no precedence over each other: an exact
			// name clash between entries with different definitions makes
			// that name ambiguous (unresolved), not "first entry wins" —
			// see mergeGraphEntry (#273 review #6).
			globalDefs = globalDefs.mergeGraphEntry(collectSchemaDefsFromRequirements(normalizeHintsToMap(m["requirements"])))
		}
	}

	// Collect all parsed workflows; we'll select the main one below.
	type parsedWorkflow struct {
		result workflowParseResult
		index  int
	}
	var parsedWorkflows []parsedWorkflow

	for i, entry := range entries {
		m, ok := entry.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("$graph[%d]: expected map, got %T", i, entry)
		}

		// Inherit root cwlVersion for entries without their own.
		// This enables version-specific validation (e.g., rejecting v1.2
		// features in documents declared as v1.0).
		if _, hasVersion := m["cwlVersion"]; !hasVersion && version != "" {
			m["cwlVersion"] = version
		}

		class := stringField(m, "class")
		switch class {
		case "Workflow":
			wfResult, err := p.parseWorkflow(m, globalDefs)
			if err != nil {
				return nil, fmt.Errorf("$graph[%d] (Workflow): %w", i, err)
			}
			if version != "" && wfResult.Workflow.CWLVersion == "" {
				wfResult.Workflow.CWLVersion = version
			}
			parsedWorkflows = append(parsedWorkflows, parsedWorkflow{result: wfResult, index: i})

		case "CommandLineTool":
			tool, err := p.parseTool(m, globalDefs, false)
			if err != nil {
				return nil, fmt.Errorf("$graph[%d] (%s): %w", i, class, err)
			}
			if tool.ID == "" {
				return nil, fmt.Errorf("$graph[%d] (%s): missing id", i, class)
			}
			// Strip leading "#" from tool ID for consistent lookup.
			toolID := tool.ID
			if strings.HasPrefix(toolID, "#") {
				toolID = toolID[1:]
			}
			graph.Tools[toolID] = tool

		case "ExpressionTool":
			exprTool, err := p.parseExpressionTool(m, globalDefs)
			if err != nil {
				return nil, fmt.Errorf("$graph[%d] (%s): %w", i, class, err)
			}
			if exprTool.ID == "" {
				return nil, fmt.Errorf("$graph[%d] (%s): missing id", i, class)
			}
			// Strip leading "#" from tool ID for consistent lookup.
			toolID := exprTool.ID
			if strings.HasPrefix(toolID, "#") {
				toolID = toolID[1:]
			}
			if graph.ExpressionTools == nil {
				graph.ExpressionTools = make(map[string]*cwl.ExpressionTool)
			}
			graph.ExpressionTools[toolID] = exprTool

		default:
			return nil, fmt.Errorf("$graph[%d]: unknown class %q", i, class)
		}
	}

	// Select the main workflow from parsed workflows.
	if len(parsedWorkflows) == 1 {
		// Single workflow - use it directly.
		pw := parsedWorkflows[0]
		graph.Workflow = pw.result.Workflow
		addWorkflowInlineTools(graph, pw.result)
	} else if len(parsedWorkflows) > 1 {
		// Multiple workflows - select the main one (id="main") and store others as sub-workflows.
		mainIdx := -1
		for i, pw := range parsedWorkflows {
			wfID := pw.result.Workflow.ID
			if strings.TrimPrefix(wfID, "#") == "main" {
				mainIdx = i
				break
			}
		}
		if mainIdx == -1 {
			// No "main" workflow found; use the last one (bundler convention).
			mainIdx = len(parsedWorkflows) - 1
		}

		// Set the main workflow.
		graph.Workflow = parsedWorkflows[mainIdx].result.Workflow
		addWorkflowInlineTools(graph, parsedWorkflows[mainIdx].result)

		// Store sub-workflows and flatten their tools into the main graph.
		for i, pw := range parsedWorkflows {
			if i == mainIdx {
				continue
			}
			wfID := strings.TrimPrefix(pw.result.Workflow.ID, "#")
			if wfID == "" {
				wfID = fmt.Sprintf("subworkflow_%d", pw.index)
			}

			subGraph := &cwl.GraphDocument{
				CWLVersion:      version,
				OriginalClass:   "Workflow",
				Workflow:        pw.result.Workflow,
				Tools:           pw.result.InlineTools,
				ExpressionTools: pw.result.InlineExpressionTools,
			}
			if graph.SubWorkflows == nil {
				graph.SubWorkflows = make(map[string]*cwl.GraphDocument)
			}
			graph.SubWorkflows[wfID] = subGraph

			// Flatten sub-workflow inline tools into the main graph for lookup.
			addWorkflowInlineTools(graph, pw.result)

			p.logger.Debug("added sub-workflow to graph", "id", wfID)
		}
	}

	if graph.Workflow == nil {
		// No workflow found - create a synthetic one from the main tool.
		// Look for tool with id "main" (IDs are stored without "#" prefix), or use the first tool.
		var mainTool *cwl.CommandLineTool
		if tool, ok := graph.Tools["main"]; ok {
			mainTool = tool
		} else {
			// Use the first tool in the map.
			for _, tool := range graph.Tools {
				mainTool = tool
				break
			}
		}
		if mainTool == nil {
			return nil, fmt.Errorf("$graph contains no Workflow or tool entries")
		}
		graph.Workflow = createSyntheticWorkflow(mainTool)
		graph.OriginalClass = mainTool.Class
		p.logger.Debug("created synthetic workflow from packed tool", "tool_id", mainTool.ID)
	}

	// Detect bundled bare tool: when the CLI bundles a bare CommandLineTool or
	// ExpressionTool, it wraps it in a $graph with a synthetic workflow.
	// The bundler always uses tool id "tool" and step name "run_tool" with
	// run "#tool" — a pattern that won't occur in hand-written workflows.
	// Without this, OriginalClass is hardcoded to "Workflow" for all $graph docs.
	if graph.OriginalClass == "Workflow" && graph.Workflow != nil && len(graph.Workflow.Steps) == 1 {
		totalNonWf := len(graph.Tools) + len(graph.ExpressionTools)
		if totalNonWf == 1 {
			if step, ok := graph.Workflow.Steps["run_tool"]; ok && step.Run == "#tool" {
				if tool, ok := graph.Tools["tool"]; ok {
					graph.OriginalClass = tool.Class
					p.logger.Debug("detected bundled bare tool in $graph", "class", tool.Class)
				} else if _, ok := graph.ExpressionTools["tool"]; ok {
					graph.OriginalClass = "ExpressionTool"
					p.logger.Debug("detected bundled bare expression tool in $graph")
				}
			}
		}
	}

	return graph, nil
}

// addWorkflowInlineTools adds inline tools and expression tools from a workflow parse result to the graph.
func addWorkflowInlineTools(graph *cwl.GraphDocument, wfResult workflowParseResult) {
	for toolID, tool := range wfResult.InlineTools {
		graph.Tools[toolID] = tool
	}
	for toolID, exprTool := range wfResult.InlineExpressionTools {
		if graph.ExpressionTools == nil {
			graph.ExpressionTools = make(map[string]*cwl.ExpressionTool)
		}
		graph.ExpressionTools[toolID] = exprTool
	}
	for wfID, subWf := range wfResult.InlineWorkflows {
		if graph.SubWorkflows == nil {
			graph.SubWorkflows = make(map[string]*cwl.GraphDocument)
		}
		graph.SubWorkflows[wfID] = subWf

		// Recursively flatten sub-workflow tools into the main graph so
		// populateToolAndJob() can find them when processing child tasks.
		for toolID, tool := range subWf.Tools {
			graph.Tools[toolID] = tool
		}
		for toolID, exprTool := range subWf.ExpressionTools {
			if graph.ExpressionTools == nil {
				graph.ExpressionTools = make(map[string]*cwl.ExpressionTool)
			}
			graph.ExpressionTools[toolID] = exprTool
		}
	}
}

// createSyntheticWorkflow creates a workflow that wraps a single tool.
func createSyntheticWorkflow(tool *cwl.CommandLineTool) *cwl.Workflow {
	// Build workflow inputs (same as tool inputs).
	wfInputs := make(map[string]cwl.InputParam)
	for id, inp := range tool.Inputs {
		wfInputs[id] = cwl.InputParam{
			Type:       inp.Type,
			Doc:        inp.Doc,
			Default:    inp.Default,
			TypeSchema: inp.TypeSchema,
		}
	}

	// Build workflow outputs (same as tool outputs, with outputSource).
	wfOutputs := make(map[string]cwl.OutputParam)
	stepOutIDs := make([]string, 0, len(tool.Outputs))
	for id, out := range tool.Outputs {
		wfOutputs[id] = cwl.OutputParam{
			Type:         out.Type,
			OutputSource: "run_tool/" + id,
		}
		stepOutIDs = append(stepOutIDs, id)
	}

	// Build step inputs (map workflow inputs to step inputs).
	stepIn := make(map[string]cwl.StepInput)
	for id := range tool.Inputs {
		stepIn[id] = cwl.StepInput{Sources: []string{id}}
	}

	// Create Run reference - always use "#" prefix with the stripped ID.
	toolID := tool.ID
	if strings.HasPrefix(toolID, "#") {
		toolID = toolID[1:]
	}
	runRef := "#" + toolID

	return &cwl.Workflow{
		ID:         "main",
		Class:      "Workflow",
		CWLVersion: tool.CWLVersion,
		Doc:        tool.Doc,
		Inputs:     wfInputs,
		Outputs:    wfOutputs,
		Steps: map[string]cwl.Step{
			"run_tool": {
				Run: runRef,
				In:  stepIn,
				Out: stepOutIDs,
			},
		},
	}
}

// parseBareWorkflow parses a bare Workflow document (without $graph).
// defs carries SchemaDefRequirement types collected from an enclosing
// document (e.g. $graph siblings or a parent workflow); it may be nil.
func (p *Parser) parseBareWorkflow(raw map[string]any, version string, defs *schemaDefs) (*cwl.GraphDocument, error) {
	wfResult, err := p.parseWorkflow(raw, defs)
	if err != nil {
		return nil, fmt.Errorf("parse Workflow: %w", err)
	}
	// Recompute the merged defs (parent + this workflow's own
	// SchemaDefRequirement) so they can be propagated to inline/referenced
	// tools below, mirroring what parseWorkflow used internally.
	wfDefs := defsFromRawRequirements(raw, defs)

	if version != "" && wfResult.Workflow.CWLVersion == "" {
		wfResult.Workflow.CWLVersion = version
	}

	p.logger.Debug("parsed bare workflow", "id", wfResult.Workflow.ID)

	// Initialize tools map with any inline tools from steps.
	tools := wfResult.InlineTools
	if tools == nil {
		tools = make(map[string]*cwl.CommandLineTool)
	}

	// Initialize expression tools map with any inline expression tools from steps.
	exprTools := wfResult.InlineExpressionTools

	// Initialize subworkflows map with any inline workflows from steps.
	subWorkflows := wfResult.InlineWorkflows

	// Load external tool files referenced by steps.
	for stepID, step := range wfResult.Workflow.Steps {
		if step.Run == "" || strings.HasPrefix(step.Run, "#") {
			continue // Internal reference or empty
		}
		// Check if this is an external file reference (ends with .cwl).
		if strings.HasSuffix(step.Run, ".cwl") {
			if !p.localFiles {
				return nil, fmt.Errorf("step %s: run %q: %w", stepID, step.Run, ErrLocalReference)
			}
			toolPath := step.Run
			if !filepath.IsAbs(toolPath) && p.baseDir != "" {
				toolPath = filepath.Join(p.baseDir, toolPath)
			}

			// Check if already loaded.
			toolID := strings.TrimSuffix(filepath.Base(step.Run), ".cwl")
			if _, exists := tools[toolID]; exists {
				continue
			}
			if exprTools != nil {
				if _, exists := exprTools[toolID]; exists {
					continue
				}
			}
			if subWorkflows != nil {
				if _, exists := subWorkflows[toolID]; exists {
					continue
				}
			}

			// Load and parse the external tool file.
			toolData, err := os.ReadFile(toolPath)
			if err != nil {
				return nil, fmt.Errorf("load external tool %s for step %s: %w", step.Run, stepID, err)
			}

			var toolRaw map[string]any
			if err := yaml.Unmarshal(toolData, &toolRaw); err != nil {
				return nil, fmt.Errorf("parse external tool %s: %w", step.Run, err)
			}
			if err := checkFiniteNumbers(toolRaw, step.Run); err != nil {
				return nil, fmt.Errorf("parse external tool %s: %w", step.Run, err)
			}

			// Resolve $imports in the external tool.
			toolBaseDir := filepath.Dir(toolPath)
			resolved, err := resolveImports(toolRaw, toolBaseDir)
			if err != nil {
				return nil, fmt.Errorf("resolve imports in %s: %w", step.Run, err)
			}
			toolRaw = resolved.(map[string]any)

			class := stringField(toolRaw, "class")
			switch class {
			case "ExpressionTool":
				exprTool, err := p.parseExpressionTool(toolRaw, wfDefs)
				if err != nil {
					return nil, fmt.Errorf("parse external tool %s: %w", step.Run, err)
				}
				if exprTool.ID == "" {
					exprTool.ID = toolID
				}
				if exprTools == nil {
					exprTools = make(map[string]*cwl.ExpressionTool)
				}
				// Key by file basename, not the declared id: step.Run stays
				// "<name>.cwl" and every lookup (validateToolRefs, cwlrunner's
				// stripHash) resolves it to the basename (#281).
				exprTools[toolID] = exprTool
				p.logger.Debug("loaded external expression tool", "path", step.Run, "key", toolID, "id", exprTool.ID)

			case "Workflow":
				// Recursively parse the subworkflow.
				subParser := &Parser{logger: p.logger, baseDir: toolBaseDir, localFiles: p.localFiles}
				subGraph, err := subParser.parseBareWorkflow(toolRaw, stringField(toolRaw, "cwlVersion"), wfDefs)
				if err != nil {
					return nil, fmt.Errorf("parse external workflow %s: %w", step.Run, err)
				}
				if subGraph.Workflow.ID == "" {
					subGraph.Workflow.ID = toolID
				}
				if subWorkflows == nil {
					subWorkflows = make(map[string]*cwl.GraphDocument)
				}
				subWorkflows[toolID] = subGraph
				p.logger.Debug("loaded external workflow", "path", step.Run, "id", toolID)

			default:
				tool, err := p.parseTool(toolRaw, wfDefs, false)
				if err != nil {
					return nil, fmt.Errorf("parse external tool %s: %w", step.Run, err)
				}
				if tool.ID == "" {
					tool.ID = toolID
				}
				tools[toolID] = tool // keyed by basename, see exprTools above (#281)
				p.logger.Debug("loaded external tool", "path", step.Run, "key", toolID, "id", tool.ID)
			}
		}
	}

	return &cwl.GraphDocument{
		CWLVersion:      version,
		OriginalClass:   "Workflow",
		Workflow:        wfResult.Workflow,
		Tools:           tools,
		ExpressionTools: exprTools,
		SubWorkflows:    subWorkflows,
	}, nil
}

// wrapToolAsWorkflow wraps a bare CommandLineTool or ExpressionTool in a synthetic single-step Workflow.
func (p *Parser) wrapToolAsWorkflow(toolRaw map[string]any, version string) (*cwl.GraphDocument, error) {
	class := stringField(toolRaw, "class")
	defs := defsFromRawRequirements(toolRaw, nil)

	var toolID string
	var toolDoc string
	var toolHints map[string]any
	var cmdTool *cwl.CommandLineTool
	var exprTool *cwl.ExpressionTool
	var wfInputs map[string]cwl.InputParam
	var wfOutputs map[string]cwl.OutputParam
	var stepOutIDs []string
	var stepIn map[string]cwl.StepInput

	if class == "ExpressionTool" {
		// Parse as ExpressionTool.
		var err error
		exprTool, err = p.parseExpressionTool(toolRaw, defs)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", class, err)
		}
		toolID = exprTool.ID
		if toolID == "" {
			toolID = "tool"
			exprTool.ID = toolID
		}
		toolDoc = exprTool.Doc
		toolHints = exprTool.Hints

		// Build workflow inputs.
		wfInputs = make(map[string]cwl.InputParam)
		for id, inp := range exprTool.Inputs {
			wfInputs[id] = cwl.InputParam{
				Type:       inp.Type,
				Doc:        inp.Doc,
				Default:    inp.Default,
				TypeSchema: inp.TypeSchema,
			}
		}

		// Build workflow outputs.
		wfOutputs = make(map[string]cwl.OutputParam)
		stepOutIDs = make([]string, 0, len(exprTool.Outputs))
		for id, out := range exprTool.Outputs {
			wfOutputs[id] = cwl.OutputParam{
				Type:         out.Type,
				OutputSource: "run_tool/" + id,
			}
			stepOutIDs = append(stepOutIDs, id)
		}

		// Build step inputs.
		stepIn = make(map[string]cwl.StepInput)
		for id := range exprTool.Inputs {
			stepIn[id] = cwl.StepInput{Sources: []string{id}}
		}
	} else {
		// Parse as CommandLineTool.
		var err error
		cmdTool, err = p.parseTool(toolRaw, defs, false)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", class, err)
		}
		toolID = cmdTool.ID
		if toolID == "" {
			toolID = "tool"
			cmdTool.ID = toolID
		}
		toolDoc = cmdTool.Doc
		toolHints = cmdTool.Hints

		// Build workflow inputs.
		wfInputs = make(map[string]cwl.InputParam)
		for id, inp := range cmdTool.Inputs {
			wfInputs[id] = cwl.InputParam{
				Type:           inp.Type,
				Doc:            inp.Doc,
				Default:        inp.Default,
				RecordFields:   inp.RecordFields,
				SecondaryFiles: inp.SecondaryFiles,
				TypeSchema:     inp.TypeSchema,
			}
		}

		// Build workflow outputs.
		wfOutputs = make(map[string]cwl.OutputParam)
		stepOutIDs = make([]string, 0, len(cmdTool.Outputs))
		for id, out := range cmdTool.Outputs {
			wfOutputs[id] = cwl.OutputParam{
				Type:         out.Type,
				OutputSource: "run_tool/" + id,
			}
			stepOutIDs = append(stepOutIDs, id)
		}

		// Build step inputs.
		stepIn = make(map[string]cwl.StepInput)
		for id := range cmdTool.Inputs {
			stepIn[id] = cwl.StepInput{Sources: []string{id}}
		}
	}

	// Create synthetic workflow with single step.
	wf := &cwl.Workflow{
		ID:         "main",
		Class:      "Workflow",
		CWLVersion: version,
		Doc:        toolDoc,
		Inputs:     wfInputs,
		Outputs:    wfOutputs,
		Steps: map[string]cwl.Step{
			"run_tool": {
				Run: "#" + toolID,
				In:  stepIn,
				Out: stepOutIDs,
			},
		},
	}

	// Copy hints from tool to step if present. A Shock image (its
	// DockerRequirement and gowe:Image) and a fetch dataset stay the tool's
	// own: a step never declares one (checkImagePlacement,
	// checkResourceDataPlacement), and the tool is checked itself.
	if toolHints != nil {
		wf.Steps["run_tool"] = cwl.Step{
			Run:   "#" + toolID,
			In:    stepIn,
			Out:   stepOutIDs,
			Hints: withoutFetchDatasets(withoutShockImage(toolHints)),
		}
	}

	p.logger.Debug("auto-wrapped tool as workflow", "tool_id", toolID, "class", class)

	graph := &cwl.GraphDocument{
		CWLVersion:    version,
		OriginalClass: class,
		Workflow:      wf,
		Tools:         make(map[string]*cwl.CommandLineTool),
	}

	if exprTool != nil {
		graph.ExpressionTools = map[string]*cwl.ExpressionTool{toolID: exprTool}
	} else {
		graph.Tools[toolID] = cmdTool
	}

	return graph, nil
}

// workflowParseResult holds the result of parsing a workflow.
type workflowParseResult struct {
	Workflow              *cwl.Workflow
	InlineTools           map[string]*cwl.CommandLineTool
	InlineExpressionTools map[string]*cwl.ExpressionTool
	InlineWorkflows       map[string]*cwl.GraphDocument
}

// parseWorkflow parses a single CWL Workflow from a raw map.
// defs carries SchemaDefRequirement types collected from an enclosing
// document (e.g. $graph siblings or a parent workflow); it may be nil. It is
// merged with this workflow's own requirements before resolving its inputs'
// named types, and the merged result is threaded into steps.
func (p *Parser) parseWorkflow(raw map[string]any, defs *schemaDefs) (workflowParseResult, error) {
	result := workflowParseResult{
		InlineTools:           make(map[string]*cwl.CommandLineTool),
		InlineExpressionTools: make(map[string]*cwl.ExpressionTool),
	}

	wf := &cwl.Workflow{
		ID:           stringField(raw, "id"),
		Class:        stringField(raw, "class"),
		CWLVersion:   stringField(raw, "cwlVersion"),
		Label:        stringField(raw, "label"),
		Doc:          stringField(raw, "doc"),
		Inputs:       make(map[string]cwl.InputParam),
		Outputs:      make(map[string]cwl.OutputParam),
		Steps:        make(map[string]cwl.Step),
		Hints:        normalizeHintsToMap(raw["hints"]),
		Requirements: normalizeHintsToMap(raw["requirements"]),
	}

	// Local (this workflow's own) SchemaDefRequirement entries win over
	// inherited (parent-document) ones (#273 review #6).
	localDefs := collectSchemaDefsFromRequirements(wf.Requirements).merge(defs)

	// Parse inputs: supports both array-style and map-style.
	inputs := normalizeToMap(raw["inputs"])
	for id, v := range inputs {
		switch val := v.(type) {
		case string:
			wf.Inputs[id] = cwl.InputParam{Type: val, TypeSchema: normalizeType(val, localDefs, nil)}
		case []any:
			// Type is an array - this is a union type expressed directly as the input value.
			// CWL allows input definitions like:
			//   file1:
			//     - type: array
			//       items: File
			// Serialize the entire array as the type.
			wf.Inputs[id] = cwl.InputParam{Type: serializeCWLType(val), TypeSchema: normalizeType(val, localDefs, nil)}
		case map[string]any:
			// Type can be a string or complex type (record, array, etc.)
			typeVal := stringField(val, "type")
			if typeVal == "" {
				// Complex type - serialize it.
				typeVal = serializeCWLType(val["type"])
			}
			inp := cwl.InputParam{
				Type:         typeVal,
				Doc:          stringField(val, "doc"),
				Default:      val["default"],
				LoadContents: boolField(val, "loadContents"),
				TypeSchema:   normalizeType(val["type"], localDefs, nil),
			}
			// Parse secondaryFiles if present at the input level.
			inp.SecondaryFiles = parseSecondaryFiles(val["secondaryFiles"])

			// Parse record fields if this is a record type.
			if typeMap, ok := val["type"].(map[string]any); ok {
				if typeMap["type"] == "record" {
					inp.RecordFields = parseRecordFields(typeMap["fields"], localDefs, false)
				}
			}
			wf.Inputs[id] = inp
		default:
			return result, fmt.Errorf("input %q: unexpected type %T", id, v)
		}
	}

	// Parse outputs: supports both array-style and map-style.
	outputs := normalizeToMap(raw["outputs"])
	for id, v := range outputs {
		if m, ok := v.(map[string]any); ok {
			// Use serializeCWLType for type to handle complex array types.
			typeVal := stringField(m, "type")
			if typeVal == "" {
				typeVal = serializeCWLType(m["type"])
			}
			outParam := cwl.OutputParam{
				Type:      typeVal,
				Doc:       stringField(m, "doc"),
				PickValue: stringField(m, "pickValue"),
				LinkMerge: stringField(m, "linkMerge"),
			}
			// outputSource can be a string or array of strings.
			if sources := normalizeSourceRefs(m["outputSource"]); len(sources) > 0 {
				if len(sources) == 1 {
					outParam.OutputSource = sources[0]
				} else {
					outParam.OutputSources = sources
				}
			}
			wf.Outputs[id] = outParam
		}
	}

	// Parse steps: supports both array-style and map-style.
	steps := normalizeToMap(raw["steps"])
	for id, v := range steps {
		if m, ok := v.(map[string]any); ok {
			stepResult, err := p.parseStep(m, id, localDefs)
			if err != nil {
				return result, fmt.Errorf("step %q: %w", id, err)
			}
			wf.Steps[id] = stepResult.Step
			// Collect inline tools.
			if stepResult.InlineTool != nil {
				toolID := stepResult.InlineTool.ID
				result.InlineTools[toolID] = stepResult.InlineTool
			}
			if stepResult.InlineExpressionTool != nil {
				toolID := stepResult.InlineExpressionTool.ID
				result.InlineExpressionTools[toolID] = stepResult.InlineExpressionTool
			}
			if stepResult.InlineWorkflow != nil {
				wfID := stepResult.InlineWorkflow.Workflow.ID
				if result.InlineWorkflows == nil {
					result.InlineWorkflows = make(map[string]*cwl.GraphDocument)
				}
				result.InlineWorkflows[wfID] = stepResult.InlineWorkflow
			}
		}
	}

	result.Workflow = wf

	// Validate version constraints.
	if err := validateWorkflowVersion(wf); err != nil {
		return result, err
	}

	return result, nil
}

// validateWorkflowVersion checks that the workflow doesn't use features beyond its declared version.
func validateWorkflowVersion(wf *cwl.Workflow) error {
	version := wf.CWLVersion
	if version == "" {
		return nil // No version specified, skip validation
	}

	// Check v1.2-only features
	isV12 := version == "v1.2"
	isV11OrLater := isV12 || version == "v1.1"

	for stepID, step := range wf.Steps {
		// 'when' is a v1.2 feature (ConditionalFeatureRequirement)
		if step.When != "" && !isV12 {
			return fmt.Errorf("step %q: 'when' clause requires cwlVersion v1.2 or later (document is %s)", stepID, version)
		}

	}

	// Check secondaryFiles with 'required' field (v1.1+ feature)
	for inputID, input := range wf.Inputs {
		for _, sf := range input.SecondaryFiles {
			if sf.Required != nil && !isV11OrLater {
				return fmt.Errorf("input %q: secondaryFiles 'required' field requires cwlVersion v1.1 or later (document is %s)", inputID, version)
			}
		}
	}

	return nil
}

// normalizeToMap converts array-style CWL definitions to map-style.
// CWL supports both: inputs: [{id: x, type: File}] and inputs: {x: {type: File}}.
// Also handles packed format IDs like "#main/input" by extracting the last component.
func normalizeToMap(v any) map[string]any {
	switch val := v.(type) {
	case map[string]any:
		return val
	case []any:
		result := make(map[string]any)
		for _, item := range val {
			if m, ok := item.(map[string]any); ok {
				if id, ok := m["id"].(string); ok {
					// Normalize packed format IDs: "#main/input" -> "input"
					normalizedID := normalizePackedID(id)
					result[normalizedID] = m
				}
			}
		}
		return result
	}
	return make(map[string]any)
}

// normalizePackedID converts a packed format ID to a simple ID.
// "#main/input" -> "input"
// "#main/rev/output" -> "output" (for step outputs)
// "input" -> "input" (already simple)
func normalizePackedID(id string) string {
	// Strip leading #
	id = strings.TrimPrefix(id, "#")

	// Find the last / to get the local name
	lastSlash := strings.LastIndex(id, "/")
	if lastSlash >= 0 {
		return id[lastSlash+1:]
	}
	return id
}

// normalizeHintsToMap converts array-style hints/requirements to map-style keyed by class.
// CWL supports both: hints: [{class: DockerRequirement, ...}] and hints: {DockerRequirement: {...}}.
func normalizeHintsToMap(v any) map[string]any {
	switch val := v.(type) {
	case map[string]any:
		return val
	case []any:
		result := make(map[string]any)
		for _, item := range val {
			if m, ok := item.(map[string]any); ok {
				if class, ok := m["class"].(string); ok {
					result[class] = m
				}
			}
		}
		return result
	}
	return nil
}

// stepParseResult holds the result of parsing a workflow step.
type stepParseResult struct {
	Step                 cwl.Step
	InlineTool           *cwl.CommandLineTool // non-nil if step has inline CommandLineTool
	InlineExpressionTool *cwl.ExpressionTool  // non-nil if step has inline ExpressionTool
	InlineWorkflow       *cwl.GraphDocument   // non-nil if step has inline Workflow
}

// parseStep parses a single CWL workflow step from a raw map. defs carries
// the enclosing workflow's (already-merged) SchemaDefRequirement types,
// propagated to inline tools/expression tools/sub-workflows.
func (p *Parser) parseStep(raw map[string]any, stepID string, defs *schemaDefs) (stepParseResult, error) {
	result := stepParseResult{}

	// Normalize output IDs (packed format uses "#main/rev/output" -> "output")
	outIDs := stringSlice(raw, "out")
	normalizedOut := make([]string, len(outIDs))
	for i, outID := range outIDs {
		normalizedOut[i] = normalizePackedID(outID)
	}

	// Normalize scatter field (packed format uses "#main/rev/input" -> "input")
	scatterIDs := stringSlice(raw, "scatter")
	normalizedScatter := make([]string, len(scatterIDs))
	for i, scatterID := range scatterIDs {
		normalizedScatter[i] = normalizePackedID(scatterID)
	}

	step := cwl.Step{
		Out:           normalizedOut,
		Scatter:       normalizedScatter,
		ScatterMethod: stringField(raw, "scatterMethod"),
		When:          stringField(raw, "when"),
		Hints:         mapField(raw, "hints"),
		Requirements:  mapField(raw, "requirements"),
		In:            make(map[string]cwl.StepInput),
	}

	// Handle 'run' field: can be a string reference or an inline tool map.
	switch runVal := raw["run"].(type) {
	case string:
		step.Run = runVal
	case map[string]any:
		// Inline tool/workflow - check class to determine type.
		class := stringField(runVal, "class")
		inlineID := stepID + "_inline"

		switch class {
		case "ExpressionTool":
			// Parse as ExpressionTool.
			exprTool, err := p.parseExpressionTool(runVal, defs)
			if err != nil {
				return result, fmt.Errorf("parse inline expression tool: %w", err)
			}
			if exprTool.ID == "" {
				exprTool.ID = inlineID
			} else {
				inlineID = exprTool.ID
			}
			step.Run = "#" + inlineID
			result.InlineExpressionTool = exprTool

		case "Workflow":
			// Parse as embedded Workflow.
			subGraph, err := p.parseBareWorkflow(runVal, "", defs)
			if err != nil {
				return result, fmt.Errorf("parse inline workflow: %w", err)
			}
			if subGraph.Workflow.ID == "" {
				subGraph.Workflow.ID = inlineID
			} else {
				inlineID = subGraph.Workflow.ID
			}
			step.Run = "#" + inlineID
			result.InlineWorkflow = subGraph

		default:
			// Parse as CommandLineTool (default).
			tool, err := p.parseTool(runVal, defs, false)
			if err != nil {
				return result, fmt.Errorf("parse inline tool: %w", err)
			}
			if tool.ID == "" {
				tool.ID = inlineID
			} else {
				inlineID = tool.ID
			}
			step.Run = "#" + inlineID
			result.InlineTool = tool
		}
	}

	// Parse step inputs: supports both array-style and map-style.
	in := normalizeToMap(raw["in"])
	for id, v := range in {
		switch val := v.(type) {
		case string:
			step.In[id] = cwl.StepInput{Sources: []string{normalizeSourceRef(val)}}
		case []any:
			// List of sources directly (MultipleInputFeatureRequirement shorthand)
			step.In[id] = cwl.StepInput{Sources: normalizeSourceRefs(val)}
		case map[string]any:
			step.In[id] = cwl.StepInput{
				Sources:      normalizeSourceRefs(val["source"]),
				Default:      val["default"],
				ValueFrom:    stringField(val, "valueFrom"),
				LoadContents: boolField(val, "loadContents"),
				LinkMerge:    stringField(val, "linkMerge"),
				PickValue:    stringField(val, "pickValue"),
			}
		}
	}

	result.Step = step
	return result, nil
}

// normalizeSourceRef normalizes a packed format source reference.
// "#main/input" -> "input" (workflow input)
// "#main/rev/output" -> "rev/output" (step output)
// "echo_1/fileout" -> "echo_1/fileout" (already local step/output reference)
func normalizeSourceRef(source string) string {
	if source == "" {
		return ""
	}

	// Only normalize if it has a leading # (packed format)
	if !strings.HasPrefix(source, "#") {
		// Already a local reference like "input" or "echo_1/fileout"
		return source
	}

	// Strip leading #
	source = source[1:]

	// Count slashes to determine type
	parts := strings.Split(source, "/")
	if len(parts) <= 1 {
		// Simple ID like "#echo" -> "echo"
		return source
	}

	// If format is "workflow/input" -> "input"
	// If format is "workflow/step/output" -> "step/output"
	if len(parts) == 2 {
		// "main/input" means workflow input "input"
		return parts[len(parts)-1]
	}
	if len(parts) == 3 {
		// "main/rev/output" means step "rev" output "output"
		return parts[1] + "/" + parts[2]
	}

	// Fallback - return last component
	return parts[len(parts)-1]
}

// normalizeSourceRefs handles step input source which can be a string or array.
// Returns a slice of normalized source references.
func normalizeSourceRefs(source any) []string {
	if source == nil {
		return nil
	}
	switch v := source.(type) {
	case string:
		if v == "" {
			return nil
		}
		return []string{normalizeSourceRef(v)}
	case []any:
		result := make([]string, 0, len(v))
		for _, s := range v {
			if str, ok := s.(string); ok && str != "" {
				result = append(result, normalizeSourceRef(str))
			}
		}
		return result
	case []string:
		result := make([]string, 0, len(v))
		for _, s := range v {
			if s != "" {
				result = append(result, normalizeSourceRef(s))
			}
		}
		return result
	}
	return nil
}

// ParseToolFromMap parses a CWL CommandLineTool from a raw map[string]any.
// This is the exported entry point used by executor/worker paths to
// re-parse a task.Tool map (a previously-parsed cwl.CommandLineTool that was
// JSON-marshalled into the task and is now being read back). In this path,
// TypeSchema is taken verbatim from the "typeSchema" key of each input (or
// record field) when present, and stays nil otherwise — it is NEVER
// re-derived from the already-flattened "type" string, since that would
// lose information (e.g. [File, File[]] flattened to "File?").
func (p *Parser) ParseToolFromMap(raw map[string]any) (*cwl.CommandLineTool, error) {
	return p.parseTool(raw, nil, true)
}

// parseTool parses a single CWL CommandLineTool from a raw map.
// defs carries SchemaDefRequirement types collected from an enclosing
// document; merged with this tool's own requirements. fromTaskMap
// distinguishes a source-CWL parse (false: TypeSchema computed via
// normalizeType) from a re-parse of a JSON-serialized task.Tool map (true:
// TypeSchema read back verbatim from the "typeSchema" key, defs unused).
func (p *Parser) parseTool(raw map[string]any, defs *schemaDefs, fromTaskMap bool) (*cwl.CommandLineTool, error) {
	tool := &cwl.CommandLineTool{
		ID:           stringField(raw, "id"),
		Class:        stringField(raw, "class"),
		CWLVersion:   stringField(raw, "cwlVersion"),
		Doc:          stringField(raw, "doc"),
		Label:        stringField(raw, "label"),
		BaseCommand:  raw["baseCommand"],
		Hints:        normalizeHintsToMap(raw["hints"]),
		Requirements: normalizeHintsToMap(raw["requirements"]),
		Stdin:        stringField(raw, "stdin"),
		Stdout:       stringField(raw, "stdout"),
		Stderr:       stringField(raw, "stderr"),
		Inputs:       make(map[string]cwl.ToolInputParam),
		Outputs:      make(map[string]cwl.ToolOutputParam),
	}

	// Parse arguments array.
	// CWL spec: array<string | Expression | CommandLineBinding>
	if args, ok := raw["arguments"].([]any); ok {
		for _, arg := range args {
			switch a := arg.(type) {
			case string:
				// String literal or expression.
				tool.Arguments = append(tool.Arguments, cwl.ArgumentEntry{
					StringValue: a,
					IsString:    true,
				})
			case map[string]any:
				// Structured argument (CommandLineBinding).
				parsedArg := parseArgument(a)
				tool.Arguments = append(tool.Arguments, cwl.ArgumentEntry{
					Binding:  &parsedArg,
					IsString: false,
				})
			}
		}
	}

	// Parse exit codes.
	tool.SuccessCodes = intSlice(raw, "successCodes")
	tool.TemporaryFailCodes = intSlice(raw, "temporaryFailCodes")
	tool.PermanentFailCodes = intSlice(raw, "permanentFailCodes")

	// Local (this tool's own) SchemaDefRequirement entries win over
	// inherited (parent-document) ones (#273 review #6).
	localDefs := collectSchemaDefsFromRequirements(tool.Requirements).merge(defs)

	// Parse tool inputs: supports both array-style and map-style.
	inputs := normalizeToMap(raw["inputs"])
	for id, v := range inputs {
		switch val := v.(type) {
		case string:
			tool.Inputs[id] = cwl.ToolInputParam{Type: val, TypeSchema: normalizeType(val, localDefs, nil)}
		case map[string]any:
			tool.Inputs[id] = parseToolInput(val, localDefs, fromTaskMap)
		}
	}

	// Parse tool outputs: supports both array-style and map-style, and shorthand types.
	outputs := normalizeToMap(raw["outputs"])
	for id, v := range outputs {
		switch val := v.(type) {
		case string:
			// Shorthand format: output_id: type_name (e.g., "stdout_file: stdout")
			tool.Outputs[id] = cwl.ToolOutputParam{Type: val, TypeSchema: normalizeType(val, localDefs, nil)}
		case map[string]any:
			tool.Outputs[id] = parseToolOutput(val, localDefs, fromTaskMap)
		}
	}

	// Validate version constraints.
	if err := validateToolVersion(tool); err != nil {
		return nil, err
	}

	return tool, nil
}

// validateToolVersion checks that the tool doesn't use features beyond its declared version.
func validateToolVersion(tool *cwl.CommandLineTool) error {
	version := tool.CWLVersion
	if version == "" {
		return nil // No version specified, skip validation
	}

	isV12 := version == "v1.2"
	isV11OrLater := isV12 || version == "v1.1"

	// Check secondaryFiles with 'required' field (v1.1+ feature)
	for inputID, input := range tool.Inputs {
		for _, sf := range input.SecondaryFiles {
			if sf.Required != nil && !isV11OrLater {
				return fmt.Errorf("input %q: secondaryFiles 'required' field requires cwlVersion v1.1 or later (document is %s)", inputID, version)
			}
		}
	}

	// ResourceRequirement coresMin/coresMax can be non-integer in v1.2+
	if tool.Requirements != nil {
		if resReq, ok := tool.Requirements["ResourceRequirement"].(map[string]any); ok {
			for _, field := range []string{"coresMin", "coresMax"} {
				if val, exists := resReq[field]; exists {
					if f, ok := val.(float64); ok && f != float64(int(f)) && !isV12 {
						return fmt.Errorf("ResourceRequirement %s: non-integer values require cwlVersion v1.2 or later (document is %s)", field, version)
					}
				}
			}
		}
	}

	return nil
}

// parseExpressionTool parses a CWL ExpressionTool from a raw map.
// defs carries SchemaDefRequirement types collected from an enclosing
// document; merged with this tool's own requirements. ExpressionTool has no
// task-map re-parse path of its own (the scheduler/worker unmarshal straight
// into cwl.ExpressionTool via encoding/json, which the TypeSchema json tag
// already covers), so this always computes TypeSchema via normalizeType.
func (p *Parser) parseExpressionTool(raw map[string]any, defs *schemaDefs) (*cwl.ExpressionTool, error) {
	tool := &cwl.ExpressionTool{
		ID:           stringField(raw, "id"),
		Class:        stringField(raw, "class"),
		CWLVersion:   stringField(raw, "cwlVersion"),
		Doc:          stringField(raw, "doc"),
		Label:        stringField(raw, "label"),
		Expression:   stringField(raw, "expression"),
		Hints:        normalizeHintsToMap(raw["hints"]),
		Requirements: normalizeHintsToMap(raw["requirements"]),
		Inputs:       make(map[string]cwl.ToolInputParam),
		Outputs:      make(map[string]cwl.ExpressionToolOutputParam),
	}

	// Local (this tool's own) SchemaDefRequirement entries win over
	// inherited (parent-document) ones (#273 review #6).
	localDefs := collectSchemaDefsFromRequirements(tool.Requirements).merge(defs)

	// Parse tool inputs: supports both array-style and map-style.
	inputs := normalizeToMap(raw["inputs"])
	for id, v := range inputs {
		switch val := v.(type) {
		case string:
			tool.Inputs[id] = cwl.ToolInputParam{Type: val, TypeSchema: normalizeType(val, localDefs, nil)}
		case map[string]any:
			tool.Inputs[id] = parseToolInput(val, localDefs, false)
		}
	}

	// Parse tool outputs: supports both array-style and map-style.
	outputs := normalizeToMap(raw["outputs"])
	for id, v := range outputs {
		switch val := v.(type) {
		case string:
			tool.Outputs[id] = cwl.ExpressionToolOutputParam{Type: val}
		case map[string]any:
			tool.Outputs[id] = cwl.ExpressionToolOutputParam{
				Type:   stringField(val, "type"),
				Doc:    stringField(val, "doc"),
				Label:  stringField(val, "label"),
				Format: val["format"],
			}
		}
	}

	return tool, nil
}

// parseToolInput parses a single tool input parameter from a raw map.
// defs is used to inline named SchemaDefRequirement types when computing
// TypeSchema. fromTaskMap distinguishes a source-CWL parse (TypeSchema
// computed via normalizeType) from a re-parse of a JSON-serialized
// task.Tool map (TypeSchema read back verbatim from val["typeSchema"], nil
// if absent — never derived from the already-flattened "type" string).
func parseToolInput(val map[string]any, defs *schemaDefs, fromTaskMap bool) cwl.ToolInputParam {
	typeStr := stringField(val, "type")
	if typeStr == "" {
		// Complex type (record array, null union, etc.) — serialize to string tag.
		typeStr = serializeCWLType(val["type"])
	}

	inp := cwl.ToolInputParam{
		Type:         typeStr,
		Doc:          stringField(val, "doc"),
		Label:        stringField(val, "label"),
		Default:      val["default"],
		Format:       val["format"],
		Streamable:   boolField(val, "streamable"),
		LoadContents: boolField(val, "loadContents"),
		LoadListing:  stringField(val, "loadListing"),
	}

	if fromTaskMap {
		if ts, ok := val["typeSchema"]; ok {
			inp.TypeSchema = ts
		}
	} else {
		inp.TypeSchema = normalizeType(val["type"], defs, nil)
	}

	// Parse inputBinding.
	if ib, ok := val["inputBinding"].(map[string]any); ok {
		inp.InputBinding = parseInputBinding(ib)
	}

	// Parse item-level inputBinding from array type definition.
	// Example: type: { type: array, items: File, inputBinding: { prefix: "-YYY" } }
	// Also handles union types like ["null", {type: array, items: File, inputBinding: ...}].
	typeMap, _ := val["type"].(map[string]any)
	if typeMap == nil {
		// Union type: find the array or record member.
		if typeArr, ok := val["type"].([]any); ok {
			for _, member := range typeArr {
				if m, ok := member.(map[string]any); ok {
					typeMap = m
					break
				}
			}
		}
	}
	if typeMap != nil {
		if typeMap["type"] == "array" {
			if itemIB, ok := typeMap["inputBinding"].(map[string]any); ok {
				inp.ItemInputBinding = parseInputBinding(itemIB)
			}
			// Extract item type name(s) for schema type lookup.
			inp.ArrayItemTypes = extractArrayItemTypes(typeMap["items"])
		}
		// Parse record field definitions.
		// Example: type: { type: record, fields: [{name: a, type: int, inputBinding: {prefix: -a}}] }
		if typeMap["type"] == "record" {
			inp.RecordFields = parseRecordFields(typeMap["fields"], defs, fromTaskMap)
		}
	}

	// When re-parsing from JSON-serialized task.Tool, the type is already a string
	// (e.g. "File[]") and the structured fields were serialized as separate JSON keys.
	// Recover them so executor/worker paths have full type information.
	if inp.ItemInputBinding == nil {
		if itemIB, ok := val["itemInputBinding"].(map[string]any); ok {
			inp.ItemInputBinding = parseInputBinding(itemIB)
		}
	}
	if len(inp.RecordFields) == 0 {
		if rf := val["recordFields"]; rf != nil {
			inp.RecordFields = parseRecordFields(rf, defs, fromTaskMap)
		}
	}
	if len(inp.ArrayItemTypes) == 0 {
		if ait, ok := val["arrayItemTypes"].([]any); ok {
			for _, item := range ait {
				if s, ok := item.(string); ok {
					inp.ArrayItemTypes = append(inp.ArrayItemTypes, s)
				}
			}
		}
	}

	// Parse secondaryFiles.
	inp.SecondaryFiles = parseSecondaryFiles(val["secondaryFiles"])

	return inp
}

// extractArrayItemTypes extracts item type name(s) from array type items field.
// Returns type names for schema type lookup (e.g., ["#Stage"] or ["#Map1", "#Map2"]).
func extractArrayItemTypes(items any) []string {
	switch it := items.(type) {
	case string:
		return []string{it}
	case []any:
		// Union of types.
		var types []string
		for _, item := range it {
			if s, ok := item.(string); ok {
				types = append(types, s)
			}
		}
		return types
	}
	return nil
}

// parseToolOutput parses a single tool output parameter from a raw map.
// defs inlines named SchemaDefRequirement types when computing TypeSchema;
// fromTaskMap reads the already-computed "typeSchema" key back verbatim
// instead (a re-parse of a JSON-serialized task.Tool), as for inputs.
func parseToolOutput(m map[string]any, defs *schemaDefs, fromTaskMap bool) cwl.ToolOutputParam {
	out := cwl.ToolOutputParam{
		Type:       stringField(m, "type"),
		Doc:        stringField(m, "doc"),
		Label:      stringField(m, "label"),
		Format:     m["format"],
		Streamable: boolField(m, "streamable"),
	}

	if fromTaskMap {
		if ts, ok := m["typeSchema"]; ok {
			out.TypeSchema = ts
		}
	} else {
		out.TypeSchema = normalizeType(m["type"], defs, nil)
	}

	// Parse outputBinding.
	if ob, ok := m["outputBinding"].(map[string]any); ok {
		out.OutputBinding = parseOutputBinding(ob)
	}

	// Parse secondaryFiles.
	out.SecondaryFiles = parseSecondaryFiles(m["secondaryFiles"])

	// Check for record type with fields.
	if typeMap, ok := m["type"].(map[string]any); ok {
		if typeStr, ok := typeMap["type"].(string); ok && typeStr == "record" {
			out.Type = "record"
			out.OutputRecordFields = parseOutputRecordFields(typeMap["fields"])
		}
	}

	// When re-parsing from JSON-serialized task.Tool, the type is already a string
	// and outputRecordFields were serialized as a separate JSON key.
	if len(out.OutputRecordFields) == 0 {
		if orf := m["outputRecordFields"]; orf != nil {
			out.OutputRecordFields = parseOutputRecordFields(orf)
		}
	}

	return out
}

// parseOutputRecordFields parses output record fields from a raw value.
func parseOutputRecordFields(v any) []cwl.OutputRecordField {
	if v == nil {
		return nil
	}

	var fields []cwl.OutputRecordField

	switch val := v.(type) {
	case []any:
		// Array-style fields: [{name: f1, type: File, ...}, ...]
		for _, item := range val {
			if fm, ok := item.(map[string]any); ok {
				fields = append(fields, parseOutputRecordField(fm))
			}
		}
	case map[string]any:
		// Map-style fields: {f1: {type: File, ...}, ...}
		for name, field := range val {
			if fm, ok := field.(map[string]any); ok {
				f := parseOutputRecordField(fm)
				f.Name = name
				fields = append(fields, f)
			}
		}
	}

	return fields
}

// parseOutputRecordField parses a single output record field.
func parseOutputRecordField(m map[string]any) cwl.OutputRecordField {
	field := cwl.OutputRecordField{
		Name:  stringField(m, "name"),
		Doc:   stringField(m, "doc"),
		Label: stringField(m, "label"),
	}

	// Parse type - can be string or complex type.
	if typeStr, ok := m["type"].(string); ok {
		field.Type = typeStr
	} else {
		field.Type = serializeCWLType(m["type"])
	}

	// Parse outputBinding.
	if ob, ok := m["outputBinding"].(map[string]any); ok {
		field.OutputBinding = parseOutputBinding(ob)
	}

	// Parse secondaryFiles.
	field.SecondaryFiles = parseSecondaryFiles(m["secondaryFiles"])

	// Parse format (can be string or expression).
	field.Format = m["format"]

	return field
}

// parseInputBinding parses a CWL inputBinding from a raw map.
func parseInputBinding(ib map[string]any) *cwl.InputBinding {
	binding := &cwl.InputBinding{
		Prefix:        stringField(ib, "prefix"),
		ItemSeparator: stringField(ib, "itemSeparator"),
		ValueFrom:     stringField(ib, "valueFrom"),
		LoadContents:  boolField(ib, "loadContents"),
	}

	// Parse position (can be int or expression string).
	if pos, ok := ib["position"]; ok {
		switch p := pos.(type) {
		case int:
			binding.Position = p
		case float64:
			binding.Position = int(p)
		case string:
			binding.Position = p
		}
	}

	// Parse separate (default is true).
	if sep, ok := ib["separate"]; ok {
		if b, ok := sep.(bool); ok {
			binding.Separate = &b
		}
	}

	// Parse shellQuote (default is true).
	if sq, ok := ib["shellQuote"]; ok {
		if b, ok := sq.(bool); ok {
			binding.ShellQuote = &b
		}
	}

	return binding
}

// parseRecordFields parses record field definitions from a CWL type.
// Fields can be an array or map of field definitions. defs/fromTaskMap are
// forwarded to parseRecordField for TypeSchema (see parseToolInput).
func parseRecordFields(fields any, defs *schemaDefs, fromTaskMap bool) []cwl.RecordField {
	if fields == nil {
		return nil
	}

	var result []cwl.RecordField

	switch f := fields.(type) {
	case []any:
		// Array of field definitions.
		for _, item := range f {
			if fieldMap, ok := item.(map[string]any); ok {
				result = append(result, parseRecordField(fieldMap, defs, fromTaskMap))
			}
		}
	case map[string]any:
		// Map of field name -> field definition.
		for name, val := range f {
			if fieldMap, ok := val.(map[string]any); ok {
				field := parseRecordField(fieldMap, defs, fromTaskMap)
				field.Name = name
				result = append(result, field)
			}
		}
	}

	return result
}

// parseRecordField parses a single record field definition. fromTaskMap
// distinguishes a source-CWL parse (TypeSchema computed via normalizeType)
// from a re-parse of a JSON-serialized task.Tool map (TypeSchema read back
// verbatim from m["typeSchema"], nil if absent).
func parseRecordField(m map[string]any, defs *schemaDefs, fromTaskMap bool) cwl.RecordField {
	field := cwl.RecordField{
		Name:  stringField(m, "name"),
		Type:  serializeCWLType(m["type"]),
		Doc:   stringField(m, "doc"),
		Label: stringField(m, "label"),
	}

	if fromTaskMap {
		if ts, ok := m["typeSchema"]; ok {
			field.TypeSchema = ts
		}
	} else {
		field.TypeSchema = normalizeType(m["type"], defs, nil)
	}

	// Parse inputBinding for this field.
	if ib, ok := m["inputBinding"].(map[string]any); ok {
		field.InputBinding = parseInputBinding(ib)
	}

	// Parse secondaryFiles for this field.
	field.SecondaryFiles = parseSecondaryFiles(m["secondaryFiles"])

	// Parse format for this field.
	field.Format = m["format"]

	return field
}

// parseOutputBinding parses a CWL outputBinding from a raw map.
func parseOutputBinding(ob map[string]any) *cwl.OutputBinding {
	binding := &cwl.OutputBinding{
		LoadContents: boolField(ob, "loadContents"),
		LoadListing:  stringField(ob, "loadListing"),
		OutputEval:   stringField(ob, "outputEval"),
	}

	// Glob can be string or []string.
	if glob, ok := ob["glob"]; ok {
		binding.Glob = glob
	}

	return binding
}

// parseArgument parses a structured argument from a raw map.
func parseArgument(a map[string]any) cwl.Argument {
	arg := cwl.Argument{
		Prefix:    stringField(a, "prefix"),
		ValueFrom: stringField(a, "valueFrom"),
	}

	// Parse position (can be int or expression string).
	if pos, ok := a["position"]; ok {
		switch p := pos.(type) {
		case int:
			arg.Position = p
		case float64:
			arg.Position = int(p)
		case string:
			arg.Position = p
		}
	}

	// Parse separate.
	if sep, ok := a["separate"]; ok {
		if b, ok := sep.(bool); ok {
			arg.Separate = &b
		}
	}

	// Parse shellQuote.
	if sq, ok := a["shellQuote"]; ok {
		if b, ok := sq.(bool); ok {
			arg.ShellQuote = &b
		}
	}

	return arg
}

// parseSecondaryFiles parses the secondaryFiles field.
// Handles the CWL shorthand: ".bai?" means {pattern: ".bai", required: false}
func parseSecondaryFiles(v any) []cwl.SecondaryFileSchema {
	if v == nil {
		return nil
	}

	var result []cwl.SecondaryFileSchema

	switch sf := v.(type) {
	case string:
		// Single pattern string.
		result = append(result, parseSecondaryFilePattern(sf))
	case []any:
		for _, item := range sf {
			switch s := item.(type) {
			case string:
				result = append(result, parseSecondaryFilePattern(s))
			case map[string]any:
				result = append(result, cwl.SecondaryFileSchema{
					Pattern:  stringField(s, "pattern"),
					Required: s["required"],
				})
			}
		}
	case map[string]any:
		// Single structured entry.
		result = append(result, cwl.SecondaryFileSchema{
			Pattern:  stringField(sf, "pattern"),
			Required: sf["required"],
		})
	}

	return result
}

// parseSecondaryFilePattern parses a string pattern, handling the ? suffix for optional.
// ".bai" -> {pattern: ".bai", required: nil (defaults to true)}
// ".bai?" -> {pattern: ".bai", required: false}
func parseSecondaryFilePattern(pattern string) cwl.SecondaryFileSchema {
	// Check for trailing ? which means optional (but not inside expressions).
	// Don't strip ? from expressions like $(...) or ${...}
	if strings.HasSuffix(pattern, "?") && !strings.Contains(pattern, "$(") && !strings.Contains(pattern, "${") {
		return cwl.SecondaryFileSchema{
			Pattern:  pattern[:len(pattern)-1],
			Required: false,
		}
	}
	return cwl.SecondaryFileSchema{Pattern: pattern}
}

// ToModel converts a typed CWL GraphDocument to a domain model Workflow.
func (p *Parser) ToModel(graph *cwl.GraphDocument, name string) (*model.Workflow, error) {
	wf := graph.Workflow
	now := time.Now().UTC()

	mw := &model.Workflow{
		Name:        name,
		CWLVersion:  graph.CWLVersion,
		Description: wf.Doc,
		CreatedAt:   now,
		UpdatedAt:   now,
	}

	if err := rejectExecutionUnderRequirements("workflow", wf.Requirements); err != nil {
		return nil, err
	}
	if err := checkServicePlacement(graph); err != nil {
		return nil, err
	}
	if err := checkGPUMemoryPlacement(graph); err != nil {
		return nil, err
	}
	if err := checkImagePlacement(graph); err != nil {
		return nil, err
	}
	if err := checkLabelsPlacement(graph); err != nil {
		return nil, err
	}
	if err := checkResourceDataPlacement(graph, graph.Namespaces, false); err != nil {
		return nil, err
	}

	// Convert inputs.
	for id, inp := range wf.Inputs {
		mw.Inputs = append(mw.Inputs, model.WorkflowInput{
			ID:   id,
			Type: inp.Type,
			// An input may be omitted at submission if its type is nullable (a
			// "?" suffix) or it carries a default. Required only when neither
			// holds — matching CWL v1.2 and the server-side validation guard.
			Required: !strings.HasSuffix(inp.Type, "?") && inp.Default == nil,
			Default:  inp.Default,
			Doc:      inp.Doc,
		})
	}
	sort.Slice(mw.Inputs, func(i, j int) bool {
		return mw.Inputs[i].ID < mw.Inputs[j].ID
	})

	// Convert outputs.
	for id, out := range wf.Outputs {
		mw.Outputs = append(mw.Outputs, model.WorkflowOutput{
			ID:            id,
			Type:          out.Type,
			OutputSource:  out.OutputSource,
			OutputSources: out.OutputSources,
			PickValue:     out.PickValue,
			LinkMerge:     out.LinkMerge,
		})
	}
	sort.Slice(mw.Outputs, func(i, j int) bool {
		return mw.Outputs[i].ID < mw.Outputs[j].ID
	})

	// Build workflow input set for DependsOn computation.
	inputIDs := make(map[string]bool, len(wf.Inputs))
	for id := range wf.Inputs {
		inputIDs[id] = true
	}

	// Top-level cwltool:Secrets declaration: every named input must be a
	// declared workflow input, so submission-time secret extraction (owned
	// by another agent) can trust the list without re-validating it.
	for _, id := range extractSecretInputs(wf.Hints, wf.Requirements, graph.Namespaces) {
		if !inputIDs[id] {
			return nil, fmt.Errorf("cwltool:Secrets: unknown input %q", id)
		}
		mw.SecretInputs = append(mw.SecretInputs, id)
	}

	// Convert steps.
	for stepID, step := range wf.Steps {
		toolRef := strings.TrimPrefix(step.Run, "#")

		ms := model.Step{
			ID:            stepID,
			ToolRef:       toolRef,
			Out:           step.Out,
			Scatter:       step.Scatter,
			ScatterMethod: step.ScatterMethod,
			When:          step.When,
		}

		// Convert step inputs, preserving all CWL semantics.
		for inID, si := range step.In {
			// For backwards compat, also set comma-joined Source.
			source := ""
			if len(si.Sources) == 1 {
				source = si.Sources[0]
			} else if len(si.Sources) > 1 {
				source = strings.Join(si.Sources, ",")
			}
			ms.In = append(ms.In, model.StepInput{
				ID:           inID,
				Sources:      si.Sources,
				Source:       source,
				Default:      si.Default,
				ValueFrom:    si.ValueFrom,
				LoadContents: si.LoadContents,
				LinkMerge:    si.LinkMerge,
				PickValue:    si.PickValue,
			})
		}
		sort.Slice(ms.In, func(i, j int) bool {
			return ms.In[i].ID < ms.In[j].ID
		})

		// Resolve inline tool from graph.
		if tool, ok := graph.Tools[toolRef]; ok {
			inlineTool, err := convertTool(tool, graph.Namespaces)
			if err != nil {
				return nil, fmt.Errorf("step %s: %w", stepID, err)
			}
			ms.ToolInline = inlineTool
		}

		// gowe:Execution is honoured under hints only (never requirements).
		if err := rejectExecutionUnderRequirements("step "+stepID, step.Requirements); err != nil {
			return nil, err
		}

		// Extract GoWe hints from the step and the resolved tool and merge
		// them field-wise (mergeStepHints): the step may route, never inject.
		// The step's requirements are read for the GPU count
		// (CUDARequirement) and gowe:Service only; its other requirements do
		// not route.
		stepReqs := cudaRequirementsOnly(step.Requirements, graph.Namespaces)
		if v, ok := step.Requirements[serviceHintClass]; ok {
			if stepReqs == nil {
				stepReqs = map[string]any{}
			}
			stepReqs[serviceHintClass] = v
		}
		stepHints, err := extractStepHintsNS(step.Hints, stepReqs, graph.Namespaces)
		if err != nil {
			return nil, fmt.Errorf("step %s: %w", stepID, err)
		}
		var toolHints *model.StepHints
		if ms.ToolInline != nil {
			toolHints = ms.ToolInline.Hints
		}
		ms.Hints = mergeStepHints(toolHints, stepHints)

		// The service in force (the step's, else the tool's) must name an
		// int input of the tool the step runs.
		if ms.Hints != nil && ms.Hints.Service != nil {
			if err := model.CheckServicePortInput(ms.ToolInline, ms.Hints.Service); err != nil {
				return nil, fmt.Errorf("step %s: %w: %w", stepID, ErrInvalidServiceHint, err)
			}
			if err := model.CheckServiceFractionInput(ms.ToolInline, ms.Hints.Service); err != nil {
				return nil, fmt.Errorf("step %s: %w: %w", stepID, ErrInvalidServiceHint, err)
			}
		}
		if ms.Hints != nil && ms.Hints.GPUMemoryMB > 0 && ms.Hints.Service == nil {
			return nil, fmt.Errorf("step %s: %w: gowe:Execution.gpu_memory is only valid on a gowe:Service tool", stepID, ErrInvalidExecutionHint)
		}
		if ms.Hints != nil && ms.Hints.GPUPlacement != "" && ms.Hints.GPUMemoryMB == 0 {
			return nil, fmt.Errorf("step %s: %w: gowe:Execution.gpu_placement is only valid together with gpu_memory", stepID, ErrInvalidExecutionHint)
		}
		// Labels (the step's, else the tool's) need the worker executor and
		// are not for a service.
		if err := checkLabelsExecutor(ms.Hints); err != nil {
			return nil, fmt.Errorf("step %s: %w", stepID, err)
		}
		if ms.Hints != nil && ms.Hints.Labels != "" && ms.Hints.Service != nil {
			return nil, fmt.Errorf("step %s: %w", stepID, labelsErr("is declared for a gowe:Service; a service takes no labels"))
		}

		// Compute DependsOn from source references.
		ms.DependsOn = computeDependsOn(ms.In, inputIDs)

		mw.Steps = append(mw.Steps, ms)
	}
	sort.Slice(mw.Steps, func(i, j int) bool {
		return mw.Steps[i].ID < mw.Steps[j].ID
	})

	return mw, nil
}

// convertTool converts a cwl.CommandLineTool to a model.Tool. namespaces are
// the document's $namespaces (for extension prefixes in hints/requirements).
func convertTool(ct *cwl.CommandLineTool, namespaces map[string]string) (*model.Tool, error) {
	t := &model.Tool{
		ID:    ct.ID,
		Class: ct.Class,
	}

	// Normalize BaseCommand to []string.
	switch bc := ct.BaseCommand.(type) {
	case string:
		t.BaseCommand = []string{bc}
	case []string:
		t.BaseCommand = bc
	case []any:
		for _, v := range bc {
			if s, ok := v.(string); ok {
				t.BaseCommand = append(t.BaseCommand, s)
			}
		}
	}

	// Convert tool inputs.
	for id, inp := range ct.Inputs {
		t.Inputs = append(t.Inputs, model.ToolInput{
			ID:      id,
			Type:    inp.Type,
			Default: inp.Default,
			Doc:     inp.Doc,
		})
	}
	sort.Slice(t.Inputs, func(i, j int) bool {
		return t.Inputs[i].ID < t.Inputs[j].ID
	})

	// Convert tool outputs.
	for id, out := range ct.Outputs {
		to := model.ToolOutput{ID: id, Type: out.Type}
		if out.OutputBinding != nil {
			// Glob can be string or []string; convert to string for model.
			switch g := out.OutputBinding.Glob.(type) {
			case string:
				to.Glob = g
			case []any:
				// Take first glob pattern for the simplified model.
				if len(g) > 0 {
					if s, ok := g[0].(string); ok {
						to.Glob = s
					}
				}
			}
		}
		t.Outputs = append(t.Outputs, to)
	}
	sort.Slice(t.Outputs, func(i, j int) bool {
		return t.Outputs[i].ID < t.Outputs[j].ID
	})

	// gowe:Execution is honoured under hints only (never requirements).
	if err := rejectExecutionUnderRequirements("tool "+ct.ID, ct.Requirements); err != nil {
		return nil, err
	}

	// Extract tool hints (check both hints and requirements for DockerRequirement).
	hints, err := extractStepHintsNS(ct.Hints, ct.Requirements, namespaces)
	if err != nil {
		return nil, fmt.Errorf("tool %s: %w", ct.ID, err)
	}
	if err := checkLabelsExecutor(hints); err != nil {
		return nil, fmt.Errorf("tool %s: %w", ct.ID, err)
	}
	if hints != nil && hints.Labels != "" && hints.Service != nil {
		return nil, fmt.Errorf("tool %s: %w", ct.ID, labelsErr("is declared on a gowe:Service; a service takes no labels"))
	}
	if hints != nil && hints.Service != nil {
		if err := model.CheckServicePortInput(t, hints.Service); err != nil {
			return nil, fmt.Errorf("tool %s: %w: %w", ct.ID, ErrInvalidServiceHint, err)
		}
		if err := model.CheckServiceFractionInput(t, hints.Service); err != nil {
			return nil, fmt.Errorf("tool %s: %w: %w", ct.ID, ErrInvalidServiceHint, err)
		}
	}
	t.Hints = hints

	return t, nil
}

// computeDependsOn extracts step dependencies from source references.
// Source "assemble/contigs" means this step depends on "assemble".
// Bare sources (workflow inputs) create no dependency.
func computeDependsOn(inputs []model.StepInput, workflowInputs map[string]bool) []string {
	seen := make(map[string]bool)
	var deps []string
	for _, si := range inputs {
		sources := si.Sources
		if len(sources) == 0 && si.Source != "" {
			// Fallback for callers that only populate the deprecated comma-joined field.
			sources = strings.Split(si.Source, ",")
		}
		for _, source := range sources {
			if !strings.Contains(source, "/") {
				continue
			}
			stepID := strings.SplitN(source, "/", 2)[0]
			if !seen[stepID] {
				seen[stepID] = true
				deps = append(deps, stepID)
			}
		}
	}
	sort.Strings(deps)
	return deps
}

// --- Helper functions ---

// serializeCWLType converts a complex CWL type (map or array) to a string tag.
// Examples: {type: array, items: {type: record, name: "paired_end_lib"}} → "record:paired_end_lib[]"
// A YAML sequence like ["null", {type: array, ...}] indicates an optional complex type.
func serializeCWLType(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case map[string]any:
		base := stringField(t, "type")
		if base == "array" {
			items := serializeCWLType(t["items"])
			return items + "[]"
		}
		if base == "record" {
			name := stringField(t, "name")
			if name != "" {
				return "record:" + name
			}
			return "record"
		}
		return base
	case []any:
		// Union type like ["null", {type: array, ...}] — find the non-null member.
		for _, member := range t {
			if s, ok := member.(string); ok && s == "null" {
				continue
			}
			inner := serializeCWLType(member)
			if inner != "" {
				return inner + "?"
			}
		}
		return ""
	default:
		return fmt.Sprintf("%v", v)
	}
}

// stringField safely extracts a string from a map.
// For the "type" key specifically, if the value is not a string (e.g., array for union types),
// this returns empty string so that serializeCWLType can handle complex types.
func stringField(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	// For non-string values (arrays, maps), return empty to signal complex type.
	// The caller (parseToolInput) will use serializeCWLType for complex types.
	// Exception: for certain fields like position that might be numeric, use Sprintf.
	if key == "type" {
		return ""
	}
	// Handle YAML type coercion (e.g., position: 1 parsed as int).
	return fmt.Sprintf("%v", v)
}

// stringSlice safely extracts a []string from a map value.
// YAML decoder produces []any, not []string.
// Also handles single string values (e.g., scatter: message).
func stringSlice(m map[string]any, key string) []string {
	v, ok := m[key]
	if !ok {
		return nil
	}
	switch s := v.(type) {
	case string:
		// Handle single string value (e.g., scatter: message)
		return []string{s}
	case []string:
		return s
	case []any:
		var result []string
		for _, item := range s {
			if str, ok := item.(string); ok {
				result = append(result, str)
			}
		}
		if len(result) == 0 {
			return nil
		}
		return result
	}
	return nil
}

// mapField safely extracts a map[string]any from a map.
func mapField(m map[string]any, key string) map[string]any {
	if v, ok := m[key].(map[string]any); ok {
		return v
	}
	return nil
}

// boolField safely extracts a bool from a map.
func boolField(m map[string]any, key string) bool {
	v, ok := m[key]
	if !ok {
		return false
	}
	if b, ok := v.(bool); ok {
		return b
	}
	return false
}

// intSlice safely extracts a []int from a map value.
// YAML decoder produces []any with int/float64 values.
func intSlice(m map[string]any, key string) []int {
	v, ok := m[key]
	if !ok {
		return nil
	}

	switch s := v.(type) {
	case []int:
		return s
	case []any:
		var result []int
		for _, item := range s {
			switch i := item.(type) {
			case int:
				result = append(result, i)
			case float64:
				result = append(result, int(i))
			}
		}
		if len(result) == 0 {
			return nil
		}
		return result
	}
	return nil
}

// cwltoolNamespaceURI is the URI the "cwltool" prefix conventionally
// resolves to (cwltool's extensions.yml, http://commonwl.org/cwltool#).
const cwltoolNamespaceURI = "http://commonwl.org/cwltool#"

// cwltoolSecretsKeys returns every hints/requirements key that could spell
// the cwltool:Secrets extension in a given document: the conventional
// "cwltool:" prefix, the fully-expanded URI form, and any other prefix the
// document's own $namespaces maps to cwltoolNamespaceURI.
func cwltoolSecretsKeys(namespaces map[string]string) []string {
	return cwltoolClassKeys(namespaces, "Secrets")
}

// cwltoolClassKeys returns every hints/requirements key that could spell the
// cwltool extension class name in a given document (see cwltoolSecretsKeys).
// Prefixes other than "cwltool" are appended in sorted order (deterministic).
func cwltoolClassKeys(namespaces map[string]string, name string) []string {
	keys := []string{"cwltool:" + name, cwltoolNamespaceURI + name}
	var prefixes []string
	for prefix, uri := range namespaces {
		if uri == cwltoolNamespaceURI && prefix != "cwltool" {
			prefixes = append(prefixes, prefix)
		}
	}
	sort.Strings(prefixes)
	for _, prefix := range prefixes {
		keys = append(keys, prefix+":"+name)
	}
	return keys
}

// positiveIntValue returns v as an int when it is an integer >= 1 (YAML
// decodes integers as int, JSON as float64). Anything else, including a CWL
// expression string, is an error.
func positiveIntValue(v any) (int, error) {
	var n int64
	switch x := v.(type) {
	case int:
		n = int64(x)
	case int64:
		n = x
	case uint64:
		if x > math.MaxInt32 {
			return 0, fmt.Errorf("%v is too large", x)
		}
		n = int64(x)
	case float64:
		if x != math.Trunc(x) || x > math.MaxInt32 || x < math.MinInt32 {
			return 0, fmt.Errorf("%v is not an integer", x)
		}
		n = int64(x)
	case string:
		return 0, fmt.Errorf("%q is not an integer (CWL expressions are not supported here)", x)
	default:
		return 0, fmt.Errorf("%v (%T) is not an integer", v, v)
	}
	if n < 1 || n > math.MaxInt32 {
		return 0, fmt.Errorf("%d is out of range (must be >= 1)", n)
	}
	return int(n), nil
}

// cudaDeviceCount returns the GPU count a CUDARequirement (cwltool
// extension, any spelling cwltoolClassKeys accepts) asks for:
// cudaDeviceCountMin, 1 when absent; 0 when there is no CUDARequirement. A
// declaration under requirements wins over one under hints; every
// declaration found is validated. cudaDeviceCountMax, cudaVersionMin and
// cudaComputeCapability are accepted and ignored.
func cudaDeviceCount(hints, requirements map[string]any, namespaces map[string]string) (int, error) {
	keys := cwltoolClassKeys(namespaces, "CUDARequirement")
	count := 0
	for _, m := range []map[string]any{requirements, hints} {
		for _, key := range keys {
			raw, ok := m[key]
			if !ok {
				continue
			}
			n := 1
			switch body := raw.(type) {
			case nil:
			case map[string]any:
				if v, ok := body["cudaDeviceCountMin"]; ok {
					var err error
					if n, err = positiveIntValue(v); err != nil {
						return 0, fmt.Errorf("%w: %s.cudaDeviceCountMin must be an integer >= 1: %w", ErrInvalidExecutionHint, key, err)
					}
				}
			default:
				return 0, fmt.Errorf("%w: %s must be a mapping, got %T", ErrInvalidExecutionHint, key, raw)
			}
			if count == 0 {
				count = n
			}
		}
	}
	return count, nil
}

// cudaRequirementsOnly returns the CUDARequirement entries of a
// requirements map (nil when there are none). A workflow step's
// requirements are read for the GPU count only.
func cudaRequirementsOnly(requirements map[string]any, namespaces map[string]string) map[string]any {
	var out map[string]any
	for _, key := range cwltoolClassKeys(namespaces, "CUDARequirement") {
		if v, ok := requirements[key]; ok {
			if out == nil {
				out = map[string]any{}
			}
			out[key] = v
		}
	}
	return out
}

// ExtractSecretInputs is the exported form of extractSecretInputs, for
// callers outside this package that already hold a parsed
// hints/requirements map and don't go through model.Workflow.SecretInputs
// (e.g. internal/cwlrunner, which validates top-level job inputs against a
// pkg/cwl.Workflow rather than a persisted model.Workflow) (#273 review #7).
func ExtractSecretInputs(hints, requirements map[string]any, namespaces map[string]string) []string {
	return extractSecretInputs(hints, requirements, namespaces)
}

// extractSecretInputs looks for a top-level cwltool:Secrets hint or
// requirement (checked in that order) and returns the input IDs it names,
// normalizing packed-format IDs ("#main/x" -> "x"). Returns nil when no
// cwltool:Secrets declaration is present.
func extractSecretInputs(hints, requirements map[string]any, namespaces map[string]string) []string {
	keys := cwltoolSecretsKeys(namespaces)
	for _, m := range []map[string]any{hints, requirements} {
		if m == nil {
			continue
		}
		for _, key := range keys {
			sm, ok := m[key].(map[string]any)
			if !ok {
				continue
			}
			raw := stringSlice(sm, "secrets")
			if len(raw) == 0 {
				return nil
			}
			ids := make([]string, len(raw))
			for i, id := range raw {
				ids[i] = normalizePackedID(id)
			}
			return ids
		}
	}
	return nil
}

// ErrExecutionUnderRequirements is wrapped by the registration error for a
// gowe:Execution declared under requirements; handlers map it to HTTP 400.
var ErrExecutionUnderRequirements = errors.New("gowe:Execution under requirements")

// IsExecutionClass reports whether a hint/requirement key is the gowe:Execution
// extension in any accepted spelling (prefixed, legacy goweHint, or full URI).
// It is the single predicate shared by the parser, toolhash and the server, so
// every reader of the extension agrees on what counts as one.
func IsExecutionClass(class string) bool {
	return class == "gowe:Execution" || class == "goweHint" || strings.HasSuffix(class, "#Execution")
}

// executionHintMap returns the gowe:Execution body from a hints map in any
// accepted spelling. The canonical spelling wins, then the legacy one, then
// full-URI spellings in sorted key order (deterministic).
func executionHintMap(hints map[string]any) (map[string]any, bool) {
	for _, k := range []string{"gowe:Execution", "goweHint"} {
		if m, ok := hints[k].(map[string]any); ok {
			return m, true
		}
	}
	var keys []string
	for k := range hints {
		if IsExecutionClass(k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		if m, ok := hints[k].(map[string]any); ok {
			return m, true
		}
	}
	return nil, false
}

// rejectExecutionUnderRequirements fails registration when gowe:Execution is
// declared under "requirements". The extension is a routing/policy hint and is
// read from "hints" only; accepting it under requirements would give a second
// spelling for the token request that the blessing review does not cover.
func rejectExecutionUnderRequirements(where string, requirements map[string]any) error {
	for class := range requirements {
		if IsExecutionClass(class) {
			return fmt.Errorf("%s: %s is declared under requirements; gowe:Execution is only honoured under hints (move it to hints): %w", where, class, ErrExecutionUnderRequirements)
		}
	}
	return nil
}

// mergeStepHints combines a tool document's gowe hints with the workflow
// step's, field by field, replacing the old "step hints replace tool hints
// wholesale" behaviour (F3):
//
//   - InjectBVBRCToken comes ONLY from the tool document. A step can never
//     request the user's token.
//   - DockerImage: the tool wins when both set one (the blessing covers the
//     tool's image; a step must not swap it).
//   - ExecutorType, WorkerGroup, Labels, BVBRCAppID, RequiresGPU,
//     RequiredDatasets and the #260 secret opt-ins: the step wins when it
//     sets them, otherwise the tool's value stands.
//   - GPUs: the larger count (a step's plain gpu: true must not lower a
//     tool's gpu_count).
//   - GPUMemoryMB (gowe:Execution.gpu_memory): the step's value wins when
//     it sets one, even a lower one (unlike GPUs). GPUPlacement
//     (gpu_placement) the same way.
//   - Service (gowe:Service): like the routing fields, the step's spec,
//     as a whole, wins when it sets one; otherwise the tool's stands.
//
// Either argument may be nil; nil is returned when both are.
func mergeStepHints(tool, step *model.StepHints) *model.StepHints {
	if tool == nil && step == nil {
		return nil
	}
	var out model.StepHints
	if tool != nil {
		out = *tool
	}
	if step == nil {
		return &out
	}
	if step.BVBRCAppID != "" {
		out.BVBRCAppID = step.BVBRCAppID
	}
	if step.ExecutorType != "" {
		out.ExecutorType = step.ExecutorType
	}
	if out.DockerImage == "" {
		out.DockerImage = step.DockerImage
	}
	if step.WorkerGroup != "" {
		out.WorkerGroup = step.WorkerGroup
	}
	if step.Labels != "" {
		out.Labels = step.Labels
	}
	if step.RequiresGPU {
		out.RequiresGPU = true
	}
	if step.GPUs > out.GPUs {
		out.GPUs = step.GPUs
	}
	if step.GPUMemoryMB > 0 {
		out.GPUMemoryMB = step.GPUMemoryMB
	}
	if step.GPUPlacement != "" {
		out.GPUPlacement = step.GPUPlacement
	}
	if out.GPUs > 0 {
		out.RequiresGPU = true
	}
	if len(step.RequiredDatasets) > 0 {
		out.RequiredDatasets = step.RequiredDatasets
	}
	if len(step.SecretEnv) > 0 {
		out.SecretEnv = step.SecretEnv
	}
	if step.InjectSecrets {
		out.InjectSecrets = true
	}
	if step.Service != nil {
		out.Service = step.Service
	}
	// out.InjectBVBRCToken stays the tool's: never copied from step.
	return &out
}

// extractStepHints is extractStepHintsNS for a document without $namespaces.
func extractStepHints(hints map[string]any, requirements map[string]any) (*model.StepHints, error) {
	return extractStepHintsNS(hints, requirements, nil)
}

// extractStepHintsNS extracts GoWe-specific hints, CWL DockerRequirement and
// the GPU count from hints and requirements maps. DockerRequirement may
// appear in either hints or requirements; both are checked. The GPU count is
// the larger of gowe:Execution's (gpu: true = 1, gpu_count: n wins over gpu)
// and CUDARequirement's (see cudaDeviceCount; namespaces are the document's
// $namespaces, for its prefix spellings).
func extractStepHintsNS(hints, requirements map[string]any, namespaces map[string]string) (*model.StepHints, error) {
	if hints == nil && requirements == nil {
		return nil, nil
	}

	var h model.StepHints

	// GoWe-specific execution hints.
	// Accept both "gowe:Execution" (canonical) and legacy "goweHint".
	goweMap, ok := executionHintMap(hints)
	if ok {
		h.BVBRCAppID = stringField(goweMap, "bvbrc_app_id")
		if et := stringField(goweMap, "executor"); et != "" {
			h.ExecutorType = model.ExecutorType(et)
		}
		h.DockerImage = stringField(goweMap, "docker_image")
		h.WorkerGroup = stringField(goweMap, "worker_group")
		if gpu, ok := goweMap["gpu"].(bool); ok && gpu {
			h.GPUs = 1
		}
		if raw, ok := goweMap["gpu_count"]; ok {
			n, err := positiveIntValue(raw)
			if err != nil {
				return nil, fmt.Errorf("%w: gowe:Execution.gpu_count must be an integer >= 1: %w", ErrInvalidExecutionHint, err)
			}
			h.GPUs = n
		}
		if raw, ok := goweMap[gpuMemoryKey]; ok {
			mb, err := model.ParseGPUMemory(raw)
			if err != nil {
				return nil, fmt.Errorf("%w: gowe:Execution.%w", ErrInvalidExecutionHint, err)
			}
			h.GPUMemoryMB = mb
			if h.GPUs == 0 {
				h.GPUs = 1
			}
		}
		if raw, ok := goweMap[gpuPlacementKey]; ok {
			v, _ := raw.(string)
			if v != model.GPUPlacementPack && v != model.GPUPlacementSpread {
				return nil, fmt.Errorf("%w: gowe:Execution.gpu_placement %#v is not valid; use %q or %q", ErrInvalidExecutionHint, raw, model.GPUPlacementPack, model.GPUPlacementSpread)
			}
			h.GPUPlacement = v
		}
		if inject, ok := goweMap["inject_bvbrc_token"].(bool); ok && inject {
			h.InjectBVBRCToken = true
		}
		// secret_env must be a list of secret names (e.g. [HF_TOKEN]). The
		// mapping shape (secret_env: {ENV_NAME: secret-name}) proposed early
		// in #260's discussion was never implemented as env-name aliasing —
		// silently accepting it here would drop the hint with no signal to
		// the author, so reject it explicitly instead.
		if raw, ok := goweMap["secret_env"]; ok {
			if _, isMap := raw.(map[string]any); isMap {
				return nil, fmt.Errorf("%w: gowe:Execution.secret_env must be a list of secret names, not a mapping", ErrInvalidExecutionHint)
			}
		}
		h.SecretEnv = stringSlice(goweMap, "secret_env")
		if inject, ok := goweMap["inject_secrets"].(bool); ok && inject {
			h.InjectSecrets = true
		}
	}
	labels, _, err := executionLabels(hints)
	if err != nil {
		return nil, err
	}
	h.Labels = labels

	image, err := checkContainerImages(hints, requirements)
	if err != nil {
		return nil, err
	}
	// The token is injected only into a tool whose image digest the
	// blessing pins (a .sif); a Shock image has no such support yet.
	if image != nil && h.InjectBVBRCToken {
		return nil, imageErr("gowe:Execution.inject_bvbrc_token is not supported for a tool whose image is a Shock node (%s)", imageHintClass)
	}

	// CWL standard DockerRequirement — check hints first, then requirements.
	for _, m := range []map[string]any{hints, requirements} {
		if dr, ok := m["DockerRequirement"].(map[string]any); ok {
			pull := stringField(dr, "dockerPull")
			if pull != "" && h.DockerImage == "" {
				h.DockerImage = pull
			}
			if h.ExecutorType == "" && pull != "" {
				h.ExecutorType = model.ExecutorTypeContainer
			}
			break // Found DockerRequirement, no need to check further
		}
	}

	// Parse gowe:ResourceData from hints and requirements.
	for _, m := range []map[string]any{hints, requirements} {
		if m == nil {
			continue
		}
		if rd, ok := m["gowe:ResourceData"].(map[string]any); ok {
			if datasets, ok := rd["datasets"].([]any); ok {
				for _, d := range datasets {
					dm, _ := d.(map[string]any)
					if dm == nil {
						continue
					}
					id := strings.TrimSpace(stringField(dm, "id"))
					if id == "" {
						continue // Skip datasets without a valid ID.
					}
					mode := strings.ToLower(strings.TrimSpace(stringField(dm, "mode")))
					if mode == model.DatasetModeFetch {
						continue // a fetch dataset (FetchDatasetsFromDocument), never a cache dataset
					}
					if mode != "prestage" {
						mode = "cache" // Default unknown/empty modes to "cache".
					}
					h.RequiredDatasets = append(h.RequiredDatasets, model.DatasetRequirement{
						ID:     id,
						Path:   stringField(dm, "path"),
						Size:   stringField(dm, "size"),
						Mode:   mode,
						Source: stringField(dm, "source"),
					})
				}
			}
			break
		}
	}

	// GPU count: the larger of the gowe hint and CUDARequirement.
	cuda, err := cudaDeviceCount(hints, requirements, namespaces)
	if err != nil {
		return nil, err
	}
	if cuda > h.GPUs {
		h.GPUs = cuda
	}
	h.RequiresGPU = h.GPUs > 0

	// gowe:Service, from hints or requirements.
	if h.Service, err = parseServiceHint(hints, requirements); err != nil {
		return nil, err
	}

	if h.BVBRCAppID == "" && h.ExecutorType == "" && h.DockerImage == "" && h.WorkerGroup == "" && h.Labels == "" &&
		len(h.RequiredDatasets) == 0 && len(h.SecretEnv) == 0 && !h.InjectSecrets && !h.InjectBVBRCToken &&
		!h.RequiresGPU && h.GPUs == 0 && h.GPUMemoryMB == 0 && h.GPUPlacement == "" && h.Service == nil {
		return nil, nil
	}
	return &h, nil
}

// ErrInvalidContainerImage is wrapped by the registration error of an image
// reference (DockerRequirement dockerPull / dockerImageId,
// gowe:Execution.docker_image) that runtimearg.Image refuses, and of a Shock
// image or gowe:Image that ImageSpecFromDocument refuses.
var ErrInvalidContainerImage = errors.New("invalid container image")

// checkContainerImages checks every image reference of hints and
// requirements (the worker checks again before launch) and returns the
// tool's Shock image, if any. A dockerPull starting with "shock://" is a
// Shock image and is checked by ImageSpecFromDocument (strict reference,
// gowe:Image), never by runtimearg.Image, which refuses every "://"; every
// other reference goes through runtimearg.Image.
func checkContainerImages(hints, requirements map[string]any) (*model.ImageSpec, error) {
	image, err := ImageSpecFromDocument(hints, requirements)
	if err != nil {
		return nil, err
	}
	if goweMap, ok := executionHintMap(hints); ok {
		if ref, ok := goweMap["docker_image"].(string); ok && ref != "" {
			if err := runtimearg.Image(ref); err != nil {
				return nil, fmt.Errorf("%w: gowe:Execution.docker_image: %w", ErrInvalidContainerImage, err)
			}
		}
	}
	for _, m := range []map[string]any{hints, requirements} {
		dr, ok := m["DockerRequirement"].(map[string]any)
		if !ok {
			continue
		}
		for _, key := range []string{"dockerPull", "dockerImageId"} {
			if ref, ok := dr[key].(string); ok && ref != "" {
				if key == "dockerPull" && image != nil && staging.IsShockImageRef(ref) {
					continue // checked by ImageSpecFromDocument
				}
				if err := runtimearg.Image(ref); err != nil {
					return nil, fmt.Errorf("%w: DockerRequirement.%s: %w", ErrInvalidContainerImage, key, err)
				}
			}
		}
	}
	return image, nil
}

// gpuMemoryKey is the gowe:Execution key that declares a service's GPU
// memory per GPU.
const gpuMemoryKey = "gpu_memory"

// gpuPlacementKey is the gowe:Execution key that chooses how a service's GPU
// shares are placed (pack or spread); valid only with gpu_memory.
const gpuPlacementKey = "gpu_placement"

// ErrInvalidExecutionHint is wrapped by the registration errors of a wrongly
// valued or misplaced gowe:Execution key (gpu_count, gpu_memory,
// gpu_placement): the
// author's mistake, answered with 400.
var ErrInvalidExecutionHint = errors.New("invalid gowe:Execution hint")

// gpuMemoryKeyIn returns the first of gowe:Execution.gpu_memory and
// gpu_placement that a hints or requirements map declares, "" for neither
// (requirements too, as hasServiceHint: a misplaced declaration must not
// escape the placement rule).
func gpuMemoryKeyIn(hints, requirements map[string]any) string {
	for _, key := range []string{gpuMemoryKey, gpuPlacementKey} {
		for _, m := range []map[string]any{hints, requirements} {
			if body, ok := executionHintMap(m); ok {
				if _, ok := body[key]; ok {
					return key
				}
			}
		}
	}
	return ""
}

func gpuMemoryPlacementErr(key, format string, args ...any) error {
	return fmt.Errorf("%w: gowe:Execution.%s %s", ErrInvalidExecutionHint, key, fmt.Sprintf(format, args...))
}

// checkGPUMemoryPlacement refuses gowe:Execution.gpu_memory (and
// gpu_placement, named in the error) declared
// anywhere but on a CommandLineTool run by a step of the top-level
// workflow, or on such a step: on the workflow itself, on an ExpressionTool,
// on a tool no top-level step runs, and anywhere inside a sub-workflow.
// (That it needs a gowe:Service is checked after the hints are merged.)
func checkGPUMemoryPlacement(graph *cwl.GraphDocument) error {
	if graph == nil || graph.Workflow == nil {
		return nil
	}
	if key := gpuMemoryKeyIn(graph.Workflow.Hints, graph.Workflow.Requirements); key != "" {
		return gpuMemoryPlacementErr(key, "is declared on the workflow; declare it on the CommandLineTool or its step")
	}
	topLevel := make(map[string]bool, len(graph.Workflow.Steps))
	for _, st := range graph.Workflow.Steps {
		topLevel[strings.TrimPrefix(st.Run, "#")] = true
	}
	for id, t := range graph.Tools {
		if t == nil || topLevel[id] {
			continue
		}
		if key := gpuMemoryKeyIn(t.Hints, t.Requirements); key != "" {
			return gpuMemoryPlacementErr(key, "is declared on tool %s, which no step of the top-level workflow runs", id)
		}
	}
	for id, et := range graph.ExpressionTools {
		if et == nil {
			continue
		}
		if key := gpuMemoryKeyIn(et.Hints, et.Requirements); key != "" {
			return gpuMemoryPlacementErr(key, "is declared on ExpressionTool %s; it is only valid on a gowe:Service CommandLineTool", id)
		}
	}
	return checkSubWorkflowGPUMemory(graph.SubWorkflows)
}

// checkSubWorkflowGPUMemory refuses gowe:Execution.gpu_memory (and
// gpu_placement) anywhere inside a sub-workflow, at any depth (as
// checkSubWorkflowServices).
func checkSubWorkflowGPUMemory(subs map[string]*cwl.GraphDocument) error {
	for id, sub := range subs {
		if sub == nil {
			continue
		}
		if sub.Workflow != nil {
			if key := gpuMemoryKeyIn(sub.Workflow.Hints, sub.Workflow.Requirements); key != "" {
				return gpuMemoryPlacementErr(key, "is declared on sub-workflow %s; a service cannot run inside a sub-workflow", id)
			}
			for stepID, st := range sub.Workflow.Steps {
				if key := gpuMemoryKeyIn(st.Hints, st.Requirements); key != "" {
					return gpuMemoryPlacementErr(key, "is declared on step %s of sub-workflow %s; a service cannot run inside a sub-workflow", stepID, id)
				}
			}
		}
		for toolID, t := range sub.Tools {
			if t == nil {
				continue
			}
			if key := gpuMemoryKeyIn(t.Hints, t.Requirements); key != "" {
				return gpuMemoryPlacementErr(key, "is declared on tool %s of sub-workflow %s; a service cannot run inside a sub-workflow", toolID, id)
			}
		}
		for toolID, et := range sub.ExpressionTools {
			if et == nil {
				continue
			}
			if key := gpuMemoryKeyIn(et.Hints, et.Requirements); key != "" {
				return gpuMemoryPlacementErr(key, "is declared on ExpressionTool %s of sub-workflow %s", toolID, id)
			}
		}
		if err := checkSubWorkflowGPUMemory(sub.SubWorkflows); err != nil {
			return err
		}
	}
	return nil
}

// serviceHintClass is the hints/requirements key of the gowe:Service
// extension (experimental).
const serviceHintClass = "gowe:Service"

// ErrInvalidServiceHint is wrapped by every gowe:Service registration error
// (a malformed or misplaced hint); its text is the "gowe:Service" prefix of
// the message. Handlers map it to HTTP 400.
var ErrInvalidServiceHint = errors.New(serviceHintClass)

// serviceErr returns a gowe:Service error: "gowe:Service: <format>".
func serviceErr(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidServiceHint, fmt.Sprintf(format, args...))
}

// hasServiceHint reports whether a hints or requirements map declares
// gowe:Service.
func hasServiceHint(hints, requirements map[string]any) bool {
	_, inHints := hints[serviceHintClass]
	_, inReqs := requirements[serviceHintClass]
	return inHints || inReqs
}

// parseServiceHint parses gowe:Service from hints or requirements (nil when
// neither declares it; declaring it in both is an error). Unknown keys and
// wrongly typed values are errors, so a typo never drops a setting silently.
// Defaults are applied, then the spec is validated.
func parseServiceHint(hints, requirements map[string]any) (*model.ServiceSpec, error) {
	raw, inHints := hints[serviceHintClass]
	if reqRaw, inReqs := requirements[serviceHintClass]; inReqs {
		if inHints {
			return nil, serviceErr("declared under both hints and requirements; declare it once")
		}
		raw = reqRaw
	} else if !inHints {
		return nil, nil
	}

	body, ok := raw.(map[string]any)
	if raw != nil && !ok {
		return nil, serviceErr("must be a mapping, got %T", raw)
	}
	var spec model.ServiceSpec
	for _, key := range slices.Sorted(maps.Keys(body)) { // sorted: the first bad key is reported, always the same
		v := body[key]
		var err error
		switch key {
		case "class": // list-form hints: {class: gowe:Service, ...}
		case "port_input":
			spec.PortInput, err = serviceNonEmptyString(key, v)
		case "scheme":
			spec.Scheme, err = serviceNonEmptyString(key, v)
		case "stop_grace":
			spec.StopGraceSeconds, err = serviceInt(key, v)
		case "weights_checksum":
			spec.WeightsChecksum, err = serviceString(key, v)
		case "gpu_memory_fraction_input":
			spec.GPUMemoryFractionInput, err = serviceNonEmptyString(key, v)
		case "health":
			err = parseServiceHealth(v, &spec.Health)
		default:
			err = serviceErr("unknown key %q", key)
		}
		if err != nil {
			return nil, err
		}
	}
	spec.ApplyDefaults()
	if err := spec.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidServiceHint, err)
	}
	return &spec, nil
}

// parseServiceHealth parses the health mapping of gowe:Service into h.
func parseServiceHealth(v any, h *model.ServiceHealth) error {
	if v == nil {
		return nil
	}
	body, ok := v.(map[string]any)
	if !ok {
		return serviceErr("health must be a mapping, got %T", v)
	}
	for _, key := range slices.Sorted(maps.Keys(body)) {
		val := body[key]
		field := "health." + key
		var err error
		switch key {
		case "path":
			h.Path, err = serviceNonEmptyString(field, val)
		case "ready_path":
			h.ReadyPath, err = serviceNonEmptyString(field, val)
		case "ready_contains":
			h.ReadyContains, err = serviceString(field, val)
		case "start_timeout":
			h.StartTimeoutSeconds, err = serviceInt(field, val)
		case "interval":
			h.IntervalSeconds, err = serviceInt(field, val)
		case "failure_threshold":
			h.FailureThreshold, err = serviceInt(field, val)
		default:
			err = serviceErr("unknown key %q", field)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// serviceString returns v as a string, an error naming field otherwise.
func serviceString(field string, v any) (string, error) {
	s, ok := v.(string)
	if !ok {
		return "", serviceErr("%s must be a string, got %T", field, v)
	}
	return s, nil
}

// serviceNonEmptyString is serviceString, but the empty string is an error:
// a key that is present must have a value (omit it for the default).
func serviceNonEmptyString(field string, v any) (string, error) {
	s, err := serviceString(field, v)
	if err == nil && s == "" {
		return "", serviceErr("%s must not be empty (a key that is given needs a value)", field)
	}
	return s, err
}

// serviceInt returns v as an integer >= 1 (the forms positiveIntValue
// accepts), an error naming field otherwise.
func serviceInt(field string, v any) (int, error) {
	n, err := positiveIntValue(v)
	if err != nil {
		return 0, serviceErr("%s must be an integer >= 1: %v", field, err)
	}
	return n, nil
}

// checkServicePlacement refuses a gowe:Service declared anywhere but on a
// CommandLineTool run by a step of the top-level workflow, or on such a
// step: on the workflow itself, on an ExpressionTool, on a tool no top-level
// step runs, and anywhere inside a sub-workflow (the registration rule only
// sees the top-level steps, so a nested service would escape it). A
// near-miss spelling of the key is refused first (checkServiceSpellings).
func checkServicePlacement(graph *cwl.GraphDocument) error {
	if graph == nil || graph.Workflow == nil {
		return nil
	}
	if err := checkServiceSpellings(graph, graph.Namespaces); err != nil {
		return err
	}
	if hasServiceHint(graph.Workflow.Hints, graph.Workflow.Requirements) {
		return serviceErr("declared on the workflow; declare it on the CommandLineTool or its step")
	}
	// The tools-map keys a top-level step resolves to, by exactly the lookup
	// ToModel uses for step.Run (graph.Tools[strings.TrimPrefix(run, "#")]):
	// a tool reached by any other spelling is not attached to a top-level
	// step, so the registration rule would never see its hint.
	topLevel := make(map[string]bool, len(graph.Workflow.Steps))
	for _, st := range graph.Workflow.Steps {
		topLevel[strings.TrimPrefix(st.Run, "#")] = true
	}
	for id, t := range graph.Tools {
		if t != nil && hasServiceHint(t.Hints, t.Requirements) && !topLevel[id] {
			return serviceErr("tool %s is not run by a step of the top-level workflow (a service cannot run inside a sub-workflow)", id)
		}
	}
	for id, et := range graph.ExpressionTools {
		if et != nil && hasServiceHint(et.Hints, et.Requirements) {
			return serviceErr("declared on ExpressionTool %s; a service must be a CommandLineTool", id)
		}
	}
	return checkSubWorkflowServices(graph.SubWorkflows)
}

// checkSubWorkflowServices refuses a gowe:Service anywhere inside a
// sub-workflow, at any depth: on the sub-workflow itself, on one of its
// steps, or on any tool (CommandLineTool or ExpressionTool) it holds. Step
// references are not followed: whatever a sub-workflow holds may run inside
// it. (A top-level tool run by a nested step is refused by
// checkServicePlacement unless a top-level step runs it too.)
func checkSubWorkflowServices(subs map[string]*cwl.GraphDocument) error {
	for id, sub := range subs {
		if sub == nil {
			continue
		}
		if sub.Workflow != nil {
			if hasServiceHint(sub.Workflow.Hints, sub.Workflow.Requirements) {
				return serviceErr("declared on sub-workflow %s; a service cannot run inside a sub-workflow", id)
			}
			for stepID, st := range sub.Workflow.Steps {
				if hasServiceHint(st.Hints, st.Requirements) {
					return serviceErr("step %s of sub-workflow %s runs a service; a service cannot run inside a sub-workflow", stepID, id)
				}
			}
		}
		for toolID, t := range sub.Tools {
			if t != nil && hasServiceHint(t.Hints, t.Requirements) {
				return serviceErr("tool %s of sub-workflow %s declares a service; a service cannot run inside a sub-workflow", toolID, id)
			}
		}
		for toolID, et := range sub.ExpressionTools {
			if et != nil && hasServiceHint(et.Hints, et.Requirements) {
				return serviceErr("ExpressionTool %s of sub-workflow %s declares a service; a service cannot run inside a sub-workflow", toolID, id)
			}
		}
		if err := checkSubWorkflowServices(sub.SubWorkflows); err != nil {
			return err
		}
	}
	return nil
}

// goweNamespaceURI is the URI the "gowe" prefix conventionally stands for in
// $namespaces.
const goweNamespaceURI = "https://github.com/wilke/GoWe#"

// serviceKeyNearMiss returns the first key (sorted) of m that is not
// serviceHintClass but looks meant as it: equal to it ignoring case, ending
// in "#Service" (a full-URI spelling), or "<prefix>:Service" where the
// document's $namespaces maps prefix to goweNamespaceURI (the way
// cwltoolClassKeys finds CUDARequirement prefixes). "" when there is none.
// Only the literal key is honoured, so such a key would silently drop the
// hint.
func serviceKeyNearMiss(m map[string]any, namespaces map[string]string) string {
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if k == serviceHintClass {
			continue
		}
		if strings.EqualFold(k, serviceHintClass) || strings.HasSuffix(k, "#Service") {
			return k
		}
		if prefix, ok := strings.CutSuffix(k, ":Service"); ok && namespaces[prefix] == goweNamespaceURI {
			return k
		}
	}
	return ""
}

// checkServiceSpelling refuses a near-miss spelling of gowe:Service
// (serviceKeyNearMiss) in any of ms, the hints and requirements of where.
func checkServiceSpelling(where string, namespaces map[string]string, ms ...map[string]any) error {
	for _, m := range ms {
		if k := serviceKeyNearMiss(m, namespaces); k != "" {
			return serviceErr("%s: key %q is not recognized; write it exactly %q", where, k, serviceHintClass)
		}
	}
	return nil
}

// checkServiceSpellings applies checkServiceSpelling to the workflow of
// graph, its steps, its tools and expression tools, and recursively to every
// sub-workflow. namespaces are the top-level document's $namespaces (a
// sub-workflow graph carries none of its own).
func checkServiceSpellings(graph *cwl.GraphDocument, namespaces map[string]string) error {
	if graph == nil {
		return nil
	}
	if wf := graph.Workflow; wf != nil {
		if err := checkServiceSpelling("workflow "+wf.ID, namespaces, wf.Hints, wf.Requirements); err != nil {
			return err
		}
		for _, id := range slices.Sorted(maps.Keys(wf.Steps)) {
			st := wf.Steps[id]
			if err := checkServiceSpelling("step "+id, namespaces, st.Hints, st.Requirements); err != nil {
				return err
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(graph.Tools)) {
		if t := graph.Tools[id]; t != nil {
			if err := checkServiceSpelling("tool "+id, namespaces, t.Hints, t.Requirements); err != nil {
				return err
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(graph.ExpressionTools)) {
		if et := graph.ExpressionTools[id]; et != nil {
			if err := checkServiceSpelling("ExpressionTool "+id, namespaces, et.Hints, et.Requirements); err != nil {
				return err
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(graph.SubWorkflows)) {
		if err := checkServiceSpellings(graph.SubWorkflows[id], namespaces); err != nil {
			return err
		}
	}
	return nil
}

// parseNamespaces extracts $namespaces map from a CWL document.
// Returns a map of prefix -> URI for namespace resolution.
func parseNamespaces(raw map[string]any) map[string]string {
	ns, ok := raw["$namespaces"].(map[string]any)
	if !ok {
		return nil
	}

	result := make(map[string]string)
	for prefix, uri := range ns {
		if uriStr, ok := uri.(string); ok {
			result[prefix] = uriStr
		}
	}
	return result
}

// findFileDirective returns the first $import, $include or $mixin key found
// anywhere in v, or "".
func findFileDirective(v any) string {
	switch val := v.(type) {
	case map[string]any:
		for _, key := range []string{"$import", "$include", "$mixin"} {
			if _, ok := val[key]; ok {
				return key
			}
		}
		for _, item := range val {
			if key := findFileDirective(item); key != "" {
				return key
			}
		}
	case []any:
		for _, item := range val {
			if key := findFileDirective(item); key != "" {
				return key
			}
		}
	}
	return ""
}

// maxImportDepth bounds how deeply $import directives may nest.
const maxImportDepth = 64

// resolveImports recursively resolves $import directives in a CWL document.
// It loads referenced files and replaces the $import directive with the file contents.
// A file imported again while it is being resolved (a cycle) and nesting
// deeper than maxImportDepth are errors.
func resolveImports(v any, baseDir string) (any, error) {
	return resolveImportsFrom(v, baseDir, nil)
}

// resolveImportsFrom resolves v relative to baseDir; chain holds the files
// on the current import path.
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
			if abs, err := filepath.Abs(fullPath); err == nil {
				fullPath = abs
			}
			for _, p := range chain {
				if p == fullPath {
					return nil, fmt.Errorf("import %q: import cycle: %s", importPath, strings.Join(append(chain[:len(chain):len(chain)], fullPath), " -> "))
				}
			}
			if len(chain) >= maxImportDepth {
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
