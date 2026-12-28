package store

import (
	"context"
	"time"

	"github.com/me/gowe/pkg/model"
)

// ReapedWorker is a worker that ReapStaleWorkers marked offline, with the
// number of its RUNNING tasks it requeued.
type ReapedWorker struct {
	Worker   *model.Worker
	Requeued int
}

// Store defines the persistence layer for GoWe entities.
type Store interface {
	// Workflow CRUD
	CreateWorkflow(ctx context.Context, wf *model.Workflow) error
	GetWorkflow(ctx context.Context, id string) (*model.Workflow, error)
	GetWorkflowByHash(ctx context.Context, hash string) (*model.Workflow, error)
	GetWorkflowByName(ctx context.Context, name string) (*model.Workflow, error)
	// WorkflowNameTakenByOther reports whether a workflow named name exists
	// whose creator is not createdBy.
	WorkflowNameTakenByOther(ctx context.Context, name, createdBy string) (bool, error)
	ListWorkflows(ctx context.Context, opts model.ListOptions) ([]*model.Workflow, int, error)
	UpdateWorkflow(ctx context.Context, wf *model.Workflow) error
	DeleteWorkflow(ctx context.Context, id string) error

	// Submission CRUD
	CreateSubmission(ctx context.Context, sub *model.Submission) error
	// CreateSubmissionWithSteps creates a submission and all its step
	// instances in a single transaction (all-or-nothing): a failure mid-batch
	// leaves no submission row behind, closing the zero-step crash window in
	// child-submission creation.
	CreateSubmissionWithSteps(ctx context.Context, sub *model.Submission, steps []*model.StepInstance) error
	GetSubmission(ctx context.Context, id string) (*model.Submission, error)
	ListSubmissions(ctx context.Context, opts model.ListOptions) ([]*model.Submission, int, error)
	UpdateSubmission(ctx context.Context, sub *model.Submission) error
	// FinalizeSubmission is UpdateSubmission guarded by a compare-and-set:
	// the write is skipped (applied=false, no error) when the submission is
	// already terminal.
	FinalizeSubmission(ctx context.Context, sub *model.Submission) (bool, error)
	// UpdateSubmissionIfState is UpdateSubmission guarded by a compare-and-set
	// on (state, output_state): the write is skipped (applied=false, no
	// error) unless the row still holds exactly expectState and
	// expectOutputState, so a caller that loaded the submission earlier can
	// never overwrite a concurrent transition.
	UpdateSubmissionIfState(ctx context.Context, sub *model.Submission, expectState model.SubmissionState, expectOutputState string) (bool, error)
	// ActivateSubmission moves a submission PENDING→RUNNING; applied=false
	// (no error) when it is no longer PENDING.
	ActivateSubmission(ctx context.Context, id string) (bool, error)
	// PurgeSubmissionSecrets clears a submission's secret values and its
	// storage credential (keeping SecretNames for auditability) and stamps
	// SecretsPurgedAt=at (and StorageTokenPurgedAt=at when it had a storage
	// credential).
	PurgeSubmissionSecrets(ctx context.Context, id string, at time.Time) error
	// ClearSubmissionStorageToken clears only the storage credential (token
	// and storage host) and stamps StorageTokenPurgedAt=at, leaving the
	// secrets and SecretsPurgedAt alone, only while the submission is in a
	// terminal state. Returns whether one was cleared.
	ClearSubmissionStorageToken(ctx context.Context, id string, at time.Time) (bool, error)
	// ScrubTaskSecretsForSubmission clears RuntimeHints.Secrets and any
	// StagerOverrides.HTTPCredential / StorageCredential from every task belonging to
	// submissionID, persisting the change. CancelNonTerminalTasks (a
	// state-only bulk UPDATE) and PurgeSubmissionSecrets (which only touches
	// the submissions row) never reach tasks.runtime_hints, so the per-task
	// subset of secrets delivered to a task can otherwise survive a cancel
	// or a manual/retention purge indefinitely (#260 H2/H3). Returns the
	// number of task rows actually rewritten (tasks with nothing to scrub
	// are skipped). Safe to call on a submission with no tasks or no
	// secret-bearing tasks (returns 0, nil).
	ScrubTaskSecretsForSubmission(ctx context.Context, submissionID string) (int, error)
	// ListSubmissionsWithSecretsForRetention returns terminal-state
	// submissions that still carry secret values or a storage credential,
	// for the scheduler's retention sweep. Secret values are never decrypted here (Secrets is
	// always nil on the results).
	ListSubmissionsWithSecretsForRetention(ctx context.Context) ([]*model.Submission, error)
	// ListSubmissionsAwaitingOutputStaging returns COMPLETED submissions with
	// an output destination and no recorded delivery outcome (SQL-filtered so
	// the post-stage phase's cost is bounded by pending deliveries).
	ListSubmissionsAwaitingOutputStaging(ctx context.Context) ([]*model.Submission, error)
	// ListSubmissionsAwaitingPrestage returns RUNNING submissions whose
	// server-side workspace pre-staging was started but never completed
	// (prestage_started_at set, prestage_completed_at NULL) — the recovery
	// half of the scheduler's pre-stage loop selection alongside its existing
	// PENDING scan (#268/#269): without it, a submission that reaches RUNNING
	// before pre-staging finishes is never revisited and its READY steps
	// defer forever.
	ListSubmissionsAwaitingPrestage(ctx context.Context) ([]*model.Submission, error)
	DeleteSubmission(ctx context.Context, id string) error
	UpdateSubmissionInputs(ctx context.Context, id string, inputs map[string]any) error
	GetChildSubmissions(ctx context.Context, parentTaskID string) ([]*model.Submission, error)
	CountSubmissionsByState(ctx context.Context, since time.Time, submittedBy string) (map[string]int, error)
	// GetSubmissionMeta is a lean SELECT of workflow_name and labels only
	// (no inputs/outputs/tasks/timestamps) — for label lookups that only
	// need to name a submission's workflow, e.g. Prometheus instrumentation
	// on the handler path where the caller never loads the full row.
	// Returns (nil, nil) when the submission does not exist.
	GetSubmissionMeta(ctx context.Context, id string) (*model.SubmissionMeta, error)

	// StepInstance operations
	CreateStepInstance(ctx context.Context, si *model.StepInstance) error
	BatchCreateStepInstances(ctx context.Context, steps []*model.StepInstance) error
	GetStepInstance(ctx context.Context, id string) (*model.StepInstance, error)
	UpdateStepInstance(ctx context.Context, si *model.StepInstance) error
	ListStepsBySubmission(ctx context.Context, submissionID string) ([]*model.StepInstance, error)
	ListStepsByState(ctx context.Context, state model.StepInstanceState) ([]*model.StepInstance, error)
	CancelNonTerminalSteps(ctx context.Context, submissionID string, completedAt time.Time) (int, error)

	// Task operations
	CreateTask(ctx context.Context, task *model.Task) error
	// CreateTasksAndDispatchStep creates every task of a dispatched step and
	// persists the step instance's new state in a single transaction
	// (all-or-nothing): a failure mid-batch leaves no tasks behind and the
	// step instance untouched.
	CreateTasksAndDispatchStep(ctx context.Context, tasks []*model.Task, si *model.StepInstance) error
	GetTask(ctx context.Context, id string) (*model.Task, error)
	ListTasksBySubmission(ctx context.Context, submissionID string) ([]*model.Task, error)
	ListTasksBySubmissionPaged(ctx context.Context, submissionID string, opts model.ListOptions) ([]*model.Task, int, error)
	ListTasksByStepInstance(ctx context.Context, stepInstanceID string) ([]*model.Task, error)
	UpdateTask(ctx context.Context, task *model.Task) error
	// TerminalizeTask is UpdateTask guarded by a compare-and-set: the write is
	// skipped (applied=false, no error) when the task is already terminal.
	TerminalizeTask(ctx context.Context, task *model.Task) (bool, error)
	// TerminalizeTaskAttempt is TerminalizeTask that also requires the stored
	// retry_count to be the task's: applied=false when the task was retried
	// since the caller read it.
	TerminalizeTaskAttempt(ctx context.Context, task *model.Task) (bool, error)
	// TerminalizeTaskFrom is UpdateTask guarded by a compare-and-set against a
	// single exact state: the write is skipped (applied=false, no error)
	// unless the task is still in `from`. Use this instead of TerminalizeTask
	// when the caller's snapshot is only valid for one specific non-terminal
	// state — e.g. detectStuckTasks failing a task it observed as QUEUED: a
	// worker that checks the task out between the snapshot and this write
	// must win, not be clobbered by a stale full-row write that resets
	// external_id and reports the task terminal out from under the worker.
	TerminalizeTaskFrom(ctx context.Context, task *model.Task, from model.TaskState) (bool, error)
	// CASTaskState moves a task `from`→`to` only while it is still exactly in
	// `from`; applied=false (no error) otherwise, so a stale snapshot can
	// never overwrite a concurrent terminal write (e.g. a cancel that SKIPPED
	// the task). Used for retry marking (FAILED→RETRYING) and retry claiming
	// (RETRYING→SCHEDULED).
	CASTaskState(ctx context.Context, id string, from, to model.TaskState) (bool, error)
	// MarkTaskRunning transitions a task QUEUED→RUNNING (compare-and-set),
	// stamping started_at only when it is not already set. It writes no other
	// column — in particular never external_id — so a poll observation can
	// never clobber a concurrent checkout's worker assignment (the F-J zombie
	// class). applied=false (no error) when the task is no longer QUEUED.
	MarkTaskRunning(ctx context.Context, id string) (bool, error)
	// UpdateTaskPriority sets only the priority column. A full-row
	// read-modify-write here would be in the same clobber class as F-J: it
	// could overwrite a concurrent checkout's external_id/started_at.
	UpdateTaskPriority(ctx context.Context, id string, priority int) error
	// SetSubmissionPriority sets the queue priority of a top-level
	// submission, its sub-workflow submissions and all their tasks, and
	// returns the previous one (ErrSubmissionNotFound, *NotTopLevelError).
	SetSubmissionPriority(ctx context.Context, id string, priority int) (int, error)
	GetTasksByState(ctx context.Context, state model.TaskState) ([]*model.Task, error)
	GetActiveTasks(ctx context.Context) ([]*model.Task, error)
	// ListActiveTasks lists the active tasks (sub-workflow proxies left
	// out) filtered by opts (see model.ActiveTaskListOptions), in the
	// worker queue order, with the totals per state. Who may see
	// which is the caller's check.
	ListActiveTasks(ctx context.Context, opts model.ActiveTaskListOptions) (*model.ActiveTaskList, error)
	GetTaskSummaries(ctx context.Context, submissionIDs []string) (map[string]model.TaskSummary, error)
	// CancelNonTerminalTasks SKIPs a submission's non-terminal tasks EXCEPT
	// sub-workflow proxies: those are cancelled by the scheduler's per-tick
	// reconciliation so the cancel cascade reaches their child submissions.
	// A RUNNING worker service is not SKIPPED either: it stays RUNNING, with
	// its charges, and gets service_stop_requested_at (set once) until its
	// worker reports it stopped. Returns the number of tasks SKIPPED.
	CancelNonTerminalTasks(ctx context.Context, submissionID string, completedAt time.Time) (int, error)
	// CountStoppingServices returns the number of RUNNING worker services of
	// the submission that have a stop request (what a cancel left RUNNING).
	CountStoppingServices(ctx context.Context, submissionID string) (int, error)
	// HasRunningService reports whether a task of the submission, or of one
	// of its descendant child submissions, is a RUNNING service.
	// DeleteSubmission refuses such a submission (ErrSubmissionHasRunningService).
	HasRunningService(ctx context.Context, submissionID string) (bool, error)
	// ListServices lists service tasks (is_service) with their submission,
	// workflow name and worker name, newest first, filtered by opts (see
	// model.ServiceListOptions). Who may see which is the caller's check.
	ListServices(ctx context.Context, opts model.ServiceListOptions) ([]model.ServiceListEntry, error)
	// ForceReleaseService ends the RUNNING service task taskID of submission
	// submissionID whose worker cannot confirm a stop (service_lost_at set,
	// no worker row, a stop request older than model.ServiceStopReleaseAfter,
	// or no submission row): FAILED, or SKIPPED when a stop was requested,
	// with a stderr line naming actor; checks and write in one transaction. It
	// returns the task as written, ErrTaskNotFound when the task does not
	// exist or belongs to another submission, and a *ServiceReleaseError
	// (errors.Is ErrServiceNotReleasable) when the task is not releasable.
	ForceReleaseService(ctx context.Context, submissionID, taskID, actor string) (*model.Task, error)
	// ResetFailedTasks archives (reason reset) and resets the submission's
	// FAILED tasks to PENDING in one transaction. Service tasks are left alone.
	ResetFailedTasks(ctx context.Context, submissionID string) (int, error)
	ResetFailedSteps(ctx context.Context, submissionID string) (int, error)
	// ArchiveAndResetTask keeps the task's current record as an attempt
	// (reason, model.AttemptReason*) and writes task (the caller's blanked
	// copy) in one transaction, both only if the row is still in state from.
	// applied=false (nothing archived, nothing written) when it is not. A row
	// that never started and holds no output is written without an attempt.
	// A service task is refused with ErrServiceNotReset.
	ArchiveAndResetTask(ctx context.Context, task *model.Task, from model.TaskState, reason string) (applied bool, err error)
	// ListTaskAttempts returns the task's archived attempts by attempt
	// ascending (empty when none).
	ListTaskAttempts(ctx context.Context, taskID string) ([]model.TaskAttempt, error)
	// CountTasksByState returns the current global count of tasks per state
	// (a single GROUP BY query), used to refresh the gowe_tasks{state} gauge
	// once per scheduler tick.
	CountTasksByState(ctx context.Context) (map[string]int, error)
	// CountTasksQueuedByGroup returns the current count of QUEUED tasks per
	// worker group (a single GROUP BY query keyed on the runtime_hints
	// worker_group JSON field, '' normalized to "default"), used to refresh
	// the gowe_queue_depth{group} gauge once per scheduler tick.
	CountTasksQueuedByGroup(ctx context.Context) (map[string]int, error)
	// CountRunningTasksByWorker returns the number of RUNNING worker-executor
	// tasks per owning worker id (external_id; unowned rows excluded), a
	// single GROUP BY query for the read-only per-host view (#323).
	CountRunningTasksByWorker(ctx context.Context) (map[string]int, error)
	// SumChargedByWorker returns the cores and RAM charged at checkout to the
	// RUNNING worker-executor tasks per owning worker id (NULL charges count
	// as 0), for the per-host view and the gowe_host_charged_* gauges.
	SumChargedByWorker(ctx context.Context) (map[string]model.WorkerCharge, error)

	// Session operations
	CreateSession(ctx context.Context, sess *model.Session) error
	GetSession(ctx context.Context, id string) (*model.Session, error)
	DeleteSession(ctx context.Context, id string) error
	DeleteExpiredSessions(ctx context.Context) (int64, error)
	DeleteSessionsByUserID(ctx context.Context, userID string) (int64, error)

	// Worker operations
	CreateWorker(ctx context.Context, w *model.Worker) error
	GetWorker(ctx context.Context, id string) (*model.Worker, error)
	UpdateWorker(ctx context.Context, w *model.Worker) error
	// TouchWorker records a heartbeat in one UPDATE of state, last_seen and
	// peer_addr (only when peerAddr is not empty: "" keeps the stored value),
	// plus host_usage/host_usage_at (= lastSeen) only when usage is non-nil.
	// It never writes current_task, so it cannot clobber a concurrent
	// CheckoutTask the way a full-row UpdateWorker can. It also clears
	// service_lost_at of the worker's RUNNING service tasks.
	TouchWorker(ctx context.Context, id string, state model.WorkerState, lastSeen time.Time, peerAddr string, usage *model.WorkerUsage) error
	// DeleteWorker removes the worker and requeues its RUNNING worker-executor tasks atomically.
	// A worker that still holds RUNNING service tasks is not removed: the
	// error is a *WorkerServicesError (errors.Is ErrWorkerHasServices).
	DeleteWorker(ctx context.Context, id string) error
	// DeleteOfflineWorker is DeleteWorker restricted, inside its transaction,
	// to a worker that is offline, whose last_seen is older than now -
	// silentFor and, when group != "", whose group is group ("" and
	// "default" fold together). It reports whether the worker was deleted;
	// a worker holding RUNNING services is refused as by DeleteWorker.
	DeleteOfflineWorker(ctx context.Context, id, group string, silentFor time.Duration) (bool, error)
	ListWorkers(ctx context.Context) ([]*model.Worker, error)
	ListWorkerGroups(ctx context.Context) ([]string, error)
	// AdoptWorkerKey binds a legacy worker (key_id='') to keyID; CAS, true if bound by this call.
	AdoptWorkerKey(ctx context.Context, id, keyID string) (bool, error)
	ListWorkersByKey(ctx context.Context, keyID string) ([]*model.Worker, error)
	// CheckoutTask hands the worker a QUEUED task (nil when none). It returns
	// nil, changing no task, when the worker row does not exist.
	CheckoutTask(ctx context.Context, workerID string, workerGroup string, runtime model.ContainerRuntime) (*model.Task, error)
	MarkStaleWorkersOffline(ctx context.Context, timeout time.Duration) ([]*model.Worker, error)
	// ReapStaleWorkers marks online workers whose last_seen is older than
	// timeout offline and requeues their RUNNING worker-executor tasks, in one
	// transaction. It also requeues RUNNING worker tasks still attributed to
	// workers that are offline and stale (stranded by an earlier failure).
	// Returns the workers it marked offline, each with its requeued count,
	// and the number of stranded tasks requeued. Service tasks are never
	// requeued: those of offline stale workers stay RUNNING with their
	// charges and get service_lost_at.
	ReapStaleWorkers(ctx context.Context, timeout time.Duration) ([]ReapedWorker, int, error)
	RequeueWorkerTasks(ctx context.Context, workerID string) (int, error)
	// ReconcileWorkerTasks requeues the worker's RUNNING tasks its heartbeat
	// no longer lists (older than minAge) and returns their ids. Service
	// tasks are never requeued nor returned, and are looked at only when
	// running is non-nil (nil = the heartbeat had no running_tasks field; an
	// empty non-nil slice = it reported none): a listed one has
	// service_missing_at cleared, a first omission sets it, an omission once
	// it is older than minAge marks the task FAILED (SKIPPED when a stop was
	// requested: it stopped as asked).
	ReconcileWorkerTasks(ctx context.Context, workerID string, running []string, minAge time.Duration) ([]string, error)
	// ReleaseWorkerTask moves the worker's current_task off taskID in one
	// UPDATE: if current_task is taskID it becomes the worker's most recently
	// started other RUNNING worker task, or '' if none. Any other
	// current_task, and every other column, is left unchanged. An unknown
	// worker is not an error.
	ReleaseWorkerTask(ctx context.Context, workerID, taskID string) error
	// CancelledTasksForWorker returns the tasks worker workerID should stop:
	// of taskIDs (its heartbeat's list), tasks whose submission is CANCELLED,
	// service tasks that are terminal in the database, service tasks with a
	// stop request and RUNNING service tasks whose submission row is gone;
	// and, whatever was listed (nil included), every RUNNING service of
	// workerID (external_id) with a stop request or whose submission has
	// ended in any state (CANCELLED, FAILED, COMPLETED) or is gone. Batch
	// tasks follow the list-based rule only.
	CancelledTasksForWorker(ctx context.Context, workerID string, taskIDs []string) ([]string, error)
	// UpdateServiceStatuses stores each report as the service_status of its
	// task (UpdatedAt = now), in one transaction, only while the task is a
	// RUNNING worker service (is_service) whose external_id is workerID; the
	// task ids of the other reports are returned in ignored, nothing changed
	// for them. A stored ready_at is never cleared or changed; without one the
	// report's is taken, or now when the reported state is ready.
	UpdateServiceStatuses(ctx context.Context, workerID string, reports []model.ServiceReport, now time.Time) (ignored []string, err error)
	// ClearWorkerGPUShare sets gpu_share to 0 on worker row id when it is 1
	// and reports whether it changed the row. Nothing ever sets it to 1
	// except registration (CreateWorker) and ResumeServiceWorker.
	ClearWorkerGPUShare(ctx context.Context, id string) (bool, error)
	// ResumeServiceWorker updates the worker row w.ID in place with w's
	// registration values (incarnation included), in one transaction and
	// only while that row is a service-mode row with w's name, group and
	// non-empty host_id whose key_id is expectedKeyID (checked in the UPDATE
	// itself; else ResumeOutcomeNoMatch) and, when it holds a RUNNING service
	// charged GPUs, w's GPU inventory contains every GPU UUID of the stored
	// one (else ResumeOutcomeRefusedGPUs); it then clears service_lost_at
	// (not service_missing_at) of the row's RUNNING service tasks (no other
	// task change) and counts them. Nothing changes unless the outcome is
	// ResumeOutcomeResumed.
	ResumeServiceWorker(ctx context.Context, w *model.Worker, expectedKeyID string) (*ServiceWorkerResume, error)
	// RunningServicesForWorker returns at most limit RUNNING service tasks
	// of workerID (by external_id), oldest start first, with their secrets
	// scrubbed, whether each has a stop request, and whether its submission
	// row exists and is not terminal.
	RunningServicesForWorker(ctx context.Context, workerID string, limit int) ([]model.AssignedService, error)

	// Worker key operations (per-worker authentication, hashed at rest)
	CreateWorkerKey(ctx context.Context, k *model.WorkerKey) error
	GetWorkerKeyByID(ctx context.Context, id string) (*model.WorkerKey, error)
	GetWorkerKeyByHash(ctx context.Context, hash string) (*model.WorkerKey, error)
	ListWorkerKeys(ctx context.Context) ([]*model.WorkerKey, error)
	UpdateWorkerKey(ctx context.Context, k *model.WorkerKey) error
	DeleteWorkerKey(ctx context.Context, id string) error
	// DeleteWorkerKeyForGroup removes the key only when its groups are
	// exactly [group]; false (no error) when the key does not exist or has
	// other groups.
	DeleteWorkerKeyForGroup(ctx context.Context, id, group string) (bool, error)
	CountWorkerKeys(ctx context.Context) (int, error)
	TouchWorkerKey(ctx context.Context, id string, when time.Time) error

	// Service tokens (GoWe-issued identities of programs, hashed at rest).
	// CreateServiceToken returns ErrServiceTokenLimit (wrapped) beyond
	// model.MaxServiceTokensPerName tokens of one name or model.MaxServiceTokens
	// in total, and ErrDuplicate (wrapped) for an existing id or hash.
	CreateServiceToken(ctx context.Context, t *model.ServiceToken) error
	// ListServiceTokens returns every token, newest first, without the hash.
	ListServiceTokens(ctx context.Context) ([]*model.ServiceToken, error)
	// GetServiceTokenByHash returns the token with the hash, nil when none.
	GetServiceTokenByHash(ctx context.Context, hash string) (*model.ServiceToken, error)
	// DeleteServiceToken removes the token id and returns its name; found is
	// false (no error) when there is no such token.
	DeleteServiceToken(ctx context.Context, id string) (name string, found bool, err error)
	// TouchServiceToken sets last_used_at of the token id (a missing token is
	// not an error).
	TouchServiceToken(ctx context.Context, id string, when time.Time) error

	// Tool blessing operations (admin-approved token injection; rows are never deleted)
	CreateToolBlessing(ctx context.Context, b *model.ToolBlessing) error
	GetToolBlessing(ctx context.Context, id string) (*model.ToolBlessing, error)
	GetActiveToolBlessingByHash(ctx context.Context, toolHash string) (*model.ToolBlessing, error)
	ListToolBlessings(ctx context.Context, includeRevoked bool) ([]*model.ToolBlessing, error)
	RevokeToolBlessing(ctx context.Context, id, revokedBy, reason string) error
	AddToolBlessingImageSHA256(ctx context.Context, id, sha256 string) error

	// Worker-group access policy (#261) and server settings, managed by
	// admins at runtime and loaded into internal/groupacl.
	// ListWorkerGroupPolicies returns every rule sorted by group name; a row
	// that cannot be read is an error, never skipped (the policy fails closed).
	ListWorkerGroupPolicies(ctx context.Context) ([]*model.WorkerGroupPolicy, error)
	// UpsertWorkerGroupPolicy creates the rule of p.Group or replaces its
	// users, admins, updated_by and updated_at (created_at is kept); managers
	// are replaced unless p.Managers is nil (then kept).
	UpsertWorkerGroupPolicy(ctx context.Context, p *model.WorkerGroupPolicy) error
	// AddWorkerGroupUser / RemoveWorkerGroupUser change the users of an
	// existing rule in one transaction and report whether the list changed;
	// ErrWorkerGroupPolicyNotFound when the group has no rule.
	AddWorkerGroupUser(ctx context.Context, group, username, by string) (bool, error)
	RemoveWorkerGroupUser(ctx context.Context, group, username, by string) (bool, error)
	// DeleteWorkerGroupPolicy removes the rule of group and reports whether
	// one existed.
	DeleteWorkerGroupPolicy(ctx context.Context, group string) (bool, error)
	// GetServerSetting returns the value stored under key; found is false
	// (no error) when there is none.
	GetServerSetting(ctx context.Context, key string) (value string, found bool, err error)
	// SetServerSetting creates or replaces the value of key.
	SetServerSetting(ctx context.Context, key, value, updatedBy string) error
	// ListServerSettings returns the settings whose key starts with prefix,
	// sorted by key.
	ListServerSettings(ctx context.Context, prefix string) ([]model.ServerSetting, error)

	// Queue pause (#458). The server, group and submission switches are
	// server settings (internal/queuepause); a worker's is on its row.
	// SetWorkerPaused sets or clears the pause of worker row id; false (no
	// error) when there is no such row. No other write changes it.
	SetWorkerPaused(ctx context.Context, id string, paused bool, by string) (bool, error)
	// CountRunningTasks counts the RUNNING tasks a drain waits for (batch
	// worker tasks) and those of the other executors. Services and
	// sub-workflow proxies are left out.
	CountRunningTasks(ctx context.Context) (*model.RunningTaskCounts, error)

	// User operations
	GetUser(ctx context.Context, username string) (*model.User, error)
	GetOrCreateUser(ctx context.Context, username string, provider model.AuthProvider) (*model.User, error)
	UpdateUser(ctx context.Context, user *model.User) error
	ListUsers(ctx context.Context) ([]*model.User, error)
	LinkProvider(ctx context.Context, userID string, provider model.AuthProvider, username string) error

	// Label Vocabulary
	CreateLabelVocabulary(ctx context.Context, lv *model.LabelVocabulary) error
	ListLabelVocabulary(ctx context.Context) ([]*model.LabelVocabulary, error)
	DeleteLabelVocabulary(ctx context.Context, id string) error

	// Lifecycle
	Close() error
	Migrate(ctx context.Context) error
}
