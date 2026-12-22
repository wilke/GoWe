package model

import "time"

// Workflow is a parsed, validated CWL workflow definition stored in GoWe.
type Workflow struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Class       string            `json:"class"` // "CommandLineTool", "Workflow", or "ExpressionTool"
	CWLVersion  string            `json:"cwl_version"`
	ContentHash string            `json:"content_hash,omitempty"` // SHA-256 of RawCWL for deduplication
	Labels      map[string]string `json:"labels,omitempty"`
	CreatedBy   string            `json:"created_by,omitempty"`
	RawCWL      string            `json:"-"` // Original CWL document (not exposed in API list views)
	Inputs      []WorkflowInput   `json:"inputs"`
	Outputs     []WorkflowOutput  `json:"outputs"`
	Steps       []Step            `json:"steps"`
	CreatedAt   time.Time         `json:"created_at"`
	UpdatedAt   time.Time         `json:"updated_at"`

	// SecretInputs lists the workflow input IDs declared secret via a
	// top-level cwltool:Secrets hint/requirement (namespace prefix
	// "cwltool:", class "Secrets", field "secrets"). Their values are moved
	// into the submission's secrets store at submission time and stripped
	// from the persisted job; see pkg/model/secrets.go.
	SecretInputs []string `json:"secret_inputs,omitempty"`
}

// IsTool returns true if this workflow was originally a CommandLineTool or ExpressionTool.
func (w *Workflow) IsTool() bool {
	return w.Class == "CommandLineTool" || w.Class == "ExpressionTool"
}

// IsWorkflow returns true if this was originally a Workflow (or class is empty for backwards compatibility).
func (w *Workflow) IsWorkflow() bool {
	return w.Class == "Workflow" || w.Class == ""
}

// WorkflowInput describes a typed input parameter of a Workflow.
type WorkflowInput struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Required bool   `json:"required"`
	Default  any    `json:"default,omitempty"`
	Doc      string `json:"doc,omitempty"`
}

// WorkflowOutput describes a typed output of a Workflow.
type WorkflowOutput struct {
	ID            string   `json:"id"`
	Type          string   `json:"type"`
	OutputSource  string   `json:"output_source"`            // Single source (for backwards compatibility)
	OutputSources []string `json:"output_sources,omitempty"` // Multiple sources (for MultipleInputFeatureRequirement)
	PickValue     string   `json:"pick_value,omitempty"`     // "first_non_null", "the_only_non_null", or "all_non_null"
	LinkMerge     string   `json:"link_merge,omitempty"`     // "merge_nested" (default) or "merge_flattened"
}

// Step is a single node in a Workflow's DAG.
type Step struct {
	ID            string      `json:"id"`
	ToolRef       string      `json:"tool_ref"`
	ToolInline    *Tool       `json:"tool_inline,omitempty"`
	DependsOn     []string    `json:"depends_on"`
	In            []StepInput `json:"in"`
	Out           []string    `json:"out"`
	Scatter       []string    `json:"scatter,omitempty"`
	ScatterMethod string      `json:"scatter_method,omitempty"`
	When          string      `json:"when,omitempty"`
	Hints         *StepHints  `json:"hints,omitempty"`
}

// StepInput maps a step input to its source(s).
type StepInput struct {
	ID           string   `json:"id"`
	Sources      []string `json:"sources"`                 // Primary: array of sources
	Source       string   `json:"source,omitempty"`        // Deprecated: backwards compat (comma-joined)
	Default      any      `json:"default,omitempty"`       // Fallback value if sources resolve to nil
	ValueFrom    string   `json:"value_from,omitempty"`    // Expression to transform input
	LoadContents bool     `json:"load_contents,omitempty"` // Read file contents before valueFrom
	LinkMerge    string   `json:"link_merge,omitempty"`    // merge_nested (default) or merge_flattened
	PickValue    string   `json:"pick_value,omitempty"`    // "first_non_null", "the_only_non_null", or "all_non_null"
}

// StepHints holds GoWe-specific hints extracted from a CWL step.
type StepHints struct {
	BVBRCAppID   string       `json:"bvbrc_app_id,omitempty"`
	ExecutorType ExecutorType `json:"executor,omitempty"`
	DockerImage  string       `json:"docker_image,omitempty"`
	WorkerGroup  string       `json:"worker_group,omitempty"`
	// Labels are the worker labels the step's tasks require
	// (gowe:Execution.labels), in canonical form (CanonicalLabels); "" =
	// none. The step's list replaces the tool's as a whole.
	Labels           string               `json:"labels,omitempty"`
	RequiresGPU      bool                 `json:"requires_gpu,omitempty"`
	InjectBVBRCToken bool                 `json:"inject_bvbrc_token,omitempty"`
	RequiredDatasets []DatasetRequirement `json:"required_datasets,omitempty"`

	// GPUs is the number of GPUs the step's tool needs, from
	// gowe:Execution.gpu / gpu_count and CUDARequirement (the larger wins).
	// RequiresGPU is true whenever GPUs > 0.
	GPUs int `json:"gpus,omitempty"`

	// GPUMemoryMB is the GPU memory (MiB) the service declares for each of
	// its GPUs, from gowe:Execution.gpu_memory. Valid only with Service;
	// 0 = not stated (the whole device).
	GPUMemoryMB int64 `json:"gpu_memory_mb,omitempty"`

	// GPUPlacement is gowe:Execution.gpu_placement as written ("pack" or
	// "spread"; "" = not stated, which is pack). Valid only with GPUMemoryMB.
	GPUPlacement string `json:"gpu_placement,omitempty"`

	// SecretEnv names submission secrets (by name) this step's tool may see,
	// parsed from gowe:Execution.secret_env.
	SecretEnv []string `json:"secret_env,omitempty"`
	// InjectSecrets exposes every submission secret to this step's tool,
	// parsed from gowe:Execution.inject_secrets.
	InjectSecrets bool `json:"inject_secrets,omitempty"`

	// Service marks the step's tool as a long-running service, parsed from
	// the gowe:Service hint (experimental; see ValidateServiceWorkflow).
	Service *ServiceSpec `json:"service,omitempty"`
}

// Tool represents a CWL CommandLineTool or ExpressionTool.
type Tool struct {
	ID          string       `json:"id"`
	Class       string       `json:"class"` // "CommandLineTool" or "ExpressionTool"
	BaseCommand []string     `json:"base_command,omitempty"`
	Inputs      []ToolInput  `json:"inputs"`
	Outputs     []ToolOutput `json:"outputs"`
	Hints       *StepHints   `json:"hints,omitempty"`
}

// ToolInput describes an input parameter of a Tool.
type ToolInput struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Default any    `json:"default,omitempty"`
	Doc     string `json:"doc,omitempty"`
}

// ToolOutput describes an output of a Tool.
type ToolOutput struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Glob string `json:"glob,omitempty"`
}
