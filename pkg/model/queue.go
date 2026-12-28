package model

import "time"

// ServerSetting is one server_settings row.
type ServerSetting struct {
	Key       string
	Value     string
	UpdatedBy string
	UpdatedAt time.Time
}

// The scopes of a queue pause (PUT /api/v1/admin/queue).
const (
	QueueScopeServer      = "server"
	QueueScopeGroup       = "group"
	QueueScopeWorker      = "worker"
	QueueScopeSubmissions = "submissions"
)

// QueuePauseRequest is a change of one queue switch: the body of
// PUT /api/v1/admin/queue. Name is the group (scope group) or the worker id
// (scope worker), empty otherwise. For the scope submissions, Paused means
// that no submission is created or restarted. Force resumes the server or a
// group although no worker is online for it; ignored otherwise.
type QueuePauseRequest struct {
	Scope  string `json:"scope"`
	Name   string `json:"name,omitempty"`
	Paused bool   `json:"paused"`
	Force  bool   `json:"force,omitempty"`
}

// QueueSwitch is the state of a queue switch with its last change (absent
// when it was never changed).
type QueueSwitch struct {
	Paused    bool       `json:"paused"`
	ChangedBy string     `json:"changed_by,omitempty"`
	ChangedAt *time.Time `json:"changed_at,omitempty"`
}

// QueuePausedGroup is a worker group paused by name.
type QueuePausedGroup struct {
	Group string `json:"group"`
	QueueSwitch
	// Running is the group's entry of QueueRunning.Groups.
	Running int `json:"running"`
}

// QueuePausedWorker is a worker paused by its own switch.
type QueuePausedWorker struct {
	ID    string      `json:"id"`
	Name  string      `json:"name"`
	Group string      `json:"group"`
	State WorkerState `json:"state"`
	QueueSwitch
	// Running is the number of RUNNING batch tasks of the worker.
	Running int `json:"running"`
}

// QueueRunning counts RUNNING tasks. Services and sub-workflow proxies are
// not counted.
type QueueRunning struct {
	// Total is the number of batch worker tasks, Groups the same by the
	// group of the worker that runs them (groups with none are absent).
	Total  int            `json:"total"`
	Groups map[string]int `json:"groups"`
	// OtherExecutors is the number of tasks of the other executors, which a
	// pause does not hold.
	OtherExecutors int `json:"other_executors"`
}

// QueueStatus is the answer of GET and PUT /api/v1/admin/queue.
type QueueStatus struct {
	Server      QueueSwitch         `json:"server"`
	Submissions QueueSwitch         `json:"submissions"`
	Groups      []QueuePausedGroup  `json:"groups"`
	Workers     []QueuePausedWorker `json:"workers"`
	Running     QueueRunning        `json:"running"`
	// OnlineBatchWorkers is, in the answer to a change of the server or of a
	// group, how many batch workers of that scope are online and not paused
	// themselves.
	OnlineBatchWorkers *int `json:"online_batch_workers,omitempty"`
}

// RunningTaskCounts is what the store counts for QueueStatus: RUNNING batch
// worker tasks (no services) per worker id and per group of that worker, and
// RUNNING tasks of the other executors (no sub-workflow proxies). A task
// whose worker row is gone counts in Total and ByWorker only.
type RunningTaskCounts struct {
	Total    int
	ByGroup  map[string]int
	ByWorker map[string]int
	Other    int
}
