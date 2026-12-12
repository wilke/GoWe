package model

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

// ActiveTaskEntry is one task of an active tasks list: the task with its
// submitter, workflow name and, for a RUNNING worker task, the name of the
// worker row it was checked out by (tasks.external_id).
type ActiveTaskEntry struct {
	*Task
	Owner        string `json:"owner"`
	WorkflowName string `json:"workflow_name"`
	WorkerName   string `json:"worker_name,omitempty"`
}

// ActiveTaskList is an active tasks list: at most the limit's entries,
// highest priority then oldest first, with the true totals.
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
