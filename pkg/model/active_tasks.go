package model

import "time"

// The active tasks list (GET /api/v1/tasks/active, the /tasks page): the
// tasks that are waiting or running, of the submissions a viewer may see.

// MaxActiveTaskListLimit caps an active tasks list (ActiveTaskListOptions.Limit).
const MaxActiveTaskListLimit = 500

// The state filters of an active tasks list (ActiveTaskListOptions.State).
const (
	// ActiveTaskFilterAll lists every active task (the default, "").
	ActiveTaskFilterAll = "all"
	// ActiveTaskFilterRunning lists RUNNING tasks.
	ActiveTaskFilterRunning = "running"
	// ActiveTaskFilterQueued lists waiting tasks: PENDING, SCHEDULED, QUEUED.
	ActiveTaskFilterQueued = "queued"
)

// ActiveTaskStates are the states of an active task, in list order.
var ActiveTaskStates = []TaskState{TaskStatePending, TaskStateScheduled, TaskStateQueued, TaskStateRunning}

// ActiveTaskFilterStates returns the task states a state filter selects
// ("" and "all": every active state), or nil for an unknown filter.
func ActiveTaskFilterStates(filter string) []TaskState {
	switch filter {
	case "", ActiveTaskFilterAll:
		return ActiveTaskStates
	case ActiveTaskFilterRunning:
		return []TaskState{TaskStateRunning}
	case ActiveTaskFilterQueued:
		return []TaskState{TaskStatePending, TaskStateScheduled, TaskStateQueued}
	}
	return nil
}

// ActiveTaskListOptions selects the tasks of an active tasks list
// (Store.ListActiveTasks). Sub-workflow proxy tasks are never listed.
type ActiveTaskListOptions struct {
	// Owner, when set, keeps tasks of submissions submitted by exactly this
	// user (child submissions of sub-workflows carry their root's
	// submitter). Groups, when set, keeps worker tasks of these worker
	// groups. With both set a task matches either; with neither, every task.
	// A task whose submission row is gone matches neither filter.
	Owner  string
	Groups []string
	// State is a state filter ("", "all", "running", "queued").
	State string
	// Limit is the maximum number of entries (MaxActiveTaskListLimit when
	// not positive or above it).
	Limit int
}

// ActiveTaskEntry is one task of an active tasks list (GET
// /api/v1/tasks/active, the /tasks page), for every caller, admins included.
// It holds hand-picked fields only: no runtime hints, tool, job, inputs,
// outputs, logs or external id (the full task is the admin route's,
// GET /api/v1/admin/tasks/active).
type ActiveTaskEntry struct {
	TaskID       string       `json:"task_id"`
	SubmissionID string       `json:"submission_id"`
	StepID       string       `json:"step_id"`
	ScatterIndex int          `json:"scatter_index"` // -1: not a scatter task
	State        TaskState    `json:"state"`
	ExecutorType ExecutorType `json:"executor_type"`
	// WorkerGroup is the task's worker_group hint ("default" when empty or
	// unreadable).
	WorkerGroup string `json:"worker_group"`
	// SubmissionPriority is the priority of the task's top-level submission
	// (Submission.Priority); with Priority, the top-level submission's age
	// and CreatedAt it is the task's place in the worker queue.
	SubmissionPriority int        `json:"submission_priority"`
	Priority           int        `json:"priority"`
	CreatedAt          time.Time  `json:"created_at"`
	StartedAt          *time.Time `json:"started_at,omitempty"`
	// Owner is the submission's submitter ("" when the submission row is
	// gone, which only an admin sees).
	Owner        string `json:"owner"`
	WorkflowName string `json:"workflow_name"`
	// WorkerName is the name of the worker row a RUNNING worker task was
	// checked out by (tasks.external_id = workers.id); "" otherwise.
	WorkerName   string `json:"worker_name,omitempty"`
	ChargedCores *int   `json:"charged_cores,omitempty"`
	ChargedRamMB *int64 `json:"charged_ram_mb,omitempty"`
	ChargedGPUs  *int   `json:"charged_gpus,omitempty"`
	// WaitReason says why a QUEUED batch worker task cannot be taken by any
	// online worker of its group (no batch worker online, none with its
	// required labels, only exclusive workers for a task without labels);
	// "" when no such cause is seen (it claims nothing). Computed when the
	// list is read; never set for other tasks.
	WaitReason string `json:"wait_reason,omitempty"`
}

// ActiveTaskList is an active tasks list: at most the limit's entries,
// in the worker queue order (submission priority, task priority, top-level
// submission age, task age), with the true totals.
type ActiveTaskList struct {
	Tasks []ActiveTaskEntry `json:"tasks"`
	// Total is the number of tasks the state filter selects (before the cap).
	Total int `json:"total"`
	// Truncated is set when Tasks holds fewer than Total.
	Truncated bool `json:"truncated"`
	// Counts is the number of tasks per active state, whatever the state
	// filter (every active state present, zero included).
	Counts map[TaskState]int `json:"counts"`
}
