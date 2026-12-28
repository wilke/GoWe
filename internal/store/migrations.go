package store

import (
	"context"
	"fmt"
)

// schema contains the DDL for all GoWe tables.
// Each statement uses IF NOT EXISTS for idempotency.
var schema = []string{
	`CREATE TABLE IF NOT EXISTS workflows (
		id           TEXT PRIMARY KEY,
		name         TEXT NOT NULL,
		description  TEXT NOT NULL DEFAULT '',
		cwl_version  TEXT NOT NULL,
		content_hash TEXT NOT NULL DEFAULT '',
		raw_cwl      TEXT NOT NULL,
		inputs       TEXT NOT NULL,
		outputs      TEXT NOT NULL,
		steps        TEXT NOT NULL,
		created_at   TEXT NOT NULL,
		updated_at   TEXT NOT NULL
	)`,

	`CREATE TABLE IF NOT EXISTS submissions (
		id            TEXT PRIMARY KEY,
		workflow_id   TEXT NOT NULL,
		workflow_name TEXT NOT NULL,
		state         TEXT NOT NULL DEFAULT 'PENDING',
		inputs        TEXT NOT NULL,
		outputs       TEXT NOT NULL DEFAULT '{}',
		labels        TEXT NOT NULL DEFAULT '{}',
		submitted_by  TEXT NOT NULL DEFAULT '',
		created_at    TEXT NOT NULL,
		completed_at  TEXT
	)`,

	`CREATE TABLE IF NOT EXISTS tasks (
		id            TEXT PRIMARY KEY,
		submission_id TEXT NOT NULL,
		step_id       TEXT NOT NULL,
		state         TEXT NOT NULL DEFAULT 'PENDING',
		executor_type TEXT NOT NULL DEFAULT 'local',
		external_id   TEXT NOT NULL DEFAULT '',
		bvbrc_app_id  TEXT NOT NULL DEFAULT '',
		inputs        TEXT NOT NULL DEFAULT '{}',
		outputs       TEXT NOT NULL DEFAULT '{}',
		depends_on    TEXT NOT NULL DEFAULT '[]',
		retry_count   INTEGER NOT NULL DEFAULT 0,
		max_retries   INTEGER NOT NULL DEFAULT 3,
		stdout        TEXT NOT NULL DEFAULT '',
		stderr        TEXT NOT NULL DEFAULT '',
		exit_code     INTEGER,
		created_at    TEXT NOT NULL,
		started_at    TEXT,
		completed_at  TEXT
	)`,

	`CREATE INDEX IF NOT EXISTS idx_workflows_name ON workflows(name)`,
	`CREATE INDEX IF NOT EXISTS idx_submissions_workflow_id ON submissions(workflow_id)`,
	`CREATE INDEX IF NOT EXISTS idx_submissions_state ON submissions(state)`,
	`CREATE INDEX IF NOT EXISTS idx_tasks_submission_id ON tasks(submission_id)`,
	`CREATE INDEX IF NOT EXISTS idx_tasks_state ON tasks(state)`,
	// Compound index for worker task checkout query (state + executor_type)
	`CREATE INDEX IF NOT EXISTS idx_tasks_state_executor ON tasks(state, executor_type)`,

	// Sessions table for UI authentication
	`CREATE TABLE IF NOT EXISTS sessions (
		id         TEXT PRIMARY KEY,
		user_id    TEXT NOT NULL,
		username   TEXT NOT NULL,
		role       TEXT NOT NULL DEFAULT 'user',
		token      TEXT NOT NULL,
		token_exp  INTEGER NOT NULL,
		created_at INTEGER NOT NULL,
		expires_at INTEGER NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_sessions_expires_at ON sessions(expires_at)`,
	`CREATE INDEX IF NOT EXISTS idx_sessions_user_id ON sessions(user_id)`,

	// Index for listing submissions by submitter
	`CREATE INDEX IF NOT EXISTS idx_submissions_submitted_by ON submissions(submitted_by)`,

	// Workers table for remote task execution
	`CREATE TABLE IF NOT EXISTS workers (
		id            TEXT PRIMARY KEY,
		name          TEXT NOT NULL,
		hostname      TEXT NOT NULL DEFAULT '',
		state         TEXT NOT NULL DEFAULT 'online',
		runtime       TEXT NOT NULL DEFAULT 'none',
		labels        TEXT NOT NULL DEFAULT '{}',
		last_seen     TEXT NOT NULL,
		current_task  TEXT NOT NULL DEFAULT '',
		registered_at TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_workers_state ON workers(state)`,

	// Users table for GoWe user accounts
	`CREATE TABLE IF NOT EXISTS users (
		id           TEXT PRIMARY KEY,
		username     TEXT NOT NULL UNIQUE,
		provider     TEXT NOT NULL,
		role         TEXT NOT NULL DEFAULT 'user',
		created_at   INTEGER NOT NULL,
		last_login   INTEGER NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_users_username ON users(username)`,
	`CREATE INDEX IF NOT EXISTS idx_users_provider ON users(provider)`,

	// Step instances table for the 3-level state architecture
	`CREATE TABLE IF NOT EXISTS step_instances (
		id            TEXT PRIMARY KEY,
		submission_id TEXT NOT NULL,
		step_id       TEXT NOT NULL,
		state         TEXT NOT NULL DEFAULT 'WAITING',
		scatter_count INTEGER NOT NULL DEFAULT 0,
		outputs       TEXT NOT NULL DEFAULT '{}',
		created_at    TEXT NOT NULL,
		completed_at  TEXT
	)`,
	`CREATE INDEX IF NOT EXISTS idx_si_submission ON step_instances(submission_id)`,
	`CREATE INDEX IF NOT EXISTS idx_si_state ON step_instances(state)`,

	// Worker keys for per-worker authentication.
	// Only the SHA-256 hash of each key is stored (hashed at rest); the raw
	// secret is shown to the operator once at issuance and never persisted.
	`CREATE TABLE IF NOT EXISTS worker_keys (
		id           TEXT PRIMARY KEY,
		label        TEXT NOT NULL DEFAULT '',
		key_hash     TEXT NOT NULL UNIQUE,
		key_prefix   TEXT NOT NULL DEFAULT '',
		groups       TEXT NOT NULL DEFAULT '[]',
		description  TEXT NOT NULL DEFAULT '',
		disabled     INTEGER NOT NULL DEFAULT 0,
		created_by   TEXT NOT NULL DEFAULT '',
		created_at   TEXT NOT NULL,
		expires_at   TEXT,
		last_used_at TEXT
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_worker_keys_hash ON worker_keys(key_hash)`,

	// Service tokens: identities GoWe issues to programs (the model router).
	// A token of name N authenticates as "N@service.gowe". Only the SHA-256
	// hash of the raw token is stored; the raw token is returned once at
	// creation. Several tokens may share a name (rotation).
	`CREATE TABLE IF NOT EXISTS service_tokens (
		id           TEXT PRIMARY KEY,
		name         TEXT NOT NULL,
		token_hash   TEXT NOT NULL UNIQUE,
		token_prefix TEXT NOT NULL,
		description  TEXT NOT NULL DEFAULT '',
		created_by   TEXT NOT NULL,
		created_at   TEXT NOT NULL,
		expires_at   TEXT,
		last_used_at TEXT
	)`,
	`CREATE INDEX IF NOT EXISTS idx_service_tokens_name ON service_tokens(name)`,

	// Tool blessings: administrator decisions that a tool (by content hash)
	// may receive the user's token. Rows are never deleted; revocation sets
	// revoked_at. At most one active blessing per tool hash.
	`CREATE TABLE IF NOT EXISTS blessed_tools (
		id             TEXT PRIMARY KEY,
		tool_hash      TEXT NOT NULL,
		tool_name      TEXT NOT NULL DEFAULT '',
		env_names      TEXT NOT NULL DEFAULT '[]',
		worker_groups  TEXT NOT NULL DEFAULT '[]',
		image_ref      TEXT NOT NULL DEFAULT '',
		image_sha256s  TEXT NOT NULL DEFAULT '[]',
		blessed_by     TEXT NOT NULL DEFAULT '',
		blessed_at     TEXT NOT NULL,
		note           TEXT NOT NULL DEFAULT '',
		summary        TEXT NOT NULL DEFAULT '{}',
		revoked_at     TEXT,
		revoked_by     TEXT NOT NULL DEFAULT '',
		revoke_reason  TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_blessed_tools_active ON blessed_tools(tool_hash) WHERE revoked_at IS NULL`,
	`CREATE INDEX IF NOT EXISTS idx_blessed_tools_hash ON blessed_tools(tool_hash)`,

	// Worker-group access policy (#261): which submitters may send tasks to
	// a worker group. users is a JSON array of usernames; the default group
	// is stored as 'default'. Managed through the admin API, loaded into
	// internal/groupacl at start-up and after every change.
	`CREATE TABLE IF NOT EXISTS worker_group_policies (
		group_name   TEXT PRIMARY KEY,
		users        TEXT NOT NULL DEFAULT '[]',
		allow_admins INTEGER NOT NULL DEFAULT 0,
		updated_by   TEXT NOT NULL DEFAULT '',
		created_at   TEXT NOT NULL,
		updated_at   TEXT NOT NULL
	)`,

	// Server-wide settings changed at runtime by admins, one row per key
	// (worker_groups.default_deny, worker_auth.required and the queue pause
	// switches of internal/queuepause, each 'true' / 'false').
	`CREATE TABLE IF NOT EXISTS server_settings (
		key        TEXT PRIMARY KEY,
		value      TEXT NOT NULL,
		updated_by TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL
	)`,

	// Earlier attempts of a task (#368 follow-up): the task row's values
	// copied by archiveTaskAttempts before a retry, reset or requeue blanks
	// them. attempt counts 1, 2, 3 ... per task in the order the attempts
	// ended; worker_name is the worker's name at archive time ('' unknown).
	// Deleted with the submission.
	`CREATE TABLE IF NOT EXISTS task_attempts (
		task_id       TEXT NOT NULL,
		attempt       INTEGER NOT NULL,
		submission_id TEXT NOT NULL,
		reason        TEXT NOT NULL,
		state         TEXT NOT NULL,
		exit_code     INTEGER,
		stdout        TEXT NOT NULL DEFAULT '',
		stderr        TEXT NOT NULL DEFAULT '',
		executor_type TEXT NOT NULL DEFAULT '',
		external_id   TEXT NOT NULL DEFAULT '',
		worker_name   TEXT NOT NULL DEFAULT '',
		retry_count   INTEGER NOT NULL DEFAULT 0,
		started_at    TEXT,
		completed_at  TEXT,
		archived_at   TEXT NOT NULL,
		PRIMARY KEY (task_id, attempt)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_task_attempts_submission_id ON task_attempts(submission_id)`,

	// Linked providers for multi-provider authentication
	`CREATE TABLE IF NOT EXISTS linked_providers (
		user_id   TEXT NOT NULL,
		provider  TEXT NOT NULL,
		username  TEXT NOT NULL,
		PRIMARY KEY (user_id, provider),
		FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
	)`,
}

// alterStatements are column additions that need special handling since
// SQLite doesn't support IF NOT EXISTS for ALTER TABLE ADD COLUMN.
var alterStatements = []struct {
	table    string
	column   string
	alterSQL string
	indexSQL string // Optional index to create after column is added
}{
	{
		table:    "workflows",
		column:   "content_hash",
		alterSQL: "ALTER TABLE workflows ADD COLUMN content_hash TEXT NOT NULL DEFAULT ''",
		// Non-unique (#201): a UNIQUE index here enforced "one row per
		// content forever", which is incompatible with `register --force`
		// (an explicit escape hatch that creates a new row with an
		// identical parse/hash) and with PUT-publishes-new-version
		// (handleUpdateWorkflow), whose fresh hash may legitimately match
		// an older row's. GetWorkflowByHash resolves any duplicates to the
		// newest via ORDER BY created_at DESC LIMIT 1. See the DROP INDEX
		// at the top of migrate() below for the one-time migration off the
		// old unique index on existing databases.
		indexSQL: "CREATE INDEX IF NOT EXISTS idx_workflows_content_hash ON workflows(content_hash) WHERE content_hash != ''",
	},
	{
		table:    "workflows",
		column:   "created_by",
		alterSQL: "ALTER TABLE workflows ADD COLUMN created_by TEXT NOT NULL DEFAULT ''",
		indexSQL: "CREATE INDEX IF NOT EXISTS idx_workflows_created_by ON workflows(created_by)",
	},
	{
		table:    "workflows",
		column:   "class",
		alterSQL: "ALTER TABLE workflows ADD COLUMN class TEXT NOT NULL DEFAULT 'Workflow'",
		indexSQL: "CREATE INDEX IF NOT EXISTS idx_workflows_class ON workflows(class)",
	},
	// Tool, Job, and RuntimeHints for CWL worker execution
	{
		table:    "tasks",
		column:   "tool",
		alterSQL: "ALTER TABLE tasks ADD COLUMN tool TEXT NOT NULL DEFAULT '{}'",
	},
	{
		table:    "tasks",
		column:   "job",
		alterSQL: "ALTER TABLE tasks ADD COLUMN job TEXT NOT NULL DEFAULT '{}'",
	},
	{
		table:    "tasks",
		column:   "runtime_hints",
		alterSQL: "ALTER TABLE tasks ADD COLUMN runtime_hints TEXT NOT NULL DEFAULT '{}'",
	},
	// Submission token columns for per-user authentication
	{
		table:    "submissions",
		column:   "user_token",
		alterSQL: "ALTER TABLE submissions ADD COLUMN user_token TEXT NOT NULL DEFAULT ''",
	},
	{
		table:    "submissions",
		column:   "token_expiry",
		alterSQL: "ALTER TABLE submissions ADD COLUMN token_expiry INTEGER NOT NULL DEFAULT 0",
	},
	{
		table:    "submissions",
		column:   "auth_provider",
		alterSQL: "ALTER TABLE submissions ADD COLUMN auth_provider TEXT NOT NULL DEFAULT ''",
	},
	// Worker group column for worker scheduling
	{
		table:    "workers",
		column:   "worker_group",
		alterSQL: "ALTER TABLE workers ADD COLUMN worker_group TEXT NOT NULL DEFAULT 'default'",
		indexSQL: "CREATE INDEX IF NOT EXISTS idx_workers_group ON workers(worker_group)",
	},
	// Parent task ID for child submissions (sub-workflow execution)
	{
		table:    "submissions",
		column:   "parent_task_id",
		alterSQL: "ALTER TABLE submissions ADD COLUMN parent_task_id TEXT NOT NULL DEFAULT ''",
		indexSQL: "CREATE INDEX IF NOT EXISTS idx_submissions_parent_task_id ON submissions(parent_task_id) WHERE parent_task_id != ''",
	},
	// Step instance ID links task to its parent StepInstance
	{
		table:    "tasks",
		column:   "step_instance_id",
		alterSQL: "ALTER TABLE tasks ADD COLUMN step_instance_id TEXT NOT NULL DEFAULT ''",
		indexSQL: "CREATE INDEX IF NOT EXISTS idx_tasks_step_instance_id ON tasks(step_instance_id) WHERE step_instance_id != ''",
	},
	// Scatter index for ordering scatter task outputs (-1 for non-scatter)
	{
		table:    "tasks",
		column:   "scatter_index",
		alterSQL: "ALTER TABLE tasks ADD COLUMN scatter_index INTEGER NOT NULL DEFAULT -1",
	},
	// Scatter method and dims for correct nested_crossproduct merge in async mode
	{
		table:    "step_instances",
		column:   "scatter_method",
		alterSQL: "ALTER TABLE step_instances ADD COLUMN scatter_method TEXT NOT NULL DEFAULT ''",
	},
	{
		table:    "step_instances",
		column:   "scatter_dims",
		alterSQL: "ALTER TABLE step_instances ADD COLUMN scatter_dims TEXT NOT NULL DEFAULT ''",
	},
	// Submission error details for structured failure reporting
	{
		table:    "submissions",
		column:   "error",
		alterSQL: "ALTER TABLE submissions ADD COLUMN error TEXT NOT NULL DEFAULT ''",
	},
	// Worker GPU capability reporting
	{
		table:    "workers",
		column:   "gpu_enabled",
		alterSQL: "ALTER TABLE workers ADD COLUMN gpu_enabled INTEGER NOT NULL DEFAULT 0",
	},
	{
		table:    "workers",
		column:   "gpu_device",
		alterSQL: "ALTER TABLE workers ADD COLUMN gpu_device TEXT NOT NULL DEFAULT ''",
	},
	// Worker datasets for scheduler affinity
	{
		table:    "workers",
		column:   "datasets",
		alterSQL: "ALTER TABLE workers ADD COLUMN datasets TEXT NOT NULL DEFAULT '{}'",
	},
	// Worker version (git commit hash)
	{
		table:    "workers",
		column:   "version",
		alterSQL: "ALTER TABLE workers ADD COLUMN version TEXT NOT NULL DEFAULT ''",
	},
	// Worker key binding: id of the worker key that registered the worker
	// ('' = legacy row, adopted on first authorized touch).
	{
		table:    "workers",
		column:   "key_id",
		alterSQL: "ALTER TABLE workers ADD COLUMN key_id TEXT NOT NULL DEFAULT ''",
	},
	// Worker-reported capacity (#324). NULL = legacy/undetected: no fit check.
	{
		table:    "workers",
		column:   "max_cpus",
		alterSQL: "ALTER TABLE workers ADD COLUMN max_cpus INTEGER",
	},
	{
		table:    "workers",
		column:   "max_mem_mb",
		alterSQL: "ALTER TABLE workers ADD COLUMN max_mem_mb INTEGER",
	},
	// Worker host identity, physical capacity and GPU inventory (#323).
	// host_id '' and NULL elsewhere = legacy worker / not reported; gpus is a
	// JSON array (an empty array is a GPU worker with no usable inventory).
	{
		table:    "workers",
		column:   "host_id",
		alterSQL: "ALTER TABLE workers ADD COLUMN host_id TEXT NOT NULL DEFAULT ''",
		indexSQL: "CREATE INDEX IF NOT EXISTS idx_workers_host_id ON workers(host_id)",
	},
	{
		table:    "workers",
		column:   "host_cpus",
		alterSQL: "ALTER TABLE workers ADD COLUMN host_cpus INTEGER",
	},
	{
		table:    "workers",
		column:   "host_mem_mb",
		alterSQL: "ALTER TABLE workers ADD COLUMN host_mem_mb INTEGER",
	},
	{
		table:    "workers",
		column:   "slots",
		alterSQL: "ALTER TABLE workers ADD COLUMN slots INTEGER",
	},
	{
		table:    "workers",
		column:   "cgroup_cpu",
		alterSQL: "ALTER TABLE workers ADD COLUMN cgroup_cpu INTEGER",
	},
	{
		table:    "workers",
		column:   "cgroup_memory",
		alterSQL: "ALTER TABLE workers ADD COLUMN cgroup_memory INTEGER",
	},
	{
		table:    "workers",
		column:   "gpus",
		alterSQL: "ALTER TABLE workers ADD COLUMN gpus TEXT",
	},
	// Live usage from the latest heartbeat that carried it (#323): a JSON
	// object {"host":{...},"gpus":[...]} and the server's receive time.
	// NULL = never reported.
	{
		table:    "workers",
		column:   "host_usage",
		alterSQL: "ALTER TABLE workers ADD COLUMN host_usage TEXT",
	},
	{
		table:    "workers",
		column:   "host_usage_at",
		alterSQL: "ALTER TABLE workers ADD COLUMN host_usage_at TEXT",
	},
	// Output destination for workspace result uploads
	{
		table:    "submissions",
		column:   "output_destination",
		alterSQL: "ALTER TABLE submissions ADD COLUMN output_destination TEXT NOT NULL DEFAULT ''",
	},
	// Output upload state tracking
	{
		table:    "submissions",
		column:   "output_state",
		alterSQL: "ALTER TABLE submissions ADD COLUMN output_state TEXT NOT NULL DEFAULT ''",
	},
	// Workflow labels (key-value JSON)
	{
		table:    "workflows",
		column:   "labels",
		alterSQL: "ALTER TABLE workflows ADD COLUMN labels TEXT NOT NULL DEFAULT '{}'",
	},
	// Task priority for queue ordering (higher = sooner)
	{
		table:    "tasks",
		column:   "priority",
		alterSQL: "ALTER TABLE tasks ADD COLUMN priority INTEGER NOT NULL DEFAULT 0",
		indexSQL: "CREATE INDEX IF NOT EXISTS idx_tasks_checkout ON tasks(state, executor_type, priority DESC, created_at)",
	},
	// Dispatch/staging attribution (#184 PR2). All nullable: NULL is
	// load-bearing (never dispatched / no stage data / not yet staged), same
	// as the base schema's started_at/completed_at.
	{
		table:    "tasks",
		column:   "dispatched_at",
		alterSQL: "ALTER TABLE tasks ADD COLUMN dispatched_at TEXT",
	},
	{
		table:    "tasks",
		column:   "stage_in_ms",
		alterSQL: "ALTER TABLE tasks ADD COLUMN stage_in_ms INTEGER",
	},
	{
		table:    "tasks",
		column:   "stage_out_ms",
		alterSQL: "ALTER TABLE tasks ADD COLUMN stage_out_ms INTEGER",
	},
	{
		table:    "submissions",
		column:   "prestage_started_at",
		alterSQL: "ALTER TABLE submissions ADD COLUMN prestage_started_at TEXT",
	},
	{
		table:    "submissions",
		column:   "prestage_completed_at",
		alterSQL: "ALTER TABLE submissions ADD COLUMN prestage_completed_at TEXT",
	},
	{
		table:    "submissions",
		column:   "poststage_started_at",
		alterSQL: "ALTER TABLE submissions ADD COLUMN poststage_started_at TEXT",
	},
	{
		table:    "submissions",
		column:   "poststage_completed_at",
		alterSQL: "ALTER TABLE submissions ADD COLUMN poststage_completed_at TEXT",
	},
	// Step instance diagnostic message for dispatch/evaluation failures (#197).
	// Nullable: NULL means no error was recorded (success, or a pre-#197 row).
	{
		table:    "step_instances",
		column:   "error",
		alterSQL: "ALTER TABLE step_instances ADD COLUMN error TEXT",
	},
	// Immutable as-submitted inputs snapshot (#239). Nullable: NULL means no
	// snapshot was captured (pre-#239 row); written once by CreateSubmission,
	// never updated afterward.
	{
		table:    "submissions",
		column:   "submitted_inputs",
		alterSQL: "ALTER TABLE submissions ADD COLUMN submitted_inputs TEXT",
	},
	// Submission-time secrets (#260). secrets is the encrypted-at-rest JSON
	// object of secret values (NULL when the submission has none, or after
	// purge); secret_names is a plaintext JSON array kept for auditability
	// even after purge; secrets_retention is the policy string
	// (SecretsRetentionPolicy.String()); secrets_purged_at is nullable and set
	// once the values are purged.
	{
		table:    "submissions",
		column:   "secrets",
		alterSQL: "ALTER TABLE submissions ADD COLUMN secrets TEXT",
	},
	{
		table:    "submissions",
		column:   "secret_names",
		alterSQL: "ALTER TABLE submissions ADD COLUMN secret_names TEXT",
	},
	{
		table:    "submissions",
		column:   "secrets_retention",
		alterSQL: "ALTER TABLE submissions ADD COLUMN secrets_retention TEXT NOT NULL DEFAULT ''",
	},
	{
		table:    "submissions",
		column:   "secrets_purged_at",
		alterSQL: "ALTER TABLE submissions ADD COLUMN secrets_purged_at TEXT",
	},
	// Workflow input IDs declared secret via a top-level cwltool:Secrets
	// hint (#260). Plaintext JSON array of input ids — never a value, so it
	// carries no encryption requirement. NULL/empty means the workflow
	// declares no secret inputs (the overwhelming majority).
	{
		table:    "workflows",
		column:   "secret_inputs",
		alterSQL: "ALTER TABLE workflows ADD COLUMN secret_inputs TEXT",
	},
	// Capacity accounting at checkout. charged_* is what CheckoutTask
	// charged against the worker and host (NULL = not checked out by a
	// server that charges); on RUNNING rows written only by checkout, cleared by the
	// requeue statements. default_task_* is the charge for a task that
	// requests no cores / no RAM (NULL = such tasks are not charged).
	{
		table:    "tasks",
		column:   "charged_cores",
		alterSQL: "ALTER TABLE tasks ADD COLUMN charged_cores INTEGER",
	},
	{
		table:    "tasks",
		column:   "charged_ram_mb",
		alterSQL: "ALTER TABLE tasks ADD COLUMN charged_ram_mb INTEGER",
	},
	{
		table:    "workers",
		column:   "default_task_cores",
		alterSQL: "ALTER TABLE workers ADD COLUMN default_task_cores INTEGER",
	},
	{
		table:    "workers",
		column:   "default_task_ram_mb",
		alterSQL: "ALTER TABLE workers ADD COLUMN default_task_ram_mb INTEGER",
	},
	// GPUs charged at checkout against the worker (no host term), same
	// lifecycle as charged_cores: NULL = not checked out by a server that
	// counts GPUs.
	{
		table:    "tasks",
		column:   "charged_gpus",
		alterSQL: "ALTER TABLE tasks ADD COLUMN charged_gpus INTEGER",
	},
	// Worker group managers: JSON array of the usernames who manage the
	// group's users and its group-only worker keys.
	{
		table:    "worker_group_policies",
		column:   "managers",
		alterSQL: "ALTER TABLE worker_group_policies ADD COLUMN managers TEXT NOT NULL DEFAULT '[]'",
	},
	// Host part of the connection address of the worker's registration and
	// latest heartbeat ('' = not recorded yet).
	{
		table:    "workers",
		column:   "peer_addr",
		alterSQL: "ALTER TABLE workers ADD COLUMN peer_addr TEXT NOT NULL DEFAULT ''",
	},
	// Services (gowe:Service). is_service = 1 for a task created with
	// RuntimeHints.Service (written once by insertTask); service_lost_at is
	// set by the reaper when the worker of a RUNNING service went silent and
	// cleared when it is seen again (NULL = not lost). service_mode = 1 for a
	// worker that declared at registration that it runs services.
	{
		table:    "tasks",
		column:   "is_service",
		alterSQL: "ALTER TABLE tasks ADD COLUMN is_service INTEGER NOT NULL DEFAULT 0",
		// The services list (ListServices) reads service tasks newest first.
		indexSQL: "CREATE INDEX IF NOT EXISTS idx_tasks_services ON tasks(created_at) WHERE is_service = 1",
	},
	{
		table:    "tasks",
		column:   "service_lost_at",
		alterSQL: "ALTER TABLE tasks ADD COLUMN service_lost_at TEXT",
	},
	// service_missing_at: set by ReconcileWorkerTasks when a live worker's
	// heartbeat (with running_tasks) first omits its RUNNING service, cleared
	// when a heartbeat lists it again; the second omission after the grace
	// window fails the service (NULL = not missing).
	{
		table:    "tasks",
		column:   "service_missing_at",
		alterSQL: "ALTER TABLE tasks ADD COLUMN service_missing_at TEXT",
	},
	// service_stop_requested_at: set (once) by a cancel of the submission of
	// a RUNNING worker service, which stays RUNNING with its charges until
	// the worker reports it stopped (NULL = no stop requested).
	{
		table:    "tasks",
		column:   "service_stop_requested_at",
		alterSQL: "ALTER TABLE tasks ADD COLUMN service_stop_requested_at TEXT",
	},
	// service_status: the JSON document (model.ServiceStatus) of the last
	// status the worker of a RUNNING service reported in a heartbeat
	// (UpdateServiceStatuses), kept when the task ends (NULL = none yet).
	// Read in Go only, never parsed by SQL.
	{
		table:    "tasks",
		column:   "service_status",
		alterSQL: "ALTER TABLE tasks ADD COLUMN service_status TEXT",
	},
	{
		table:    "workers",
		column:   "service_mode",
		alterSQL: "ALTER TABLE workers ADD COLUMN service_mode INTEGER NOT NULL DEFAULT 0",
	},
	// incarnation: the value issued to the process that last registered a
	// service-mode row with "resumable": true; the worker routes require it
	// in X-Worker-Incarnation while it is set (NULL = none).
	{
		table:    "workers",
		column:   "incarnation",
		alterSQL: "ALTER TABLE workers ADD COLUMN incarnation TEXT",
	},
	// storage_token: the storage credential (a Shock secret) a service
	// identity submitted with the job, encrypted like user_token under its
	// own AAD (submission.storage_token:<id>); '' = none or cleared.
	{
		table:    "submissions",
		column:   "storage_token",
		alterSQL: "ALTER TABLE submissions ADD COLUMN storage_token TEXT NOT NULL DEFAULT ''",
	},
	// storage_host: the one Shock host (normalised host or host:port) the
	// storage token may be sent to; plain text (not secret), written and
	// cleared together with storage_token ('' = none). storage_token_purged_at:
	// when a storage token was cleared (retention sweep or manual purge),
	// NULL = never had one or not cleared.
	{
		table:    "submissions",
		column:   "storage_host",
		alterSQL: "ALTER TABLE submissions ADD COLUMN storage_host TEXT NOT NULL DEFAULT ''",
	},
	{
		table:    "submissions",
		column:   "storage_token_purged_at",
		alterSQL: "ALTER TABLE submissions ADD COLUMN storage_token_purged_at TEXT",
	},
	// gpu_assignment: the JSON array (model.GPUAssignment) of the GPU devices
	// CheckoutTask gave a service checked out by a gpu_share worker row;
	// written at checkout, kept when the task ends, counted only while
	// RUNNING (NULL = none). Read in Go only, never parsed by SQL.
	{
		table:    "tasks",
		column:   "gpu_assignment",
		alterSQL: "ALTER TABLE tasks ADD COLUMN gpu_assignment TEXT",
	},
	// gpu_share = 1 for a service-mode worker whose registration declared
	// GPU sharing and passed the server's checks: the server assigns the
	// devices of its GPU services, by declared memory.
	{
		table:    "workers",
		column:   "gpu_share",
		alterSQL: "ALTER TABLE workers ADD COLUMN gpu_share INTEGER NOT NULL DEFAULT 0",
	},
	// host_tools: whether the worker runs tools without a container on its
	// host (1/0); NULL = not reported (an older worker), treated as 1.
	{
		table:    "workers",
		column:   "host_tools",
		alterSQL: "ALTER TABLE workers ADD COLUMN host_tools INTEGER",
	},
	// artifact_fetch: whether the worker can fetch a container image stored
	// as a Shock node (1/0); NULL = not reported (an older worker), which
	// cannot. shock_hosts: the JSON list of the normalised Shock hosts it may
	// fetch from; NULL = not reported. CheckoutTask offers a task with a
	// Shock image (runtime_hints.image) only to a worker with
	// artifact_fetch = 1 whose shock_hosts list the image's host.
	{
		table:    "workers",
		column:   "artifact_fetch",
		alterSQL: "ALTER TABLE workers ADD COLUMN artifact_fetch INTEGER",
	},
	{
		table:    "workers",
		column:   "shock_hosts",
		alterSQL: "ALTER TABLE workers ADD COLUMN shock_hosts TEXT",
	},
	// artifact_formats: the JSON list of the artifact formats the worker can
	// fetch from Shock ("sif", "squashfs", ...); NULL = not reported, which
	// counts as ["sif"] with artifact_fetch = 1 (model.Worker.
	// EffectiveArtifactFormats). CheckoutTask offers a task with a fetch
	// dataset (runtime_hints.needs_squashfs) only to a worker whose formats
	// include squashfs.
	{
		table:    "workers",
		column:   "artifact_formats",
		alterSQL: "ALTER TABLE workers ADD COLUMN artifact_formats TEXT",
	},
	// route_labels / exclusive_labels: the JSON lists (sorted) of the worker
	// labels a worker registered (--label, --exclusive-label); NULL = none.
	// CheckoutTask offers a worker only the tasks whose runtime_hints.labels
	// is one of model.AcceptedSets(route, exclusive): a worker without labels
	// only tasks without labels, an exclusive worker only tasks that require
	// its exclusive labels. Never set on a service-mode row.
	{
		table:    "workers",
		column:   "route_labels",
		alterSQL: "ALTER TABLE workers ADD COLUMN route_labels TEXT",
	},
	{
		table:    "workers",
		column:   "exclusive_labels",
		alterSQL: "ALTER TABLE workers ADD COLUMN exclusive_labels TEXT",
	},
	// paused = 1 while a server admin has paused the worker (#458):
	// CheckoutTask hands it nothing. paused_by / paused_at: who and when.
	// Written by SetWorkerPaused only (0 at insert, kept by every other
	// write). Not a worker state: heartbeats and the reaper rewrite that.
	{
		table:    "workers",
		column:   "paused",
		alterSQL: "ALTER TABLE workers ADD COLUMN paused INTEGER NOT NULL DEFAULT 0",
	},
	{
		table:    "workers",
		column:   "paused_by",
		alterSQL: "ALTER TABLE workers ADD COLUMN paused_by TEXT NOT NULL DEFAULT ''",
	},
	{
		table:    "workers",
		column:   "paused_at",
		alterSQL: "ALTER TABLE workers ADD COLUMN paused_at TEXT",
	},
	// Queue order (#419). submissions.priority: the admin-set queue priority
	// of a top-level submission (-100..100), copied to every submission of
	// its tree. root_submission_id: the top-level ancestor (the row's own id
	// for a top-level submission), written at insert. On tasks, copied at
	// insert and kept by every other write except SetSubmissionPriority:
	// submission_priority (the root's priority) and root_created_at (the
	// root's created_at), the leading keys of the worker queue order.
	// '' = not yet backfilled (migrate fills them).
	{
		table:    "submissions",
		column:   "priority",
		alterSQL: "ALTER TABLE submissions ADD COLUMN priority INTEGER NOT NULL DEFAULT 0",
	},
	{
		table:    "submissions",
		column:   "root_submission_id",
		alterSQL: "ALTER TABLE submissions ADD COLUMN root_submission_id TEXT NOT NULL DEFAULT ''",
		indexSQL: "CREATE INDEX IF NOT EXISTS idx_submissions_root ON submissions(root_submission_id)",
	},
	{
		table:    "tasks",
		column:   "submission_priority",
		alterSQL: "ALTER TABLE tasks ADD COLUMN submission_priority INTEGER NOT NULL DEFAULT 0",
	},
	{
		table:    "tasks",
		column:   "root_created_at",
		alterSQL: "ALTER TABLE tasks ADD COLUMN root_created_at TEXT NOT NULL DEFAULT ''",
		indexSQL: "CREATE INDEX IF NOT EXISTS idx_tasks_queue ON tasks(state, executor_type, submission_priority DESC, priority DESC, root_created_at, created_at)",
	},
}

// migrate executes all schema DDL statements, alter migrations, and post-migration indexes.
// Every schema statement passes through the dialect's ddl.
func migrate(ctx context.Context, db *sqlDB) error {
	d := db.d
	for _, stmt := range schema {
		if _, err := db.ExecContext(ctx, d.ddl(stmt)); err != nil {
			return err
		}
	}

	// #201: existing databases may still carry the old UNIQUE index on
	// workflows.content_hash. Drop it unconditionally (idempotent via IF
	// EXISTS) before the alterStatements loop below recreates it
	// non-unique — a UNIQUE constraint here blocks both `register --force`
	// and PUT-publishes-new-version from ever inserting a row whose hash
	// happens to match an existing row.
	if _, err := db.ExecContext(ctx, d.ddl(`DROP INDEX IF EXISTS idx_workflows_content_hash`)); err != nil {
		return err
	}

	// Execute ALTER TABLE statements idempotently.
	for _, alter := range alterStatements {
		if err := addColumnIfNotExists(ctx, db, alter.table, alter.column, alter.alterSQL); err != nil {
			return err
		}
		if alter.indexSQL != "" {
			if _, err := db.ExecContext(ctx, d.ddl(alter.indexSQL)); err != nil {
				return err
			}
		}
	}

	// Backfill tasks.is_service for worker tasks whose hints carry a
	// non-null service member but whose row says otherwise (stored before
	// insertTask derived the column). Idempotent: it runs at every start-up
	// and only ever sets 0 -> 1. jsonText is NULL for an absent member and
	// for JSON null; the jsonValid guard keeps empty or malformed hints out.
	if _, err := db.ExecContext(ctx,
		`UPDATE tasks SET is_service = 1
		 WHERE is_service = 0 AND executor_type = 'worker'
		   AND (CASE WHEN `+d.jsonValid("runtime_hints")+` THEN `+d.jsonText("runtime_hints", "service")+` END) IS NOT NULL`); err != nil {
		return fmt.Errorf("backfill tasks.is_service: %w", err)
	}

	// Sessions are keyed by a hash of the session id (hex, never starting
	// with "sess") and hold an encrypted token. Rows of the earlier form
	// (the id itself as key, the token in plaintext) are deleted: their
	// users log in again. Idempotent: no row of the current form matches.
	if _, err := db.ExecContext(ctx, `DELETE FROM sessions WHERE id LIKE 'sess%'`); err != nil {
		return fmt.Errorf("delete sessions of the earlier form: %w", err)
	}

	if err := backfillQueueOrder(ctx, db); err != nil {
		return err
	}

	// Label vocabulary table.
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS label_vocabulary (
			id          TEXT PRIMARY KEY,
			key         TEXT NOT NULL,
			value       TEXT NOT NULL,
			description TEXT NOT NULL DEFAULT '',
			color       TEXT NOT NULL DEFAULT '',
			created_at  TEXT NOT NULL,
			UNIQUE(key, value)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_label_vocab_key ON label_vocabulary(key)`,
	} {
		if _, err := db.ExecContext(ctx, d.ddl(stmt)); err != nil {
			return err
		}
	}

	return nil
}

// backfillQueueOrder fills the queue order columns (#419) of rows written
// before they existed, or by an older server after a downgrade. Idempotent:
// it runs at every start-up and only touches rows still empty.
//
// Submissions: a top-level row is its own root; a child takes its parent's
// root through the parent task (one nesting level per pass; a child whose
// parent task or submission is gone becomes its own root); a child's
// priority is its root's. Tasks: the priority of their submission and the
// created_at of its root, else (submission gone) their own created_at.
func backfillQueueOrder(ctx context.Context, db *sqlDB) error {
	if _, err := db.ExecContext(ctx,
		`UPDATE submissions SET root_submission_id = id
		 WHERE root_submission_id = '' AND COALESCE(parent_task_id, '') = ''`); err != nil {
		return fmt.Errorf("backfill submissions.root_submission_id: %w", err)
	}
	parentRoot := `(SELECT p.root_submission_id FROM tasks pt JOIN submissions p ON p.id = pt.submission_id
	                 WHERE pt.id = submissions.parent_task_id AND p.root_submission_id != '')`
	for {
		res, err := db.ExecContext(ctx,
			`UPDATE submissions SET root_submission_id = `+parentRoot+`
			 WHERE root_submission_id = '' AND `+parentRoot+` IS NOT NULL`)
		if err != nil {
			return fmt.Errorf("backfill child submissions.root_submission_id: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return fmt.Errorf("backfill child submissions.root_submission_id: %w", err)
		} else if n == 0 {
			break
		}
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE submissions SET root_submission_id = id WHERE root_submission_id = ''`); err != nil {
		return fmt.Errorf("backfill orphan submissions.root_submission_id: %w", err)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE submissions SET priority = (SELECT r.priority FROM submissions r WHERE r.id = submissions.root_submission_id)
		 WHERE root_submission_id != id
		   AND priority != (SELECT r.priority FROM submissions r WHERE r.id = submissions.root_submission_id)`); err != nil {
		return fmt.Errorf("backfill child submissions.priority: %w", err)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE tasks SET
		   submission_priority = COALESCE((SELECT sb.priority FROM submissions sb WHERE sb.id = tasks.submission_id), 0),
		   root_created_at = COALESCE((SELECT r.created_at FROM submissions sb JOIN submissions r ON r.id = sb.root_submission_id
		                               WHERE sb.id = tasks.submission_id), tasks.created_at)
		 WHERE root_created_at = ''`); err != nil {
		return fmt.Errorf("backfill tasks queue order: %w", err)
	}
	return nil
}

// addColumnIfNotExists adds a column to a table if it doesn't already exist.
// alterSQL passes through the dialect's ddl.
func addColumnIfNotExists(ctx context.Context, db *sqlDB, table, column, alterSQL string) error {
	exists, err := db.d.columnExists(ctx, db, table, column)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}

	// Column doesn't exist, add it.
	_, err = db.ExecContext(ctx, db.d.ddl(alterSQL))
	return err
}
