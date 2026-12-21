package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/me/gowe/pkg/model"
)

// A service-mode worker restarted while its model servers keep running
// registers again under its worker id and takes its row up again
// (ResumeServiceWorker), then asks which services the server holds it
// responsible for (RunningServicesForWorker).

// ServiceWorkerResumeOutcome is what ResumeServiceWorker did.
type ServiceWorkerResumeOutcome int

const (
	// ResumeOutcomeNoMatch: no row matched (gone, or no longer a
	// service-mode row with that name, group, host id and key); nothing
	// changed.
	ResumeOutcomeNoMatch ServiceWorkerResumeOutcome = iota
	// ResumeOutcomeRefusedGPUs: the row holds a RUNNING service with
	// charged_gpus > 0 and the registration's GPU inventory lacks a GPU UUID
	// of the stored one; nothing changed.
	ResumeOutcomeRefusedGPUs
	// ResumeOutcomeResumed: the row was updated in place.
	ResumeOutcomeResumed
)

// ServiceWorkerResume is the result of ResumeServiceWorker. Only Outcome is
// set unless Outcome is ResumeOutcomeResumed.
type ServiceWorkerResume struct {
	Outcome ServiceWorkerResumeOutcome
	// WasOnline: the row's state was online before the resume.
	WasOnline bool
	// RunningServices is the number of RUNNING service tasks of the row.
	RunningServices int
	// ChargedGPUs is the sum of their charged_gpus (NULL counts as 0).
	ChargedGPUs int64
}

// ResumeServiceWorker implements Store. In one transaction (both backends
// run on one connection, so nothing interleaves, a checkout included) it
// reads the worker row w.ID, only while it is a service-mode row whose name,
// group and host_id are w's, whose host_id is not empty and whose key_id is
// expectedKeyID (” for a keyless row); none: ResumeOutcomeNoMatch. When the
// row has a RUNNING service task with charged_gpus > 0, every GPU UUID of
// the row's stored inventory must be in w.GPUs (overlappingServiceGPUs
// protects those GPUs through the stored inventory), else
// ResumeOutcomeRefusedGPUs. Then it updates the row in place with w's
// registration values (hostname, state, runtime, labels, last_seen, GPU
// fields and inventory, datasets, version, key_id, capacities, slots, cgroup
// flags, default task charges, peer_addr, incarnation: NULL when w's is
// empty, gpu_share, host_tools, artifact_fetch, shock_hosts, artifact_formats;
// route_labels and exclusive_labels NULL: a service-mode row has no labels), repeating the row conditions in the UPDATE's WHERE clause; clears
// service_lost_at of the row's RUNNING service tasks (as TouchWorker does)
// and counts them. service_missing_at is kept: only a heartbeat that lists
// the service clears it, so restarts cannot keep a dead service RUNNING. It
// never changes name, group, host_id, service_mode, registered_at,
// current_task or the stored usage, and no task state or charge. The result
// is never nil when err is nil.
func (s *SQLStore) ResumeServiceWorker(ctx context.Context, w *model.Worker, expectedKeyID string) (*ServiceWorkerResume, error) {
	s.logger.Debug("sql", "op", "resume_service_worker", "table", "workers", "id", w.ID)
	noMatch := &ServiceWorkerResume{Outcome: ResumeOutcomeNoMatch}
	if w.HostID == "" {
		return noMatch, nil
	}

	labelsJSON, err := json.Marshal(w.Labels)
	if err != nil {
		return nil, fmt.Errorf("resume worker: marshal labels: %w", err)
	}
	datasetsJSON, err := json.Marshal(w.Datasets)
	if err != nil {
		return nil, fmt.Errorf("resume worker: marshal datasets: %w", err)
	}
	gpusJSON, err := nullableGPUsJSON(w.GPUs)
	if err != nil {
		return nil, fmt.Errorf("resume worker: %w", err)
	}
	gpuEnabled := 0
	if w.GPUEnabled {
		gpuEnabled = 1
	}
	gpuShare := 0
	if w.GPUShare {
		gpuShare = 1
	}
	shockHostsJSON, err := nullableStringsJSON(w.ShockHosts)
	if err != nil {
		return nil, fmt.Errorf("resume worker: %w", err)
	}
	formatsJSON, err := nullableStringsJSON(w.ArtifactFormats)
	if err != nil {
		return nil, fmt.Errorf("resume worker: %w", err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("resume worker: begin tx: %w", err)
	}
	defer tx.Rollback()

	// The row conditions, shared by the read and the UPDATE. key_id is NOT
	// NULL DEFAULT '' (keyless rows hold ''); the COALESCE keeps a NULL, should
	// one ever be written, equal to '' on SQLite and PostgreSQL alike.
	const rowCond = `id=? AND service_mode = 1 AND name=? AND worker_group=? AND host_id=? AND host_id != ''
		   AND COALESCE(key_id, '') = ?`
	rowArgs := []any{w.ID, w.Name, w.Group, w.HostID, expectedKeyID}

	var storedGPUs sql.NullString
	var storedState string
	err = tx.QueryRowContext(ctx, `SELECT gpus, state FROM workers WHERE `+rowCond, rowArgs...).
		Scan(&storedGPUs, &storedState)
	if errors.Is(err, sql.ErrNoRows) {
		return noMatch, nil
	}
	if err != nil {
		return nil, fmt.Errorf("resume worker %s: read row: %w", w.ID, err)
	}

	// The GPUs of charged RUNNING services stay protected only through the
	// stored inventory (overlappingServiceGPUs): a resume may not drop any of
	// its GPU UUIDs while such a service runs.
	var charged int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM tasks
		 WHERE state = 'RUNNING' AND executor_type = 'worker' AND is_service = 1 AND external_id = ?
		   AND charged_gpus > 0`, w.ID).Scan(&charged); err != nil {
		return nil, fmt.Errorf("resume worker %s: count charged services: %w", w.ID, err)
	}
	if charged > 0 && storedGPUs.Valid && storedGPUs.String != "" {
		var stored []model.GPUInfo
		if err := json.Unmarshal([]byte(storedGPUs.String), &stored); err != nil {
			return nil, fmt.Errorf("resume worker %s: decode stored gpus: %w", w.ID, err)
		}
		offered := make(map[string]bool, len(w.GPUs))
		for _, g := range w.GPUs {
			offered[g.UUID] = true
		}
		for _, g := range stored {
			if g.UUID != "" && !offered[g.UUID] {
				return &ServiceWorkerResume{Outcome: ResumeOutcomeRefusedGPUs}, nil
			}
		}
	}

	res, err := tx.ExecContext(ctx,
		`UPDATE workers SET hostname=?, state=?, runtime=?, labels=?, last_seen=?, gpu_enabled=?, gpu_device=?,
		     datasets=?, version=?, key_id=?, max_cpus=?, max_mem_mb=?, host_cpus=?, host_mem_mb=?, slots=?,
		     cgroup_cpu=?, cgroup_memory=?, gpus=?, default_task_cores=?, default_task_ram_mb=?, peer_addr=?,
		     incarnation=?, gpu_share=?, host_tools=?, artifact_fetch=?, shock_hosts=?, artifact_formats=?,
		     route_labels=NULL, exclusive_labels=NULL
		 WHERE `+rowCond,
		append([]any{
			w.Hostname, string(w.State), string(w.Runtime), string(labelsJSON), formatTime(w.LastSeen),
			gpuEnabled, w.GPUDevice, string(datasetsJSON), w.Version, w.KeyID,
			nullableInt(w.MaxCPUs), nullableInt(w.MaxMemMB),
			nullableInt(w.HostCPUs), nullableInt(w.HostMemMB), nullableInt(w.Slots),
			nullableBool(w.CgroupCPU), nullableBool(w.CgroupMemory), gpusJSON,
			nullableInt(w.DefaultTaskCores), nullableInt(w.DefaultTaskRamMB), w.PeerAddr,
			nullableText(w.Incarnation), gpuShare, nullableBool(w.HostTools),
			nullableBool(w.ArtifactFetch), shockHostsJSON, formatsJSON,
		}, rowArgs...)...,
	)
	if err != nil {
		return nil, fmt.Errorf("resume worker %s: %w", w.ID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("resume worker %s: rows affected: %w", w.ID, err)
	}
	if n == 0 {
		return noMatch, nil
	}

	// The worker has been seen again: its services are no longer lost. A
	// pending omission (service_missing_at) stays: the worker's heartbeat
	// that lists the service clears it.
	if _, err := tx.ExecContext(ctx, clearLostServicesSQL, w.ID); err != nil {
		return nil, fmt.Errorf("resume worker %s: clear lost services: %w", w.ID, err)
	}

	out := ServiceWorkerResume{
		Outcome:   ResumeOutcomeResumed,
		WasOnline: storedState == string(model.WorkerStateOnline),
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*), CAST(COALESCE(SUM(charged_gpus), 0) AS BIGINT) FROM tasks
		 WHERE state = 'RUNNING' AND executor_type = 'worker' AND is_service = 1 AND external_id = ?`, w.ID).
		Scan(&out.RunningServices, &out.ChargedGPUs); err != nil {
		return nil, fmt.Errorf("resume worker %s: count running services: %w", w.ID, err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("resume worker %s: commit: %w", w.ID, err)
	}
	return &out, nil
}

// RunningServicesForWorker implements Store. It reads, in one transaction,
// the RUNNING service tasks of workerID (state RUNNING, executor worker,
// is_service, external_id = workerID: the tasks CancelledTasksForWorker
// looks at by worker), oldest start first, at most limit of them, and which
// of them have a live submission (a submission row that exists and is not
// COMPLETED, FAILED or CANCELLED: the opposite of CancelledTasksForWorker's
// ended-or-missing test). Each task is returned with its secrets scrubbed
// (RuntimeHints.ScrubSecrets) and its HTTP headers dropped. A row that
// cannot be decoded is skipped (logged), as in every task list.
func (s *SQLStore) RunningServicesForWorker(ctx context.Context, workerID string, limit int) ([]model.AssignedService, error) {
	s.logger.Debug("sql", "op", "running_services_for_worker", "worker_id", workerID, "limit", limit)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("running services: begin tx: %w", err)
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx,
		`SELECT `+taskColumns+` FROM tasks
		 WHERE state = 'RUNNING' AND executor_type = 'worker' AND is_service = 1 AND external_id = ?
		 ORDER BY started_at, id LIMIT ?`, workerID, limit)
	if err != nil {
		return nil, fmt.Errorf("running services: query: %w", err)
	}
	tasks, err := s.scanTasks(rows)
	rows.Close()
	if err != nil {
		return nil, fmt.Errorf("running services: scan: %w", err)
	}
	if len(tasks) == 0 {
		return nil, nil
	}

	live := make(map[string]bool, len(tasks))
	rows, err = tx.QueryContext(ctx,
		`SELECT t.id FROM tasks t
		 JOIN submissions s ON t.submission_id = s.id
		 WHERE t.state = 'RUNNING' AND t.executor_type = 'worker' AND t.is_service = 1 AND t.external_id = ?
		   AND s.state NOT IN ('CANCELLED', 'FAILED', 'COMPLETED')`, workerID)
	if err != nil {
		return nil, fmt.Errorf("running services: query submissions: %w", err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("running services: scan submissions: %w", err)
		}
		live[id] = true
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("running services: submissions: %w", err)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("running services: submissions: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("running services: commit: %w", err)
	}

	out := make([]model.AssignedService, 0, len(tasks))
	for _, tk := range tasks {
		if h := tk.RuntimeHints; h != nil {
			h.ScrubSecrets()
			if h.StagerOverrides != nil {
				h.StagerOverrides.HTTPHeaders = nil
			}
		}
		out = append(out, model.AssignedService{
			Task:           tk,
			StopRequested:  tk.ServiceStopRequestedAt != nil,
			SubmissionLive: live[tk.ID],
		})
	}
	return out, nil
}
