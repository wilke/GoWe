package model

import (
	"time"
)

// Task is a concrete, schedulable unit of work executed by a worker/executor.
// Each Task belongs to a StepInstance. Non-scatter steps produce 1 Task;
// scatter steps produce N Tasks (one per combination).
type Task struct {
	ID             string       `json:"id"`
	SubmissionID   string       `json:"submission_id"`
	StepID         string       `json:"step_id"`
	StepInstanceID string       `json:"step_instance_id,omitempty"`
	State          TaskState    `json:"state"`
	ExecutorType   ExecutorType `json:"executor_type"`
	ExternalID     string       `json:"external_id,omitempty"`
	BVBRCAppID     string       `json:"bvbrc_app_id,omitempty"`

	// ScatterIndex is the iteration index for scatter tasks (-1 for non-scatter).
	// Used to order outputs when merging scatter results.
	ScatterIndex int `json:"scatter_index"`

	// Tool contains the CWL CommandLineTool definition for worker execution.
	// Stored as raw JSON to avoid circular imports with pkg/cwl.
	// Workers parse this using the CWL parser.
	Tool map[string]any `json:"tool,omitempty"`

	// Job contains the resolved input values for this task execution.
	// This is separate from Inputs to distinguish resolved CWL inputs
	// from the legacy _base_command approach.
	Job map[string]any `json:"job,omitempty"`

	// RuntimeHints provides executor-specific runtime configuration.
	RuntimeHints *RuntimeHints `json:"runtime_hints,omitempty"`

	// Inputs contains legacy task inputs including reserved keys
	// (_base_command, _output_globs, _docker_image, _bvbrc_app_id).
	// Deprecated: Use Tool + Job for worker tasks.
	Inputs  map[string]any `json:"inputs,omitempty"`
	Outputs map[string]any `json:"outputs,omitempty"`

	// DependsOn is retained for backward compatibility with existing DB rows.
	// New code should use StepInstance-level dependency tracking instead.
	DependsOn []string `json:"depends_on,omitempty"`
	Priority  int      `json:"priority"`
	// SubmissionPriority is the queue priority of the task's top-level
	// submission (Submission.Priority), copied by the store at insert and by
	// a priority change. RootCreatedAt is that submission's creation time.
	// Both are read-only here: the store ignores them on every write.
	SubmissionPriority int       `json:"submission_priority,omitempty"`
	RootCreatedAt      time.Time `json:"-"`
	RetryCount         int       `json:"retry_count"`
	MaxRetries         int       `json:"max_retries"`
	Stdout             string    `json:"-"`
	Stderr             string    `json:"-"`
	ExitCode           *int      `json:"-"`
	CreatedAt          time.Time `json:"created_at"`
	// DispatchedAt is stamped once per dispatch attempt (submit to the
	// executor), regardless of executor type — unlike StartedAt, CheckoutTask
	// never touches this column, so it is never stale while a worker task is
	// QUEUED. A sub-workflow proxy task sets it equal to CreatedAt.
	DispatchedAt *time.Time `json:"dispatched_at,omitempty"`
	StartedAt    *time.Time `json:"started_at,omitempty"`
	CompletedAt  *time.Time `json:"completed_at,omitempty"`

	// StageInMs/StageOutMs are the worker-measured input/output staging
	// durations for this task's execution, reported alongside the terminal
	// result. Nil when the executor is not `worker`, when staging did not
	// occur, or when the reporting worker predates this field (version skew:
	// an old worker never sends it, so it persists as NULL).
	StageInMs  *int64 `json:"stage_in_ms,omitempty"`
	StageOutMs *int64 `json:"stage_out_ms,omitempty"`

	// ChargedCores/ChargedRamMB are the resources the server charged against
	// the worker and host when the task was checked out. Nil when not running
	// or checked out by an older server. Only checkout writes them and only
	// the requeue paths clear them (a task that leaves RUNNING by another path
	// keeps its last values, which are then no longer counted).
	ChargedCores *int   `json:"charged_cores,omitempty"`
	ChargedRamMB *int64 `json:"charged_ram_mb,omitempty"`
	// ChargedGPUs is the number of GPUs the server charged against the worker
	// at checkout (worker level only; 0 for a task that needs none). Same
	// lifecycle as ChargedCores. Nil means checked out by a server that does
	// not count GPUs: a worker then cannot rely on the server to keep its
	// concurrent tasks within its GPUs.
	ChargedGPUs *int `json:"charged_gpus,omitempty"`
	// GPUAssignment names the devices the server gave the task at checkout
	// (tasks.gpu_assignment): set only for a service checked out by a
	// gpu_share worker row; nil otherwise. Same lifecycle as ChargedGPUs.
	GPUAssignment []GPUAssignment `json:"gpu_assignment,omitempty"`

	// IsService is tasks.is_service, set by the store on read: the task was
	// created with RuntimeHints.Service (the store derives it at insert,
	// never changed afterwards). The server never requeues, retries or
	// re-runs such a task, and only a service-mode worker checks it out.
	IsService bool `json:"is_service,omitempty"`
	// ServiceLostAt is when the reaper found the worker of this RUNNING
	// service task silent (nil while the worker is seen); cleared when the
	// worker heartbeats again. A lost service stays RUNNING and keeps its
	// charges.
	ServiceLostAt *time.Time `json:"service_lost_at,omitempty"`
	// ServiceMissingAt is when a heartbeat of the live worker of this RUNNING
	// service task (one that carried running_tasks) first omitted it, past
	// the grace window; cleared when a heartbeat lists it again. A second
	// omission once it is older than the grace window marks the task FAILED.
	ServiceMissingAt *time.Time `json:"service_missing_at,omitempty"`
	// ServiceStopRequestedAt is when the submission of this RUNNING service
	// task was cancelled (set once). The task stays RUNNING, and keeps its
	// charges, until its worker reports it stopped.
	ServiceStopRequestedAt *time.Time `json:"service_stop_requested_at,omitempty"`
	// ServiceStatus is the last status the worker of this service task
	// reported in a heartbeat (tasks.service_status, nil before the first).
	// It is kept when the task ends. Its State is the shown one
	// (ApplyShownServiceState, applied by the store on read): stopped for a
	// task that is not RUNNING, lost or stopping for a RUNNING one whose
	// worker is silent or that has a stop request.
	ServiceStatus *ServiceStatus `json:"service_status,omitempty"`
}

// ServiceStopReleaseAfter is how long a stop request of a RUNNING service
// (ServiceStopRequestedAt) may stay unconfirmed before a server admin or a
// manager of its worker group may force-release it although its worker is
// online and not lost.
const ServiceStopReleaseAfter = 15 * time.Minute

// SecondaryFilesInput names a job input (and, for a record, one of its
// fields) with the secondaryFiles patterns of the workflow input it comes
// from, as written in the workflow (a pattern or required value may be an
// expression, evaluated as the server's resolver does).
type SecondaryFilesInput struct {
	Input    string                 `json:"input"`
	Field    string                 `json:"field,omitempty"`
	Patterns []SecondaryFilePattern `json:"patterns"`
}

// SecondaryFilePattern is one CWL SecondaryFileSchema.
type SecondaryFilePattern struct {
	Pattern  string `json:"pattern"`
	Required any    `json:"required"` // nil: required (CWL default); false is kept
}

// DatasetRequirement describes a reference dataset needed by a CWL tool.
// Parsed from the gowe:ResourceData CWL hint.
type DatasetRequirement struct {
	ID     string `json:"id"`
	Path   string `json:"path,omitempty"`
	Size   string `json:"size,omitempty"`
	Mode   string `json:"mode"`             // DatasetModePrestage, DatasetModeCache or DatasetModeFetch
	Source string `json:"source,omitempty"` // a fetch entry's shock://<host>/node/<uuid>; else kept as text

	// Set only for Mode DatasetModeFetch (a file fetched from Shock and
	// mounted read-only at Path), by parser.FetchDatasetsFromDocument.
	Host      string `json:"host,omitempty"`       // normalised Shock host (staging.NormalizeShockHost)
	NodeID    string `json:"node_id,omitempty"`    // Shock node id (a lower-case UUID)
	SHA256    string `json:"sha256,omitempty"`     // the file's SHA-256 (64 lower-case hex digits)
	SizeBytes int64  `json:"size_bytes,omitempty"` // the file's size in bytes
	Format    string `json:"format,omitempty"`     // ArtifactFormatSquashFS
	ImageSrc  string `json:"image_src,omitempty"`  // directory of the image mounted at Path ("/" by default, stored explicitly)
}

// gowe:ResourceData dataset modes. prestage: the data must be on the
// worker (required); cache: preferred; fetch: a file the worker fetches
// from Shock (DatasetRequirement's fetch fields).
const (
	DatasetModePrestage = "prestage"
	DatasetModeCache    = "cache"
	DatasetModeFetch    = "fetch"
)

// Artifact formats a worker may report it can fetch from Shock
// (Worker.ArtifactFormats): a container image (sif) and a SquashFS dataset
// image (squashfs).
const (
	ArtifactFormatSIF      = "sif"
	ArtifactFormatSquashFS = "squashfs"
)

// RuntimeHints provides executor-specific runtime configuration.
type RuntimeHints struct {
	// DockerImage is the container image to use for Docker/container execution.
	DockerImage string `json:"docker_image,omitempty"`

	// Cores is the minimum number of CPU cores requested.
	Cores int `json:"cores,omitempty"`

	// RamMB is the minimum RAM in megabytes requested.
	RamMB int64 `json:"ram_mb,omitempty"`

	// ExpressionLib contains JavaScript library code from InlineJavascriptRequirement.
	ExpressionLib []string `json:"expression_lib,omitempty"`

	// Namespaces contains namespace prefix mappings for format resolution.
	Namespaces map[string]string `json:"namespaces,omitempty"`

	// StagerOverrides allows per-task stager customization.
	StagerOverrides *StagerOverrides `json:"stager_overrides,omitempty"`

	// WorkerGroup specifies which worker group should execute this task.
	// If empty, any worker can execute the task.
	WorkerGroup string `json:"worker_group,omitempty"`

	// Labels are the worker labels the task requires (gowe:Execution.labels),
	// in canonical form (CanonicalLabels); "" = none. Only a worker that
	// accepts them (AcceptedSets) takes the task. Metadata; survives
	// ScrubSecrets.
	Labels string `json:"labels,omitempty"`

	// CWLDir is the directory containing the CWL file, used for resolving relative paths.
	CWLDir string `json:"cwl_dir,omitempty"`

	// LoadContentsInputs are the job inputs whose loadContents the server
	// did not apply (the file is not one it staged); the worker loads their
	// contents itself after stage-in. The tool document is left unchanged.
	LoadContentsInputs []string `json:"load_contents_inputs,omitempty"`

	// SecondaryFilesInputs are the job inputs whose workflow-level
	// secondaryFiles the server could not look up (the file is not one it
	// may read); the worker resolves them itself after stage-in.
	SecondaryFilesInputs []SecondaryFilesInput `json:"secondary_files_inputs,omitempty"`

	// RequiresGPU indicates the task needs a GPU-enabled worker. It is true
	// whenever GPUs > 0 (older servers and workers read only this field).
	RequiresGPU bool `json:"requires_gpu,omitempty"`

	// GPUs is the number of GPUs the task needs (gowe:Execution.gpu_count or
	// CUDARequirement.cudaDeviceCountMin). 0 means not stated: see GPUCount.
	GPUs int `json:"gpus,omitempty"`

	// GPUMemoryMB is the GPU memory (MiB) a service declares for each of its
	// GPUs (gowe:Execution.gpu_memory). Set only together with Service;
	// 0 = the whole device.
	GPUMemoryMB int64 `json:"gpu_memory_mb,omitempty"`

	// GPUPlacement is GPUPlacementSpread when the service prefers an empty
	// GPU for its shares (gowe:Execution.gpu_placement: spread); "" = pack.
	// Set only together with GPUMemoryMB.
	GPUPlacement string `json:"gpu_placement,omitempty"`

	// InjectBVBRCToken indicates the worker should inject the user's BV-BRC
	// token as BVBRC_TOKEN env var into the container execution.
	InjectBVBRCToken bool `json:"inject_bvbrc_token,omitempty"`

	// TokenEnvNames are the environment variable names the worker uses when
	// injecting the user's token (from the tool blessing). Metadata only; the
	// token itself lives in StagerOverrides.HTTPCredential. Survives ScrubSecrets.
	TokenEnvNames []string `json:"token_env_names,omitempty"`

	// ToolHash is the tool-blessing digest ("sha256:...") of the final
	// post-merge tool this task runs. Metadata; survives ScrubSecrets.
	ToolHash string `json:"tool_hash,omitempty"`

	// TokenBlessingID is the id of the tool blessing that authorised token
	// injection for this task. Metadata; survives ScrubSecrets.
	TokenBlessingID string `json:"token_blessing_id,omitempty"`

	// ImageSHA256s are the blessed image digests (one per host build); the
	// worker must verify its resolved image is a member before
	// injecting the token. Metadata; survives ScrubSecrets.
	ImageSHA256s []string `json:"image_sha256s,omitempty"`

	// RequiredDatasets lists reference datasets needed by this task.
	// Parsed from the gowe:ResourceData CWL hint.
	RequiredDatasets []DatasetRequirement `json:"required_datasets,omitempty"`

	// OutputDestination is the target URI for uploading task outputs
	// (e.g., "ws:///user@bvbrc/home/results/"). Propagated from Submission.
	OutputDestination string `json:"output_destination,omitempty"`

	// OutputExpiration is the expiration (Shock's form, e.g. "30D") of the
	// Shock nodes the worker creates for this task's outputs under a
	// shock:// OutputDestination. Set by the scheduler only on tasks whose
	// outputs are intermediate (no workflow output can point at them); empty
	// means final outputs, which never expire.
	OutputExpiration string `json:"output_expiration,omitempty"`

	// Debug marks this task as part of a debug submission: workers keep all
	// task working data (no cleanup) so it can be inspected afterwards.
	// Propagated from the submission's "debug" label.
	Debug bool `json:"debug,omitempty"`

	// Secrets are the subset of the submission's secrets this task may see (name → value).
	// Encrypted at rest in tasks.runtime_hints; cleared at terminal state; delivered to the
	// container by the worker. Never returned by the API.
	Secrets map[string]string `json:"secrets,omitempty"`
	// SecretEnvNames lists the keys of Secrets that the executor exposes to the
	// tool as environment variables (from gowe:Execution.secret_env /
	// inject_secrets). Keys of Secrets not listed here exist only for
	// cwltool:Secrets job re-injection and must NOT be placed in the env.
	SecretEnvNames []string `json:"secret_env_names,omitempty"`

	// SecretInputs names workflow inputs declared secret via cwltool:Secrets whose values
	// were removed from the persisted job and must be re-injected by the worker from Secrets.
	SecretInputs []string `json:"secret_inputs,omitempty"`

	// InputValidation is the server's --input-validation mode (#273:
	// "warn"|"enforce"|"off") at the time this task was created, stamped by
	// the scheduler (populateToolAndJob) so a worker executing this task
	// applies the same policy without its own flag. Empty means warn — a
	// task from an older server, or created before an upgrade, must never
	// start silently rejecting values. See internal/validate.Mode.
	InputValidation string `json:"input_validation,omitempty"`

	// Service is the step's gowe:Service spec (experimental), copied by the
	// scheduler from the step hints; such a task gets MaxRetries 0. Metadata;
	// survives ScrubSecrets.
	Service *ServiceSpec `json:"service,omitempty"`

	// Image is the tool's container image stored as a Shock node, built and
	// checked by the scheduler at dispatch from the final merged tool
	// (DockerRequirement.dockerPull "shock://..." + gowe:Image). Such a task
	// runs only on the worker executor and is checked out only by a worker
	// that can fetch from Image.Host. Metadata; survives ScrubSecrets.
	Image *ImageSpec `json:"image,omitempty"`

	// ArtifactHost is the one Shock host of the task's Shock artifacts (its
	// Shock image and its fetch datasets, RequiredDatasets with mode fetch),
	// set by the scheduler at dispatch; "" when it has none. Metadata;
	// survives ScrubSecrets.
	ArtifactHost string `json:"artifact_host,omitempty"`

	// NeedsSquashFS is set by the scheduler at dispatch when the task has a
	// fetch dataset (format squashfs): CheckoutTask offers it only to a
	// worker that can fetch squashfs from ArtifactHost
	// (Worker.CanFetchArtifact). Metadata; survives ScrubSecrets.
	NeedsSquashFS bool `json:"needs_squashfs,omitempty"`
}

// FetchDatasets returns the task's fetch datasets (RequiredDatasets with
// mode fetch), in their order; nil when h is nil or has none.
func (h *RuntimeHints) FetchDatasets() []DatasetRequirement {
	if h == nil {
		return nil
	}
	var out []DatasetRequirement
	for _, ds := range h.RequiredDatasets {
		if ds.Mode == DatasetModeFetch {
			out = append(out, ds)
		}
	}
	return out
}

// SquashFSHost reports whether the task needs a worker that fetches squashfs
// data (NeedsSquashFS, or any fetch dataset, so a Go check does not depend
// on the flag alone) and from which Shock host: ArtifactHost, else the
// first fetch dataset's host. Nil-safe.
func (h *RuntimeHints) SquashFSHost() (host string, needs bool) {
	fetch := h.FetchDatasets()
	if h == nil || (!h.NeedsSquashFS && len(fetch) == 0) {
		return "", false
	}
	if h.ArtifactHost == "" && len(fetch) > 0 {
		return fetch[0].Host, true
	}
	return h.ArtifactHost, true
}

// StagerOverrides allows per-task stager customization.
type StagerOverrides struct {
	// HTTPHeaders are additional headers for this task's HTTP requests.
	HTTPHeaders map[string]string `json:"http_headers,omitempty"`

	// HTTPTimeoutSeconds overrides the default HTTP timeout in seconds.
	HTTPTimeoutSeconds *int `json:"http_timeout_seconds,omitempty"`

	// HTTPCredential overrides credentials for this task.
	HTTPCredential *HTTPCredential `json:"http_credential,omitempty"`

	// StorageCredential is the submission's storage credential (a service
	// identity's Shock secret, Submission.StorageToken). The worker uses it
	// for Shock staging only: never for http(s) or ws:// staging, never in
	// a tool's environment, never for a blessing decision. Attached by the
	// scheduler only to worker tasks that stage through Shock; encrypted at
	// rest and scrubbed like HTTPCredential.
	StorageCredential string `json:"storage_credential,omitempty"`

	// StorageCredentialHost is the one Shock host ("host" or "host:port",
	// Submission.StorageHost) StorageCredential may be sent to: the worker
	// sends it nowhere else and refuses a task whose Shock locations or
	// destination name another host. Not secret, but set and scrubbed
	// together with StorageCredential.
	StorageCredentialHost string `json:"storage_credential_host,omitempty"`
}

// HTTPCredential holds authentication for HTTP requests.
type HTTPCredential struct {
	// Type specifies the authentication type: "bearer", "basic", or "header".
	Type string `json:"type"`

	// Token is the bearer token (for type="bearer").
	Token string `json:"token,omitempty"`

	// Username is the username for basic auth (for type="basic").
	Username string `json:"username,omitempty"`

	// Password is the password for basic auth (for type="basic").
	Password string `json:"password,omitempty"`

	// HeaderName is the custom header name (for type="header").
	HeaderName string `json:"header_name,omitempty"`

	// HeaderValue is the custom header value (for type="header").
	HeaderValue string `json:"header_value,omitempty"`
}

// HasTool returns true if this task has a Tool definition for worker execution.
func (t *Task) HasTool() bool {
	return t.Tool != nil && len(t.Tool) > 0
}

// RunsInContainer reports whether a worker with a container runtime runs the
// task in a container, as the worker decides it. A task with a tool: when
// the tool declares a DockerRequirement, in its requirements or hints,
// whatever image fields it has (the worker's CWL executor then runs it in
// its container runtime, or fails it when it names no image it can use). A
// task without a tool (legacy): when its _docker_image input is set to
// anything but null or "" (a value that is not a string is malformed: the
// worker fails the task). Neither a gowe:Execution.docker_image hint
// (RuntimeHints.DockerImage) nor a _docker_image input puts a tool in a
// container. The checkout (store.CheckoutTask, also in its candidate SQL),
// the scheduler's capability checks and the worker's refusal of host tools
// all use this rule.
func (t *Task) RunsInContainer() bool {
	if t.HasTool() {
		for _, section := range []string{"requirements", "hints"} {
			if m, ok := t.Tool[section].(map[string]any); ok {
				if _, ok := m["DockerRequirement"]; ok {
					return true
				}
			}
		}
		return false
	}
	img, ok := t.Inputs["_docker_image"]
	return ok && img != nil && img != ""
}

// GPUCount is the number of GPUs the task needs: GPUs when positive, else 1
// when RequiresGPU is set (tasks and workflows created before GPU counts
// carry only the boolean), else 0. A nil receiver needs none.
func (h *RuntimeHints) GPUCount() int {
	switch {
	case h == nil:
		return 0
	case h.GPUs > 0:
		return h.GPUs
	case h.RequiresGPU:
		return 1
	default:
		return 0
	}
}

// ScrubSecrets removes every secret-bearing value from the hints in place:
// the task-embedded copies of the submission's secrets, the delegated
// HTTP credential and the storage credential. Metadata (SecretInputs,
// SecretEnvNames) is kept. Call it whenever a task reaches a terminal state
// or a submission's secrets are purged, on every path that persists the task
// afterwards.
func (h *RuntimeHints) ScrubSecrets() {
	if h == nil {
		return
	}
	h.Secrets = nil
	if h.StagerOverrides != nil {
		h.StagerOverrides.HTTPCredential = nil
		h.StagerOverrides.StorageCredential = ""
		h.StagerOverrides.StorageCredentialHost = ""
	}
}

// ScrubCredentials removes the delegated HTTP credential and the storage
// credential (with its host) from the hints in place; the secrets stay. The
// store removes them from a service's task row at checkout: a service is
// never run again, so its row needs neither.
func (h *RuntimeHints) ScrubCredentials() {
	if h == nil || h.StagerOverrides == nil {
		return
	}
	h.StagerOverrides.HTTPCredential = nil
	h.ScrubStorageCredential()
}

// ScrubStorageCredential removes only the storage credential and its host
// from the hints in place (the other credentials and the secrets stay). A
// service's storage credential fetches its Shock artifacts (container
// image, fetch datasets) only: the worker drops it right after that step,
// and the store removes it from the task row at checkout.
func (h *RuntimeHints) ScrubStorageCredential() {
	if h == nil || h.StagerOverrides == nil {
		return
	}
	h.StagerOverrides.StorageCredential = ""
	h.StagerOverrides.StorageCredentialHost = ""
}

// SecretValues returns the secret values ScrubSecrets removes (the
// task-embedded secrets, the delegated HTTP credential's token, password and
// header value, the storage credential), to mask them in text shown to
// users. Empty values are left out; nil for nil hints.
func (h *RuntimeHints) SecretValues() []string {
	if h == nil {
		return nil
	}
	var out []string
	add := func(v string) {
		if v != "" {
			out = append(out, v)
		}
	}
	for _, v := range h.Secrets {
		add(v)
	}
	if so := h.StagerOverrides; so != nil {
		if c := so.HTTPCredential; c != nil {
			add(c.Token)
			add(c.Password)
			add(c.HeaderValue)
		}
		add(so.StorageCredential)
	}
	return out
}

// GPUAssignment is one GPU device given to a task. MemMB 0 means the whole
// device (exclusive); above 0 a share of that many MiB.
type GPUAssignment struct {
	UUID  string `json:"uuid"`
	MemMB int64  `json:"mem_mb,omitempty"`
}
