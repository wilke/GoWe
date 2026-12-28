package worker

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/me/gowe/pkg/model"
)

// WorkerIncarnationHeader carries the incarnation a resumable registration
// was issued on every request of the worker. The same name as
// server.WorkerIncarnationHeader (internal/server/handler_workers.go; the
// worker does not import the server package, a test compares them).
const WorkerIncarnationHeader = "X-Worker-Incarnation"

// WorkerRowTakenOver is the text of the server's 409 answer to a worker
// request whose incarnation is not the row's: a newer process of the same
// worker registered the row again. A copy of server.WorkerRowTakenOver
// (internal/server/handler_workers.go); a test fails if they differ.
const WorkerRowTakenOver = "this worker row was taken up by a newer registration"

// IsWorkerRowTakenOver reports whether err is the server's 409
// WorkerRowTakenOver answer: this process is an older one of its worker.
func IsWorkerRowTakenOver(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.StatusCode == http.StatusConflict && strings.Contains(se.Body, WorkerRowTakenOver)
}

// Client communicates with the GoWe server API on behalf of a worker.
type Client struct {
	baseURL    string
	httpClient *http.Client
	workerID   string
	workerKey  string // Optional: shared secret for worker authentication

	// Set by Register, before any other request. incarnation is the value a
	// resumable registration was issued, sent in X-Worker-Incarnation on
	// every request; it is a credential of this process and never logged.
	incarnation string
	resumed     bool // the server resumed the requested worker row
}

// NewClient creates a new worker API client with connection pooling.
// If tlsCfg is nil, the default system TLS configuration is used.
func NewClient(baseURL string, tlsCfg *tls.Config) *Client {
	transport := &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 10,
		IdleConnTimeout:     90 * time.Second,
		TLSClientConfig:     tlsCfg,
	}

	return &Client{
		baseURL: baseURL,
		httpClient: &http.Client{
			Timeout:   30 * time.Second,
			Transport: transport,
		},
	}
}

// SetWorkerKey sets the shared secret for worker authentication.
func (c *Client) SetWorkerKey(key string) {
	c.workerKey = key
}

// WorkerID returns the registered worker ID.
func (c *Client) WorkerID() string {
	return c.workerID
}

// Incarnation returns the incarnation the registration answer issued ("" when
// none: not resumable, or a server without it). Never log it.
func (c *Client) Incarnation() string {
	return c.incarnation
}

// Resumed reports whether the registration answer said "resumed": true (the
// server took up the requested worker row with its running services).
func (c *Client) Resumed() bool {
	return c.resumed
}

// RegisterOptions holds optional fields for worker registration.
type RegisterOptions struct {
	GPUEnabled bool
	GPUDevice  string
	Version    string            // Build version (git commit hash)
	Datasets   map[string]string // Dataset ID → host path
	Labels     map[string]string // Registration labels (e.g. degraded-mode flags)
	MaxCPUs    int               // Effective CPU capacity; 0 = not reported (#324)
	MaxMemMB   int64             // Effective memory capacity in MiB; 0 = not reported
	// Host identity and inventory (#323); zero values / nil are not reported.
	HostID       string          // Host identity (hash of machine-id, or --host-id)
	HostCPUs     int             // Physical host CPUs
	HostMemMB    int64           // Physical host memory in MiB
	Slots        int             // Concurrent task slots
	CgroupCPU    *bool           // cpu cgroup controller usable
	CgroupMemory *bool           // memory cgroup controller usable
	GPUs         []model.GPUInfo // GPU inventory; non-nil (even empty) is sent
	// Charge for a task that requests no cores / no RAM (--concurrency > 1);
	// 0 = not sent.
	DefaultTaskCores int
	DefaultTaskRamMB int64
	// ServiceMode declares a worker that runs services only
	// (--service-mode); false is not sent.
	ServiceMode bool
	// WorkerID asks the server to resume that service-mode worker row
	// (--keep-services); "" is not sent.
	WorkerID string
	// Resumable asks for an incarnation (--keep-services); false is not
	// sent.
	Resumable bool
	// GPUShare asks that services may share a GPU by declared memory
	// (--gpu-share); false is not sent.
	GPUShare bool
	// HostTools declares whether the worker runs tools without a container
	// on its host (--allow-host-tools); always sent.
	HostTools bool
	// ArtifactFetch declares that the worker can fetch a container image
	// stored as a Shock node (the Apptainer runtime, a usable
	// --artifact-cache-dir and a --shock-host); false is not sent.
	ArtifactFetch bool
	// ShockHosts are the Shock hosts the worker fetches images from (its
	// normalised --shock-host list), sent with ArtifactFetch; nil or empty
	// is not sent.
	ShockHosts []string
	// ArtifactFormats are the artifact formats the worker fetches from Shock
	// (model.ArtifactFormatSIF, model.ArtifactFormatSquashFS), sent only
	// with ArtifactFetch; nil or empty is not sent.
	ArtifactFormats []string
	// RouteLabels and ExclusiveLabels are the worker labels (--label,
	// --exclusive-label); nil or empty is not sent.
	RouteLabels     []string
	ExclusiveLabels []string
}

// Register registers the worker with the server and stores the worker ID.
func (c *Client) Register(ctx context.Context, name, hostname, group, runtime string, opts ...RegisterOptions) (*model.Worker, error) {
	reg := map[string]any{
		"name":     name,
		"hostname": hostname,
		"group":    group,
		"runtime":  runtime,
	}
	if len(opts) > 0 {
		if opts[0].GPUEnabled {
			reg["gpu_enabled"] = true
			reg["gpu_device"] = opts[0].GPUDevice
		}
		if opts[0].Version != "" {
			reg["version"] = opts[0].Version
		}
		if len(opts[0].Datasets) > 0 {
			reg["datasets"] = opts[0].Datasets
		}
		if len(opts[0].Labels) > 0 {
			reg["labels"] = opts[0].Labels
		}
		if opts[0].MaxCPUs > 0 {
			reg["max_cpus"] = opts[0].MaxCPUs
		}
		if opts[0].MaxMemMB > 0 {
			reg["max_mem_mb"] = opts[0].MaxMemMB
		}
		if opts[0].HostID != "" {
			reg["host_id"] = opts[0].HostID
		}
		if opts[0].HostCPUs > 0 {
			reg["host_cpus"] = opts[0].HostCPUs
		}
		if opts[0].HostMemMB > 0 {
			reg["host_mem_mb"] = opts[0].HostMemMB
		}
		if opts[0].Slots > 0 {
			reg["slots"] = opts[0].Slots
		}
		if opts[0].CgroupCPU != nil {
			reg["cgroup_cpu"] = *opts[0].CgroupCPU
		}
		if opts[0].CgroupMemory != nil {
			reg["cgroup_memory"] = *opts[0].CgroupMemory
		}
		if opts[0].GPUs != nil {
			reg["gpus"] = opts[0].GPUs
		}
		if opts[0].DefaultTaskCores > 0 {
			reg["default_task_cores"] = opts[0].DefaultTaskCores
		}
		if opts[0].DefaultTaskRamMB > 0 {
			reg["default_task_ram_mb"] = opts[0].DefaultTaskRamMB
		}
		if opts[0].ServiceMode {
			reg["service_mode"] = true
		}
		if opts[0].WorkerID != "" {
			reg["worker_id"] = opts[0].WorkerID
		}
		if opts[0].Resumable {
			reg["resumable"] = true
		}
		if opts[0].GPUShare {
			reg["gpu_share"] = true
		}
		reg["host_tools"] = opts[0].HostTools
		if opts[0].ArtifactFetch {
			reg["artifact_fetch"] = true
			if len(opts[0].ArtifactFormats) > 0 {
				reg["artifact_formats"] = opts[0].ArtifactFormats
			}
		}
		if len(opts[0].ShockHosts) > 0 {
			reg["shock_hosts"] = opts[0].ShockHosts
		}
		if len(opts[0].RouteLabels) > 0 {
			reg["route_labels"] = opts[0].RouteLabels
		}
		if len(opts[0].ExclusiveLabels) > 0 {
			reg["exclusive_labels"] = opts[0].ExclusiveLabels
		}
	}
	body, err := json.Marshal(reg)
	if err != nil {
		return nil, err
	}

	resp, err := c.doRequest(ctx, http.MethodPost, "/api/v1/workers", body)
	if err != nil {
		return nil, fmt.Errorf("register: %w", err)
	}

	data, err := readResponseData(resp)
	if err != nil {
		return nil, fmt.Errorf("register: %w", err)
	}
	var worker model.Worker
	if err := json.Unmarshal(data, &worker); err != nil {
		return nil, fmt.Errorf("register: %w", err)
	}
	// Worker.Incarnation is never (de)serialized: the answer's fields of a
	// resumable registration are read on their own.
	var issued struct {
		Resumed     bool   `json:"resumed"`
		Incarnation string `json:"incarnation"`
	}
	if err := json.Unmarshal(data, &issued); err != nil {
		return nil, fmt.Errorf("register: %w", err)
	}

	c.workerID = worker.ID
	c.incarnation = issued.Incarnation
	c.resumed = issued.Resumed
	return &worker, nil
}

// Heartbeat sends a heartbeat to update last_seen, reporting the worker's
// currently-running task IDs. The server uses this to reconcile orphaned tasks
// and returns any tasks the worker should cancel (their submission was cancelled).
// usage, the latest host/GPU usage sample (#323), is attached when non-nil.
func (c *Client) Heartbeat(ctx context.Context, running []string, usage *model.WorkerUsage) (*model.HeartbeatResponse, error) {
	req := model.HeartbeatRequest{RunningTasks: running}
	if usage != nil {
		req.Host = usage.Host
		req.GPUs = usage.GPUs
	}
	return c.sendHeartbeat(ctx, req)
}

// serviceHeartbeatRequest is a service-mode worker's heartbeat body: the
// fields of model.HeartbeatRequest, but running_tasks and services are always
// sent as lists (the server reconciles services only when running_tasks is
// present, an empty list included).
type serviceHeartbeatRequest struct {
	RunningTasks []string              `json:"running_tasks"`
	Host         *model.HostUsage      `json:"host,omitempty"`
	GPUs         []model.GPUUsage      `json:"gpu_usage,omitempty"`
	Services     []model.ServiceReport `json:"services"`
	// GPUShare is the worker's actual GPU sharing state (--gpu-share given
	// and confirmed by the server), always sent: false lets the server clear
	// a stale workers.gpu_share.
	GPUShare bool `json:"gpu_share"`
}

// ServiceHeartbeat is Heartbeat for a service-mode worker: running and
// services are always sent as lists ([] when empty), with services carrying
// the status of each service the worker runs, and gpuShare, whether the
// worker shares GPUs, always sent.
func (c *Client) ServiceHeartbeat(ctx context.Context, running []string, services []model.ServiceReport, usage *model.WorkerUsage, gpuShare bool) (*model.HeartbeatResponse, error) {
	req := serviceHeartbeatRequest{RunningTasks: running, Services: services, GPUShare: gpuShare}
	if req.RunningTasks == nil {
		req.RunningTasks = []string{}
	}
	if req.Services == nil {
		req.Services = []model.ServiceReport{}
	}
	if usage != nil {
		req.Host = usage.Host
		req.GPUs = usage.GPUs
	}
	return c.sendHeartbeat(ctx, req)
}

// sendHeartbeat sends req as the heartbeat body and decodes the answer.
func (c *Client) sendHeartbeat(ctx context.Context, req any) (*model.HeartbeatResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("heartbeat: marshal: %w", err)
	}
	resp, err := c.doRequest(ctx, http.MethodPut,
		fmt.Sprintf("/api/v1/workers/%s/heartbeat", c.workerID), body)
	if err != nil {
		return nil, fmt.Errorf("heartbeat: %w", err)
	}
	var hb model.HeartbeatResponse
	if err := decodeResponseData(resp, &hb); err != nil {
		return nil, fmt.Errorf("heartbeat: %w", err)
	}
	return &hb, nil
}

// Checkout requests a task from the server. Returns nil if no work available (204).
func (c *Client) Checkout(ctx context.Context) (*model.Task, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.baseURL+fmt.Sprintf("/api/v1/workers/%s/work", c.workerID), nil)
	if err != nil {
		return nil, err
	}
	c.setWorkerHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("checkout: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNoContent {
		return nil, nil
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		// "checkout: HTTP <code>: <body>", with the status kept for
		// IsWorkerRowTakenOver.
		return nil, fmt.Errorf("checkout: %w", &StatusError{StatusCode: resp.StatusCode, Body: string(body)})
	}

	var task model.Task
	if err := decodeResponseData(resp, &task); err != nil {
		return nil, fmt.Errorf("checkout: %w", err)
	}

	return &task, nil
}

// ReportStatus sends a task state update.
func (c *Client) ReportStatus(ctx context.Context, taskID string, state model.TaskState) error {
	body, err := json.Marshal(map[string]string{"state": string(state)})
	if err != nil {
		return err
	}

	_, err = c.doRequest(ctx, http.MethodPut,
		fmt.Sprintf("/api/v1/workers/%s/tasks/%s/status", c.workerID, taskID), body)
	if err != nil {
		return fmt.Errorf("report status: %w", err)
	}
	return nil
}

// TaskResult contains the result of task execution reported by a worker.
type TaskResult struct {
	State    model.TaskState `json:"state"`
	ExitCode *int            `json:"exit_code"`
	Stdout   string          `json:"stdout"`
	Stderr   string          `json:"stderr"`
	Outputs  map[string]any  `json:"outputs"`

	// StageInMs/StageOutMs are the measured input/output staging durations in
	// milliseconds. Omitted (nil) when staging did not occur for this
	// attempt. An older worker never sets these fields, so the server (once
	// upgraded) simply persists NULL — version skew is safe in both
	// directions: an old worker talking to a new server sends no field (JSON
	// decodes it as nil), and a new worker talking to an old server has the
	// field silently ignored by the old handler's decode struct.
	StageInMs  *int64 `json:"stage_in_ms,omitempty"`
	StageOutMs *int64 `json:"stage_out_ms,omitempty"`

	// Permanent marks a FAILED result as non-retryable (#273): the
	// execution error wrapped validate.ErrInputValidation, so retrying would
	// fail identically every time (a bad input value never becomes valid on
	// retry). The server applies its existing MaxRetries=RetryCount idiom
	// when set. Omitted (false) preserves normal retry behavior, including
	// for an older worker that never sets this field.
	Permanent bool `json:"permanent,omitempty"`

	// RetryCount is the task's retry_count as checked out: which attempt the
	// result is of. The server declines (409) the result of another attempt;
	// an older server ignores the field.
	RetryCount *int `json:"retry_count,omitempty"`
}

// ReportComplete sends the final task result.
func (c *Client) ReportComplete(ctx context.Context, taskID string, result TaskResult) error {
	body, err := json.Marshal(result)
	if err != nil {
		return err
	}

	_, err = c.doRequest(ctx, http.MethodPut,
		fmt.Sprintf("/api/v1/workers/%s/tasks/%s/complete", c.workerID, taskID), body)
	if err != nil {
		return fmt.Errorf("report complete: %w", err)
	}
	return nil
}

// Deregister removes the worker from the server.
func (c *Client) Deregister(ctx context.Context) error {
	_, err := c.doRequest(ctx, http.MethodDelete,
		fmt.Sprintf("/api/v1/workers/%s", c.workerID), nil)
	if err != nil {
		return fmt.Errorf("deregister: %w", err)
	}
	return nil
}

// AssignedServices asks the server which services it holds this
// (service-mode) worker responsible for: GET /api/v1/workers/{id}/services,
// its RUNNING services with their stop request and whether their submission
// is live.
func (c *Client) AssignedServices(ctx context.Context) ([]model.AssignedService, error) {
	resp, err := c.doRequest(ctx, http.MethodGet,
		fmt.Sprintf("/api/v1/workers/%s/services", c.workerID), nil)
	if err != nil {
		return nil, fmt.Errorf("assigned services: %w", err)
	}
	var services []model.AssignedService
	if err := decodeResponseData(resp, &services); err != nil {
		return nil, fmt.Errorf("assigned services: %w", err)
	}
	return services, nil
}

// setWorkerHeaders sets the worker's authentication headers on req: the
// worker key and, once a registration issued one, the incarnation.
func (c *Client) setWorkerHeaders(req *http.Request) {
	if c.workerKey != "" {
		req.Header.Set("X-Worker-Key", c.workerKey)
	}
	if c.incarnation != "" {
		req.Header.Set(WorkerIncarnationHeader, c.incarnation)
	}
}

// doRequest executes an HTTP request and returns the response.
func (c *Client) doRequest(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	c.setWorkerHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		respBody, _ := io.ReadAll(resp.Body)
		return nil, &StatusError{StatusCode: resp.StatusCode, Body: string(respBody)}
	}

	return resp, nil
}

// StatusError is the error doRequest returns for HTTP responses >= 400,
// preserving the status code so callers can distinguish a deliberate refusal
// (409 Conflict — e.g. a report for a task that is already terminal or owned
// by another worker) from transient server errors (5xx).
type StatusError struct {
	StatusCode int
	Body       string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.StatusCode, e.Body)
}

// decodeResponseData extracts the data field from the API response envelope.
func decodeResponseData(resp *http.Response, dest any) error {
	data, err := readResponseData(resp)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, dest)
}

// readResponseData reads the API response envelope and returns its data
// field undecoded (the envelope's error, if it has one). It closes the body.
func readResponseData(resp *http.Response) (json.RawMessage, error) {
	defer resp.Body.Close()

	var envelope struct {
		Status string          `json:"status"`
		Data   json.RawMessage `json:"data"`
		Error  *model.APIError `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	if envelope.Error != nil {
		return nil, envelope.Error
	}
	return envelope.Data, nil
}
