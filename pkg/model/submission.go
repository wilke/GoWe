package model

import (
	"fmt"
	"time"
)

// Submission is a specific execution of a Workflow with concrete input values.
type Submission struct {
	ID           string          `json:"id"`
	WorkflowID   string          `json:"workflow_id"`
	WorkflowName string          `json:"workflow_name"`
	State        SubmissionState `json:"state"`
	Inputs       map[string]any  `json:"inputs"`
	// SubmittedInputs is an immutable, verbatim copy of Inputs as it was at
	// submission creation time, captured once by store.CreateSubmission.
	// Inputs is mutated afterward (e.g. ws:// pre-staging rewrites locations
	// to transient file:// paths); SubmittedInputs never is, so it always
	// reflects exactly what the caller submitted.
	SubmittedInputs map[string]any    `json:"submitted_inputs,omitempty"`
	Outputs         map[string]any    `json:"outputs,omitempty"`
	Error           *SubmissionError  `json:"error,omitempty"`
	Labels          map[string]string `json:"labels,omitempty"`
	SubmittedBy     string            `json:"submitted_by,omitempty"`
	Tasks           []Task            `json:"tasks,omitempty"`
	TaskSummary     TaskSummary       `json:"task_summary,omitempty"`   // Computed field, not stored
	QueuePosition   int               `json:"queue_position,omitempty"` // Computed field for pending submissions
	CreatedAt       time.Time         `json:"created_at"`
	CompletedAt     *time.Time        `json:"completed_at"`

	// Priority is the queue priority (MinSubmissionPriority..
	// MaxSubmissionPriority, default 0) of the submission's top-level
	// submission: set by a server admin on a top-level submission
	// (SetSubmissionPriority) and copied to its sub-workflow children. Higher
	// goes first in the worker queue; tasks already handed out are not
	// affected.
	Priority int `json:"priority"`

	// Child submission linkage: if set, this submission was created by the
	// scheduler to execute a sub-workflow step on behalf of a parent task.
	ParentTaskID string `json:"parent_task_id,omitempty"`

	// OutputDestination is a target URI for uploading outputs after completion
	// (e.g., "ws:///user@bvbrc/home/results/").
	OutputDestination string `json:"output_destination,omitempty"`

	// OutputState tracks the output upload lifecycle: "" | "uploading" | "delivered" | "upload_failed" | "skipped".
	OutputState string `json:"output_state,omitempty"`

	// Prestage/poststage timestamps bound the scheduler's ws:// input
	// pre-staging and output delivery phases (see internal/scheduler/workspace.go).
	// PrestageStartedAt is stamped once even across multi-tick retries (a
	// failed pre-stage attempt leaves it set so the next tick does not
	// re-stamp it). All four are nil when the submission has no ws://
	// inputs/outputs to stage.
	PrestageStartedAt    *time.Time `json:"prestage_started_at,omitempty"`
	PrestageCompletedAt  *time.Time `json:"prestage_completed_at,omitempty"`
	PoststageStartedAt   *time.Time `json:"poststage_started_at,omitempty"`
	PoststageCompletedAt *time.Time `json:"poststage_completed_at,omitempty"`

	// Authentication token fields (not serialized to JSON responses).
	UserToken    string    `json:"-"` // Provider token for downstream calls
	TokenExpiry  time.Time `json:"-"` // Token expiration time
	AuthProvider string    `json:"-"` // Provider name (bvbrc, mgrast)

	// StorageToken is the storage credential (the service's own Shock
	// secret) a service identity submitted with the job, used by workers for
	// Shock staging only (StagerOverrides.StorageCredential). Never
	// serialized; encrypted at rest; inherited by child submissions.
	StorageToken string `json:"-"`
	// StorageHost is the one Shock host (normalised "host" or "host:port",
	// staging.NormalizeShockHost) the storage token may be sent to. Not
	// secret (plain column), but stored, inherited and cleared together with
	// StorageToken.
	StorageHost string `json:"-"`
	// StorageTokenPurgedAt records when a storage token was cleared (the
	// retention sweep, also when only the storage token was due, or the
	// manual purge); nil = never had one or not cleared.
	StorageTokenPurgedAt *time.Time `json:"-"`

	// Secrets are submitter-supplied secret values (name → value) delivered only to
	// opted-in tasks. Never serialized to API clients; encrypted at rest.
	Secrets map[string]string `json:"-"`
	// SecretNames lists the names of Secrets (or of purged secrets) for auditability.
	SecretNames []string `json:"secret_names,omitempty"`
	// SecretsRetention is the retention policy: "keep" | "ttl:<duration>" | "on_success" | "on_terminal".
	SecretsRetention string `json:"secrets_retention,omitempty"`
	// SecretsPurgedAt is set when the secret values were purged (values gone, names kept).
	SecretsPurgedAt *time.Time `json:"secrets_purged_at,omitempty"`
}

// The range of Submission.Priority.
const (
	MinSubmissionPriority = -100
	MaxSubmissionPriority = 100
)

// ValidateSubmissionPriority returns an error when p is outside
// MinSubmissionPriority..MaxSubmissionPriority.
func ValidateSubmissionPriority(p int) error {
	if p < MinSubmissionPriority || p > MaxSubmissionPriority {
		return fmt.Errorf("priority must be between %d and %d", MinSubmissionPriority, MaxSubmissionPriority)
	}
	return nil
}

// SecretsState reports the lifecycle state of this submission's secrets:
// "none" (never had secrets), "present" (secret names recorded and not yet
// purged), or "purged" (values removed, SecretNames retained for
// auditability). Computed from SecretNames/SecretsPurgedAt rather than
// stored — the server populates an API response field from this at request
// time; see handleGet/list wiring (owned by another agent, not this package).
func (s *Submission) SecretsState() string {
	if s.SecretsPurgedAt != nil {
		return "purged"
	}
	if len(s.SecretNames) > 0 {
		return "present"
	}
	return "none"
}

// SubmissionError captures structured failure details when a submission fails.
type SubmissionError struct {
	Code    string               `json:"code"`
	Message string               `json:"message"`
	Context *SubmissionErrDetail `json:"context,omitempty"`
}

// SubmissionErrDetail provides specific context about where the failure occurred.
type SubmissionErrDetail struct {
	StepID   string `json:"step_id,omitempty"`
	TaskID   string `json:"task_id,omitempty"`
	ExitCode *int   `json:"exit_code,omitempty"`
	Stderr   string `json:"stderr,omitempty"`

	// Location, Error, and Attempts are populated for PRESTAGE_FAILED
	// (internal/scheduler/workspace.go): the ws:// input location that
	// could not be staged, the underlying Workspace stager error, and how
	// many scheduler-tick pre-stage attempts were made before giving up.
	Location string `json:"location,omitempty"`
	Error    string `json:"error,omitempty"`
	Attempts int    `json:"attempts,omitempty"`
}

// TaskSummary provides an aggregate count of task states within a Submission.
type TaskSummary struct {
	Total     int `json:"total"`
	Pending   int `json:"pending"`
	Scheduled int `json:"scheduled"`
	Queued    int `json:"queued"`
	Running   int `json:"running"`
	Success   int `json:"success"`
	Failed    int `json:"failed"`
	Skipped   int `json:"skipped"`
}

// SubmissionMeta is the lean projection of a submission's identity used for
// label lookups (e.g. Prometheus workflow labeling): just enough to name the
// submission's workflow without loading its inputs/outputs/tasks.
type SubmissionMeta struct {
	WorkflowName string            `json:"workflow_name"`
	Labels       map[string]string `json:"labels,omitempty"`
}

// ComputeTaskSummary calculates the TaskSummary from a slice of Tasks.
func ComputeTaskSummary(tasks []Task) TaskSummary {
	s := TaskSummary{Total: len(tasks)}
	for _, t := range tasks {
		switch t.State {
		case TaskStatePending:
			s.Pending++
		case TaskStateScheduled:
			s.Scheduled++
		case TaskStateQueued:
			s.Queued++
		case TaskStateRunning:
			s.Running++
		case TaskStateSuccess:
			s.Success++
		case TaskStateFailed:
			s.Failed++
		case TaskStateSkipped:
			s.Skipped++
		}
	}
	return s
}
