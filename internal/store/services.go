package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/me/gowe/pkg/model"
)

// A service task (tasks.is_service = 1, a task created with
// RuntimeHints.Service) is never put back in the queue: no requeue path
// matches it, a worker that holds a RUNNING one is not deleted, and a live
// worker whose heartbeats (with running_tasks) omit it twice, the second
// time after the grace window, gets it marked FAILED (ReconcileWorkerTasks).

// ErrWorkerHasServices is matched (errors.Is) by the *WorkerServicesError
// a worker deletion returns when the worker still holds RUNNING service
// tasks.
var ErrWorkerHasServices = errors.New("worker still holds running services")

// WorkerServicesError refuses deleting worker WorkerID: it still holds Count
// RUNNING service tasks. Its message is meant for the caller (HTTP 409).
type WorkerServicesError struct {
	WorkerID string
	Count    int
}

func (e *WorkerServicesError) Error() string {
	return fmt.Sprintf("worker still holds %d running service(s); cancel their submissions, or force-release them if the worker is gone", e.Count)
}

// Is reports whether target is ErrWorkerHasServices.
func (e *WorkerServicesError) Is(target error) bool { return target == ErrWorkerHasServices }

// ErrServiceNotWorker refuses storing a service task (RuntimeHints.Service)
// whose executor is not the worker executor (insertTask).
var ErrServiceNotWorker = errors.New("a service task runs only on the worker executor")

// ErrServiceNotReset refuses blanking a service task for another attempt
// (ArchiveAndResetTask): a service is never re-run.
var ErrServiceNotReset = errors.New("a service task is not reset for another attempt")

// ErrServiceSubmissionGone refuses storing a service task (insertTask)
// whose submission row does not exist or is in a terminal state: a delete or
// cancel committed after the scheduler read the submission, and nothing
// could ever stop or release such a task.
var ErrServiceSubmissionGone = errors.New("the service task's submission no longer exists or has ended")

// checkServiceSubmissionLive returns ErrServiceSubmissionGone (wrapped) when
// submission submissionID does not exist or is terminal, read on q (the
// transaction of the insert that follows).
func checkServiceSubmissionLive(ctx context.Context, q queryer, submissionID string) error {
	var state string
	err := q.QueryRowContext(ctx, `SELECT state FROM submissions WHERE id = ?`, submissionID).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("submission %s: %w", submissionID, ErrServiceSubmissionGone)
	}
	if err != nil {
		return fmt.Errorf("read submission %s: %w", submissionID, err)
	}
	if model.SubmissionState(state).IsTerminal() {
		return fmt.Errorf("submission %s is %s: %w", submissionID, state, ErrServiceSubmissionGone)
	}
	return nil
}

// overlappingServiceGPUs is CheckoutTask's GPU host term for worker workerID
// on host hostID with GPU inventory inventory (non-empty): the sum of the
// charged_gpus of RUNNING service tasks held by OTHER worker rows of the same
// host_id, online or offline, whose stored GPU inventory shares at least one
// GPU UUID with inventory. It runs on tx, CheckoutTask's transaction. A row
// whose inventory cannot be decoded shares nothing.
func (s *SQLStore) overlappingServiceGPUs(ctx context.Context, tx *sqlTx, workerID, hostID string, inventory []model.GPUInfo) (int64, error) {
	mine := make(map[string]bool, len(inventory))
	for _, g := range inventory {
		if g.UUID != "" {
			mine[g.UUID] = true
		}
	}
	if len(mine) == 0 {
		return 0, nil
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT w.id, w.gpus, t.charged_gpus FROM tasks t JOIN workers w ON w.id = t.external_id
		 WHERE t.state = 'RUNNING' AND t.executor_type = 'worker' AND t.is_service = 1
		   AND t.external_id != ? AND w.host_id = ? AND t.charged_gpus > 0`, workerID, hostID)
	if err != nil {
		return 0, fmt.Errorf("sum overlapping service GPUs: %w", err)
	}
	defer rows.Close()
	var sum int64
	for rows.Next() {
		var otherID string
		var gpusJSON sql.NullString
		var charged int64
		if err := rows.Scan(&otherID, &gpusJSON, &charged); err != nil {
			return 0, fmt.Errorf("sum overlapping service GPUs: scan: %w", err)
		}
		if !gpusJSON.Valid || gpusJSON.String == "" {
			continue
		}
		var theirs []model.GPUInfo
		if err := json.Unmarshal([]byte(gpusJSON.String), &theirs); err != nil {
			s.logger.Warn("sql", "op", "checkout_task_parse_other_worker_gpus", "worker_id", otherID, "error", err)
			continue
		}
		for _, g := range theirs {
			if mine[g.UUID] {
				sum += charged
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("sum overlapping service GPUs: %w", err)
	}
	return sum, nil
}

// GPU sharing (CheckoutTask, gpu_share worker rows only). On a share row
// the server knows the device of every service it starts, so it accounts
// per GPU UUID instead of by count: each device is either held whole by one
// service (exclusive) or holds shares whose declared memory (plus
// model.GPUShareReserveMB, once per device) fits its total memory.

// gpuShareUsageMaxAge is how old a worker's reported GPU usage
// (workers.host_usage_at) may be for CheckoutTask to use it: a share is not
// placed on a device whose reported free memory (total - used) is below the
// share's declared memory.
const gpuShareUsageMaxAge = 2 * time.Minute

// gpuDevice is one GPU of a share row's inventory as gpuDeviceUsage found it.
type gpuDevice struct {
	uuid      string
	totalMB   int64
	exclusive bool  // held whole by a RUNNING service, or its holder is unknown
	sharedMB  int64 // declared memory of the RUNNING shares on it
	shares    int   // number of RUNNING shares on it
	usedMB    int64 // fresh reported memory use; -1 = none
}

// free is the memory still available to shares.
func (d *gpuDevice) free() int64 { return d.totalMB - model.GPUShareReserveMB - d.sharedMB }

// shareFree is free, bounded by the fresh reported free memory minus the
// reserve (total - reserve - used) when there is one: memory held by a
// process GoWe did not start. It is a min, never a sum, so it is optimistic
// by design: device-level usage cannot tell a declared share that has not
// loaded yet from memory of a foreign process, so while a placed share is
// still loading, foreign memory hidden behind it is not seen and a new
// share can still be placed on a device that will not hold it. The worker's
// start check (free memory right before launch) is the guard for that case.
func (d *gpuDevice) shareFree() int64 {
	f := d.free()
	if d.usedMB >= 0 {
		if r := d.totalMB - model.GPUShareReserveMB - d.usedMB; r < f {
			f = r
		}
	}
	return f
}

// shareable: the device may take a share. A device that reports no total
// memory (or one not above the reserve) is never shared.
func (d *gpuDevice) shareable() bool { return !d.exclusive && d.totalMB > model.GPUShareReserveMB }

// whole: the device may be given whole.
func (d *gpuDevice) whole() bool { return !d.exclusive && d.shares == 0 }

// gpuDevicePlan is the per-device usage of a share row, in inventory order.
type gpuDevicePlan struct {
	devs []*gpuDevice
}

// assign returns the devices a task needing k GPUs, memMB MiB on each (0 =
// whole devices), gets on this row: nil when k <= 0 (no GPUs) and when it
// does not fit. Whole devices are the first k free ones in inventory order
// (the worker's own order); shares go to the devices that already hold a
// share first (packing, so empty devices stay free for whole-GPU services),
// then to the tightest fit, then in inventory order.
func (p *gpuDevicePlan) assign(k int, memMB int64) []model.GPUAssignment {
	return p.place(k, memMB, false)
}

// place is assign with the service's placement: with spread
// (gowe:Execution.gpu_placement: spread) shares go to the devices without a
// share first, then to those with the fewest shares, then to the most free
// memory, then in inventory order. The devices that fit are the same in
// both modes, so spread changes only which ones are taken, never whether
// the task fits.
func (p *gpuDevicePlan) place(k int, memMB int64, spread bool) []model.GPUAssignment {
	if k <= 0 {
		return nil
	}
	var picked []*gpuDevice
	if memMB <= 0 {
		for _, d := range p.devs {
			if d.whole() {
				picked = append(picked, d)
			}
		}
	} else {
		for _, d := range p.devs {
			if d.shareable() && d.shareFree() >= memMB {
				picked = append(picked, d)
			}
		}
		sort.SliceStable(picked, func(i, j int) bool {
			a, b := picked[i], picked[j]
			if spread {
				if a.shares != b.shares {
					return a.shares < b.shares
				}
				return a.shareFree() > b.shareFree()
			}
			if (a.shares > 0) != (b.shares > 0) {
				return a.shares > 0
			}
			return a.shareFree() < b.shareFree()
		})
	}
	if len(picked) < k {
		return nil
	}
	out := make([]model.GPUAssignment, k)
	for i, d := range picked[:k] {
		out[i] = model.GPUAssignment{UUID: d.uuid}
		if memMB > 0 {
			out[i].MemMB = memMB
		}
	}
	return out
}

// sqlFreeGate is CheckoutTask's free-capacity gate of a share row in SQL,
// for the task expressions gpuRequest (devices) and gpuMem (MiB per device):
// a task needing no GPU passes; a whole-GPU task when its devices are at
// most the number of whole devices; a shared task of k devices when the
// k-th largest shareFree among the shareable devices is at least its
// memory, which is exactly when assign finds k devices. The figures are
// server-computed integers inlined as literals (no binds).
func (p *gpuDevicePlan) sqlFreeGate(gpuRequest, gpuMem string) string {
	whole := 0
	var frees []int64
	for _, d := range p.devs {
		if d.whole() {
			whole++
		}
		if d.shareable() {
			frees = append(frees, d.shareFree())
		}
	}
	sort.Slice(frees, func(i, j int) bool { return frees[i] > frees[j] })
	kth := "-1"
	if len(frees) > 0 {
		var b strings.Builder
		b.WriteString("CASE " + gpuRequest)
		for i, f := range frees {
			fmt.Fprintf(&b, " WHEN %d THEN %d", i+1, f)
		}
		b.WriteString(" ELSE -1 END")
		kth = b.String()
	}
	return fmt.Sprintf(`
		   AND (%[1]s = 0
		        OR (%[2]s = 0 AND %[1]s <= %[3]d)
		        OR (%[2]s > 0 AND %[2]s <= %[4]s))`, gpuRequest, gpuMem, whole, kth)
}

// uniqueNonEmptyUUIDs reports whether every GPU of inventory (non-empty)
// has a UUID and no UUID appears twice.
func uniqueNonEmptyUUIDs(inventory []model.GPUInfo) bool {
	if len(inventory) == 0 {
		return false
	}
	seen := make(map[string]bool, len(inventory))
	for _, g := range inventory {
		if g.UUID == "" || seen[g.UUID] {
			return false
		}
		seen[g.UUID] = true
	}
	return true
}

// gpuDeviceUsage is the per-device usage of share row workerID on host
// hostID (non-empty) with GPU inventory inventory (unique non-empty UUIDs),
// read on tx, CheckoutTask's transaction. It looks at the RUNNING service
// tasks of this row and of every other row of the same host, online or
// offline (as overlappingServiceGPUs), plus those with a gpu_assignment
// whose worker row no longer exists, that hold GPUs:
//   - a task with a gpu_assignment holds exactly its devices: whole (mem_mb
//     0, exclusive) or a share of mem_mb;
//   - any other (checked out before the upgrade, or by a row without
//     gpu_share) holds whole the devices its worker last reported for it
//     (service_status gpus) when that list names charged_gpus distinct
//     devices of its row's inventory; else every device of its row's
//     inventory, as nothing tells which of them it has.
//
// A row whose inventory cannot be decoded shares nothing, with a WARN.
// The row's reported GPU usage, when younger than gpuShareUsageMaxAge, bounds
// what shares may still take (gpuDevice.shareFree, which also keeps the
// reserve on the reported side and explains why the bound is optimistic).
func (s *SQLStore) gpuDeviceUsage(ctx context.Context, tx *sqlTx, workerID, hostID string, inventory []model.GPUInfo) (*gpuDevicePlan, error) {
	plan := &gpuDevicePlan{}
	byUUID := make(map[string]*gpuDevice, len(inventory))
	for _, g := range inventory {
		d := &gpuDevice{uuid: g.UUID, totalMB: g.MemTotalMB, usedMB: -1}
		plan.devs = append(plan.devs, d)
		byUUID[g.UUID] = d
	}

	// A task whose worker row is gone (removed while it ran) is kept by the
	// LEFT JOIN when it has an assignment: that names the UUIDs itself, and a
	// UUID is one physical device whatever host row reported it. Without an
	// assignment such a task is skipped below (no inventory to close), as
	// overlappingServiceGPUs does.
	rows, err := tx.QueryContext(ctx,
		`SELECT t.id, t.external_id, t.charged_gpus, t.gpu_assignment, t.service_status, w.gpus
		 FROM tasks t LEFT JOIN workers w ON w.id = t.external_id
		 WHERE t.state = 'RUNNING' AND t.executor_type = 'worker' AND t.is_service = 1
		   AND (t.external_id = ? OR w.host_id = ? OR (w.id IS NULL AND t.gpu_assignment IS NOT NULL))
		   AND (t.gpu_assignment IS NOT NULL OR t.charged_gpus > 0)`, workerID, hostID)
	if err != nil {
		return nil, fmt.Errorf("gpu device usage: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var taskID, otherID string
		var charged sql.NullInt64
		var asgRaw, statusRaw, gpusRaw sql.NullString
		if err := rows.Scan(&taskID, &otherID, &charged, &asgRaw, &statusRaw, &gpusRaw); err != nil {
			return nil, fmt.Errorf("gpu device usage: scan: %w", err)
		}
		if asg := s.decodeGPUAssignment(taskID, asgRaw); len(asg) > 0 {
			for _, a := range asg {
				d := byUUID[a.UUID]
				if d == nil {
					continue
				}
				if a.MemMB <= 0 {
					d.exclusive = true
				} else {
					d.sharedMB += a.MemMB
					d.shares++
				}
			}
			continue
		}
		// Legacy: the server did not record the devices.
		if !gpusRaw.Valid || gpusRaw.String == "" {
			continue
		}
		var theirs []model.GPUInfo
		if err := json.Unmarshal([]byte(gpusRaw.String), &theirs); err != nil {
			s.logger.Warn("sql", "op", "checkout_task_parse_other_worker_gpus", "worker_id", otherID, "error", err)
			continue
		}
		theirSet := make(map[string]bool, len(theirs))
		for _, g := range theirs {
			if g.UUID != "" {
				theirSet[g.UUID] = true
			}
		}
		var reported []string
		if statusRaw.Valid && statusRaw.String != "" {
			var st model.ServiceStatus
			if json.Unmarshal([]byte(statusRaw.String), &st) == nil {
				seen := make(map[string]bool, len(st.GPUs))
				for _, g := range st.GPUs {
					if g.UUID == "" || !theirSet[g.UUID] || seen[g.UUID] {
						reported = nil
						break
					}
					seen[g.UUID] = true
					reported = append(reported, g.UUID)
				}
			}
		}
		if charged.Valid && charged.Int64 > 0 && int64(len(reported)) == charged.Int64 {
			for _, u := range reported {
				if d := byUUID[u]; d != nil {
					d.exclusive = true
				}
			}
			continue
		}
		for _, d := range plan.devs {
			if theirSet[d.uuid] {
				d.exclusive = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("gpu device usage: %w", err)
	}
	rows.Close()

	// The row's own reported GPU usage, only when fresh.
	var usageRaw, usageAtRaw sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT host_usage, host_usage_at FROM workers WHERE id = ?`, workerID).
		Scan(&usageRaw, &usageAtRaw); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("gpu device usage: read usage: %w", err)
	}
	if usageRaw.Valid && usageRaw.String != "" && usageAtRaw.Valid && usageAtRaw.String != "" {
		at, terr := parseTimeOrZero(usageAtRaw.String)
		var u model.WorkerUsage
		if terr == nil && !at.IsZero() && time.Since(at) < gpuShareUsageMaxAge && json.Unmarshal([]byte(usageRaw.String), &u) == nil {
			for _, g := range u.GPUs {
				if d := byUUID[g.UUID]; d != nil && g.MemUsedMB != nil && *g.MemUsedMB >= 0 {
					d.usedMB = *g.MemUsedMB
				}
			}
		}
	}
	return plan, nil
}

// marshalGPUAssignment is the tasks.gpu_assignment value of asg: its JSON
// array, or nil (NULL) for none.
func marshalGPUAssignment(asg []model.GPUAssignment) (*string, error) {
	if len(asg) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(asg)
	if err != nil {
		return nil, fmt.Errorf("marshal gpu_assignment: %w", err)
	}
	doc := string(b)
	return &doc, nil
}

// decodeGPUAssignment decodes a tasks.gpu_assignment value. NULL, an empty
// value and JSON null are none; an undecodable value is logged and none.
func (s *SQLStore) decodeGPUAssignment(taskID string, raw sql.NullString) []model.GPUAssignment {
	if !raw.Valid || raw.String == "" {
		return nil
	}
	var asg []model.GPUAssignment
	if err := json.Unmarshal([]byte(raw.String), &asg); err != nil {
		s.logger.Warn("ignoring an undecodable gpu_assignment", "task_id", taskID, "error", err)
		return nil
	}
	return asg
}

// scanGPUAssignment decodes the tasks.gpu_assignment value raw into
// task.GPUAssignment (decodeGPUAssignment's rules: an undecodable value is
// logged and left nil, it never hides the task).
func (s *SQLStore) scanGPUAssignment(task *model.Task, raw *string) {
	if raw == nil {
		return
	}
	if asg := s.decodeGPUAssignment(task.ID, sql.NullString{String: *raw, Valid: true}); len(asg) > 0 {
		task.GPUAssignment = asg
	}
}

// ClearWorkerGPUShare implements Store: one UPDATE that sets gpu_share to 0
// only where it is 1 (a heartbeat of a worker that no longer shares GPUs,
// e.g. after it was resumed by a server that did not write gpu_share).
func (s *SQLStore) ClearWorkerGPUShare(ctx context.Context, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE workers SET gpu_share = 0 WHERE id = ? AND gpu_share = 1`, id)
	if err != nil {
		return false, fmt.Errorf("clear gpu_share of worker %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("clear gpu_share of worker %s: %w", id, err)
	}
	return n > 0, nil
}

// ServiceMissingStderr is the stderr of a RUNNING service task marked FAILED
// because its live worker's heartbeat no longer lists it.
const ServiceMissingStderr = "service is no longer running on its worker (not in the worker's heartbeat)"

// ServiceStoppedMissingStderr is the stderr of a RUNNING service task with a
// stop request marked SKIPPED because its live worker's heartbeat no longer
// lists it: it stopped as asked.
const ServiceStoppedMissingStderr = "service stopped after a cancel (no longer in the worker's heartbeat)"

// failMissingService ends the RUNNING service task id of workerID with no
// exit code and no retries left: FAILED with ServiceMissingStderr, or, when
// a stop was requested (service_stop_requested_at), SKIPPED with
// ServiceStoppedMissingStderr. The write is a compare-and-set full-row write
// that applies only while the task is still a RUNNING service of workerID
// (state, is_service and external_id in the WHERE clause: a task requeued,
// re-assigned or finished since the read is never overwritten); the FAILED
// write also requires that no stop was requested since the read (the next
// heartbeat then ends it SKIPPED). A task that is no longer a RUNNING service
// of workerID is left alone. It logs once when the write applied.
func (s *SQLStore) failMissingService(ctx context.Context, workerID, id string) error {
	task, err := s.GetTask(ctx, id)
	if err != nil {
		return err
	}
	// The owner is checked by the write itself (external_id in its WHERE
	// clause), which is what makes it safe against a concurrent re-assignment.
	if task == nil || !task.IsService || task.State != model.TaskStateRunning {
		return nil
	}
	stopped := task.ServiceStopRequestedAt != nil
	now := time.Now().UTC()
	task.State = model.TaskStateFailed
	task.Stderr = ServiceMissingStderr
	where := ` WHERE id=? AND state=? AND is_service = 1 AND external_id=? AND service_stop_requested_at IS NULL`
	if stopped {
		task.State = model.TaskStateSkipped
		task.Stderr = ServiceStoppedMissingStderr
		where = ` WHERE id=? AND state=? AND is_service = 1 AND external_id=?`
	}
	task.ExitCode = nil
	task.CompletedAt = &now
	task.MaxRetries = task.RetryCount
	task.RuntimeHints.ScrubSecrets()
	n, err := s.execTaskUpdate(ctx, s.db, task, where,
		task.ID, string(model.TaskStateRunning), workerID)
	if err != nil {
		return fmt.Errorf("fail missing service %s: %w", id, err)
	}
	switch {
	case n > 0 && stopped:
		s.logger.Info("service task stopped after a cancel: no longer running on its worker (not in the worker's heartbeat)",
			"task_id", id, "worker_id", workerID, "submission_id", task.SubmissionID)
	case n > 0:
		s.logger.Warn("service task failed: no longer running on its worker (not in the worker's heartbeat)",
			"task_id", id, "worker_id", workerID, "submission_id", task.SubmissionID)
	}
	return nil
}

// ErrSubmissionHasRunningService refuses deleting a submission (or one with
// a descendant child submission) that has a RUNNING service task: its worker
// would never be told to stop it and its charges would vanish. Its message is
// meant for the caller (HTTP 409).
var ErrSubmissionHasRunningService = errors.New("submission has a running service; cancel it and wait until it has stopped, or force-release it")

// DeleteRefusedServiceStopping is the 409 message of a submission delete
// that DeleteSubmission refused (ErrSubmissionHasRunningService) after the
// delete handler had already cancelled its steps and tasks (a service was
// checked out after the handler's own check): the handler then completes the
// cancel, so the submission is CANCELLED and its service is asked to stop.
const DeleteRefusedServiceStopping = "submission has a running service, so it was not deleted: it was cancelled and its service is stopping; delete it once the service has stopped"

// DeleteRefusedMessage is the 409 message of such a refused delete, built
// from the state of the submission as re-read after the handler's cancel
// sequence: DeleteRefusedServiceStopping when it is CANCELLED; otherwise (the
// scheduler, say, ended it first, so the cancel did not apply) a message
// naming its real state.
func DeleteRefusedMessage(state model.SubmissionState) string {
	if state == model.SubmissionStateCancelled {
		return DeleteRefusedServiceStopping
	}
	return fmt.Sprintf("submission has a running service that is being stopped; the submission is %s; delete it again once the service has stopped", state)
}

// CountStoppingServices implements Store.
func (s *SQLStore) CountStoppingServices(ctx context.Context, submissionID string) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM tasks
		 WHERE submission_id = ? AND state = 'RUNNING' AND is_service = 1 AND executor_type = 'worker'
		   AND service_stop_requested_at IS NOT NULL`, submissionID).Scan(&n); err != nil {
		return 0, fmt.Errorf("count stopping services of %s: %w", submissionID, err)
	}
	return n, nil
}

// HasRunningService implements Store.
func (s *SQLStore) HasRunningService(ctx context.Context, submissionID string) (bool, error) {
	return hasRunningService(ctx, s.db, submissionID)
}

// hasRunningService reports, on q (the database or a transaction), whether a
// task of submission id or of any descendant child submission (through the
// parent_task_id of a child pointing at a task of its parent) is a RUNNING
// service. Each row set is read and closed before the next query, so it runs
// on a transaction's single connection too.
func hasRunningService(ctx context.Context, q queryer, id string) (bool, error) {
	visited := map[string]bool{}
	pending := []string{id}
	for len(pending) > 0 {
		subID := pending[0]
		pending = pending[1:]
		if visited[subID] {
			continue
		}
		visited[subID] = true

		var n int
		if err := q.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM tasks WHERE submission_id = ? AND state = 'RUNNING' AND is_service = 1`, subID).
			Scan(&n); err != nil {
			return false, fmt.Errorf("count running services of %s: %w", subID, err)
		}
		if n > 0 {
			return true, nil
		}

		rows, err := q.QueryContext(ctx,
			`SELECT id FROM submissions
			 WHERE parent_task_id IN (SELECT id FROM tasks WHERE submission_id = ?) AND parent_task_id != ''`, subID)
		if err != nil {
			return false, fmt.Errorf("list child submissions of %s: %w", subID, err)
		}
		for rows.Next() {
			var child string
			if err := rows.Scan(&child); err != nil {
				rows.Close()
				return false, fmt.Errorf("list child submissions of %s: scan: %w", subID, err)
			}
			pending = append(pending, child)
		}
		if err := rows.Close(); err != nil {
			return false, fmt.Errorf("list child submissions of %s: %w", subID, err)
		}
		if err := rows.Err(); err != nil {
			return false, fmt.Errorf("list child submissions of %s: %w", subID, err)
		}
	}
	return false, nil
}

// The parts of a service task's stderr ListServices reads for the reason: a
// stderr of at most serviceStderrHead+serviceStderrTail characters whole,
// a longer one only its first serviceStderrHead characters (where the
// worker's one-line message is) and its last serviceStderrTail (where the
// log tail ends).
const (
	serviceStderrHead = 1024
	serviceStderrTail = 4096
)

// ListServices implements Store: one query over the service tasks
// (is_service = 1) with their submission (owner, labels, workflow), the
// workflow's name and the worker's name; LEFT JOINs, so a service whose
// submission, workflow or worker row is gone is still listed (with those
// fields empty), but a service without its submission matches neither an
// Owner nor a Groups filter. Non-terminal tasks only unless
// opts.IncludeEnded; Owner OR Groups when set; every label filter must match
// the submission's labels (labelConditions, the workflows list's rule);
// newest task first (task id descending for equal times), at most opts.Limit
// (clamped) rows.
//
// The service state is the shown one (model.Task.ApplyShownServiceState).
// The reason (model.ServiceReason) is built from the status detail, the exit
// code and stderr, of which only the start and the end are read
// (serviceStderrHead / serviceStderrTail characters, joined by the
// truncation marker when the middle is left out). The task's secret values
// still in its hints (RuntimeHints.SecretValues: what ScrubSecrets removes)
// and the submission's token are masked in it; the hints and the token are
// read only for that and never returned. That masking covers a task that has
// not ended: once a task ends its hints are scrubbed (and a submission's
// token may be purged), so for an ended service the reason relies on the
// redaction its worker applied to the log tail before reporting it. A row
// whose hints cannot be parsed or decrypted, or whose token cannot be
// decrypted, is still listed, without a reason (logged).
//
// A QUEUED service without such a reason gets a wait reason, computed after
// the page is read (serviceWaitReasons): why no worker takes it now, as far
// as the workers of its group tell.
func (s *SQLStore) ListServices(ctx context.Context, opts model.ServiceListOptions) ([]model.ServiceListEntry, error) {
	opts.Clamp()
	s.logger.Debug("sql", "op", "list_services", "include_ended", opts.IncludeEnded, "limit", opts.Limit)

	// Guarded by jsonValid: one row with malformed hints must not fail the
	// whole list (SQLite json_extract errors on it).
	group := `COALESCE(NULLIF(CASE WHEN ` + s.dialect.jsonValid("t.runtime_hints") + ` THEN ` +
		s.dialect.jsonText("t.runtime_hints", "worker_group") + ` END, ''), 'default')`
	where := []string{`t.is_service = 1`}
	var args []any
	if !opts.IncludeEnded {
		where = append(where, `t.state NOT IN (?, ?, ?)`)
		args = append(args, string(model.TaskStateSuccess), string(model.TaskStateFailed), string(model.TaskStateSkipped))
	}
	var who []string
	if opts.Owner != "" {
		who = append(who, `sub.submitted_by = ?`)
		args = append(args, opts.Owner)
	}
	if len(opts.Groups) > 0 {
		marks := make([]string, len(opts.Groups))
		for i, g := range opts.Groups {
			marks[i] = "?"
			args = append(args, g)
		}
		// A group match needs the submission row: a service whose submission
		// is gone is for an unfiltered (admin) list only.
		who = append(who, `(sub.id IS NOT NULL AND `+group+` IN (`+strings.Join(marks, ", ")+`))`)
	}
	if len(who) > 0 {
		where = append(where, `(`+strings.Join(who, " OR ")+`)`)
	}
	lblWhere, lblArgs := s.labelConditions("sub.labels", opts.Labels)
	where = append(where, lblWhere...)
	args = append(args, lblArgs...)
	args = append(args, opts.Limit)

	short := `length(t.stderr) <= ` + strconv.Itoa(serviceStderrHead+serviceStderrTail)
	rows, err := s.db.QueryContext(ctx,
		`SELECT t.id, t.submission_id, t.state, t.external_id, t.created_at, t.started_at, t.completed_at,
		        CASE WHEN `+short+` THEN t.stderr ELSE substr(t.stderr, 1, `+strconv.Itoa(serviceStderrHead)+`) END,
		        CASE WHEN `+short+` THEN '' ELSE `+s.dialect.textTail("t.stderr", serviceStderrTail)+` END,
		        t.exit_code, t.runtime_hints, t.charged_cores, t.charged_ram_mb, t.charged_gpus,
		        t.service_lost_at, t.service_stop_requested_at, t.service_status, `+group+`,
		        COALESCE(sub.workflow_id, ''), COALESCE(sub.workflow_name, ''), COALESCE(wf.name, ''),
		        COALESCE(sub.submitted_by, ''), COALESCE(sub.labels, ''), sub.created_at, COALESCE(sub.user_token, ''),
		        COALESCE(w.name, '')
		 FROM tasks t
		 LEFT JOIN submissions sub ON sub.id = t.submission_id
		 LEFT JOIN workflows wf ON wf.id = sub.workflow_id
		 LEFT JOIN workers w ON w.id = t.external_id AND t.external_id != ''
		 WHERE `+strings.Join(where, " AND ")+`
		 ORDER BY t.created_at DESC, t.id DESC
		 LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("list services: %w", err)
	}
	defer rows.Close()

	out := []model.ServiceListEntry{}
	var waits []serviceWait
	for rows.Next() {
		var (
			e                                   model.ServiceListEntry
			task                                model.Task
			state, createdAt, stderr, hintsJSON string
			stderrTail, labelsJSON, userToken   string
			wfName, subWorkflowName             string
			startedAt, completedAt, lostAt      *string
			stop, statusRaw, subCreatedAt       *string
			exitCode                            *int
		)
		if err := rows.Scan(&e.TaskID, &e.SubmissionID, &state, &e.WorkerID, &createdAt, &startedAt, &completedAt,
			&stderr, &stderrTail, &exitCode, &hintsJSON, &e.ChargedCores, &e.ChargedRamMB, &e.ChargedGPUs,
			&lostAt, &stop, &statusRaw, &e.WorkerGroup,
			&e.WorkflowID, &subWorkflowName, &wfName,
			&e.Owner, &labelsJSON, &subCreatedAt, &userToken,
			&e.WorkerName); err != nil {
			return nil, fmt.Errorf("list services: scan: %w", err)
		}
		e.TaskState = model.TaskState(state)
		e.WorkflowName = wfName
		if e.WorkflowName == "" {
			e.WorkflowName = subWorkflowName
		}
		e.StopRequested = stop != nil
		bad := func(field string, err error) {
			s.logger.Warn("list services: ignoring an unreadable field", "task_id", e.TaskID, "field", field, "error", err)
		}
		var err error
		if e.QueuedSince, err = parseTimeOrZero(createdAt); err != nil {
			bad("created_at", err)
		}
		if e.StartedAt, err = scanTimePtr(startedAt); err != nil {
			bad("started_at", err)
		}
		if e.TaskState.IsTerminal() {
			if e.EndedAt, err = scanTimePtr(completedAt); err != nil {
				bad("completed_at", err)
			}
		}
		if e.SubmittedAt, err = scanTimePtr(subCreatedAt); err != nil {
			bad("submission created_at", err)
		}
		if labelsJSON != "" {
			if err := unmarshalJSON(labelsJSON, &e.Labels, "labels"); err != nil {
				bad("labels", err)
			}
		}

		// The shown state, by the rule every task reader applies.
		task.ID, task.State = e.TaskID, e.TaskState
		if task.ServiceLostAt, err = scanTimePtr(lostAt); err != nil {
			bad("service_lost_at", err)
		}
		if task.ServiceStopRequestedAt, err = scanTimePtr(stop); err != nil {
			bad("service_stop_requested_at", err)
		}
		s.scanServiceStatus(&task, statusRaw)
		// The reason is shown only when every secret this row knows could be
		// read to mask it (hints parsed and decrypted, token decrypted).
		masksOK := true
		var hints *model.RuntimeHints
		if err := unmarshalJSON(hintsJSON, &hints, "runtime_hints"); err != nil {
			bad("runtime_hints", err)
			hints = nil
			masksOK = false
		}
		detail := ""
		if st := task.ServiceStatus; st != nil {
			e.ServiceState = st.State
			e.Host, e.Port, e.Scheme = st.Host, st.Port, st.Scheme
			e.GPUs = st.GPUs
			e.ImageSHA256 = st.ImageSHA256
			e.ReadyAt = st.ReadyAt
			if !st.UpdatedAt.IsZero() {
				updated := st.UpdatedAt
				e.UpdatedAt = &updated
			}
			detail = st.Detail
		} else if e.TaskState.IsTerminal() {
			e.ServiceState = model.ServiceStateStopped
		} else if e.TaskState == model.TaskStateRunning {
			// No report yet: only the server-side states can be shown.
			probe := model.Task{State: task.State, ServiceLostAt: task.ServiceLostAt,
				ServiceStopRequestedAt: task.ServiceStopRequestedAt, ServiceStatus: &model.ServiceStatus{}}
			probe.ApplyShownServiceState()
			e.ServiceState = probe.ServiceStatus.State
		}
		if e.Scheme == "" && hints != nil && hints.Service != nil {
			e.Scheme = hints.Service.Scheme
		}
		e.URL = model.ServiceURL(e.Scheme, e.Host, e.Port)

		var secrets []string
		if hints != nil {
			if err := s.revealRuntimeHints(hints, e.TaskID); err != nil {
				bad("runtime_hints secrets", err)
				masksOK = false
			}
			secrets = hints.SecretValues()
		}
		if userToken != "" {
			tok, err := s.decryptToken(userToken, submissionTokenAAD(e.SubmissionID))
			if err != nil {
				bad("submission token", err)
				masksOK = false
			} else if tok != "" {
				secrets = append(secrets, tok)
			}
		}
		if masksOK {
			if stderrTail != "" {
				// The middle of a long stderr was not read. The lines cut
				// at the two edges are dropped: a secret across a cut would
				// not be masked.
				head, tail := "", ""
				if i := strings.LastIndexByte(stderr, '\n'); i >= 0 {
					head = stderr[:i]
				}
				if i := strings.IndexByte(stderrTail, '\n'); i >= 0 {
					tail = stderrTail[i+1:]
				}
				stderr = head + "\n" + model.ServiceLogTruncatedMarker + "\n" + tail
			}
			e.Reason = model.ServiceReason(detail, stderr, exitCode, secrets)
		}
		if e.TaskState == model.TaskStateQueued && hints != nil {
			waits = append(waits, serviceWait{idx: len(out), group: e.WorkerGroup, hints: hints})
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list services: %w", err)
	}
	rows.Close()
	s.serviceWaitReasons(ctx, out, waits)
	return out, nil
}

// marshalServiceStatus is the tasks.service_status value of st: its JSON
// document, or nil (NULL) for no status.
func marshalServiceStatus(st *model.ServiceStatus) (*string, error) {
	if st == nil {
		return nil, nil
	}
	b, err := json.Marshal(st)
	if err != nil {
		return nil, fmt.Errorf("marshal service_status: %w", err)
	}
	doc := string(b)
	return &doc, nil
}

// scanServiceStatus decodes the tasks.service_status value raw into
// task.ServiceStatus and applies the shown state
// (model.Task.ApplyShownServiceState), so every reader of a task (API, SSE,
// web UI, worker checkout) sees the same rewritten state; the stored document
// is not changed. task.State, ServiceLostAt and ServiceStopRequestedAt must
// already be set. A document that cannot be decoded is logged and dropped: it
// never hides the task. A JSON null, or a document without a state (such as
// {}), is no status: the server never stores one, and a status without a
// state shows nothing.
func (s *SQLStore) scanServiceStatus(task *model.Task, raw *string) {
	if raw == nil || *raw == "" {
		return
	}
	var st model.ServiceStatus
	if err := json.Unmarshal([]byte(*raw), &st); err != nil {
		s.logger.Warn("ignoring an undecodable service_status", "task_id", task.ID, "error", err)
		return
	}
	if st.State == "" {
		return
	}
	task.ServiceStatus = &st
	task.ApplyShownServiceState()
}

// serviceStatusMatch is the condition a task must meet for its worker's
// report to be stored: a RUNNING worker service checked out by that worker.
const serviceStatusMatch = ` WHERE id = ? AND state = 'RUNNING' AND is_service = 1 AND executor_type = 'worker' AND external_id = ?`

// UpdateServiceStatuses implements Store. In one transaction, each report
// is stored as the tasks.service_status of its task, with UpdatedAt = now,
// only while the task is a RUNNING worker service of workerID; any other
// report (unknown id, another worker's task, not RUNNING, not a service)
// changes nothing and its task id is returned in ignored. ReadyAt is sticky:
// a stored ready_at is kept whatever the report says. Without one, a report
// in state ready sets it: to the report's ready_at, or to now when it carries
// none or one earlier than the task's started_at; a report in any other state
// sets none (its ready_at is dropped). The caller validates the reports
// (model.ServiceStatus.Validate) and removes duplicate task ids.
func (s *SQLStore) UpdateServiceStatuses(ctx context.Context, workerID string, reports []model.ServiceReport, now time.Time) ([]string, error) {
	if len(reports) == 0 {
		return nil, nil
	}
	s.logger.Debug("sql", "op", "update_service_statuses", "worker_id", workerID, "count", len(reports))
	now = now.UTC()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("update service statuses: begin tx: %w", err)
	}
	defer tx.Rollback()

	var ignored []string
	for _, r := range reports {
		var raw, startedRaw *string
		err := tx.QueryRowContext(ctx, `SELECT service_status, started_at FROM tasks`+serviceStatusMatch, r.TaskID, workerID).
			Scan(&raw, &startedRaw)
		if errors.Is(err, sql.ErrNoRows) {
			ignored = append(ignored, r.TaskID)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("update service statuses: read %s: %w", r.TaskID, err)
		}

		st := r.ServiceStatus
		st.UpdatedAt = now
		var stored model.ServiceStatus
		if raw != nil && *raw != "" {
			if err := json.Unmarshal([]byte(*raw), &stored); err != nil {
				s.logger.Warn("replacing an undecodable service_status", "task_id", r.TaskID, "error", err)
				stored = model.ServiceStatus{}
			}
		}
		reported := st.ReadyAt
		st.ReadyAt = nil
		switch {
		case stored.ReadyAt != nil:
			readyAt := stored.ReadyAt.UTC()
			st.ReadyAt = &readyAt
		case st.State == model.ServiceStateReady:
			readyAt := now
			if reported != nil {
				readyAt = reported.UTC()
				started, err := scanTimePtr(startedRaw)
				if err != nil {
					s.logger.Warn("update service statuses: ignoring an unreadable started_at", "task_id", r.TaskID, "error", err)
				}
				if started != nil && readyAt.Before(*started) {
					readyAt = now
				}
			}
			st.ReadyAt = &readyAt
		}
		doc, err := marshalServiceStatus(&st)
		if err != nil {
			return nil, fmt.Errorf("update service statuses: %s: %w", r.TaskID, err)
		}
		res, err := tx.ExecContext(ctx, `UPDATE tasks SET service_status = ?`+serviceStatusMatch, doc, r.TaskID, workerID)
		if err != nil {
			return nil, fmt.Errorf("update service statuses: write %s: %w", r.TaskID, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			ignored = append(ignored, r.TaskID)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("update service statuses: commit: %w", err)
	}
	return ignored, nil
}

// ErrTaskNotFound is returned (wrapped) by ForceReleaseService when the task
// does not exist or belongs to another submission.
var ErrTaskNotFound = errors.New("task not found")

// ErrServiceNotReleasable is matched (errors.Is) by the *ServiceReleaseError
// ForceReleaseService returns when the task may not be force-released.
var ErrServiceNotReleasable = errors.New("service task cannot be force-released")

// ServiceReleaseError refuses a force release of task TaskID; Reason says
// why and is meant for the caller (HTTP 409).
type ServiceReleaseError struct {
	TaskID string
	Reason string
}

func (e *ServiceReleaseError) Error() string { return e.Reason }

// Is reports whether target is ErrServiceNotReleasable.
func (e *ServiceReleaseError) Is(target error) bool { return target == ErrServiceNotReleasable }

// The reasons of a refused force release. ReleaseWorkerOnline names
// model.ServiceStopReleaseAfter (15 minutes).
const (
	ReleaseNotService   = "the task is not a service task"
	ReleaseNotRunning   = "the service task is not RUNNING"
	ReleaseWorkerOnline = "the service's worker is online; cancel the submission, then wait 15 minutes or until the worker is marked lost"
	ReleaseStateChanged = "the service task or its worker changed concurrently; read it again"
)

// ForceReleasedStderr is the stderr line of a service task force-released by
// actor.
func ForceReleasedStderr(actor string) string {
	return fmt.Sprintf("force-released by %s: the worker did not confirm that the service stopped; its process and GPUs may still be in use", actor)
}

// ForceReleaseNotifyWorker is appended ("; " + it) to ForceReleasedStderr
// when the service was released while its worker row exists and is not
// lost (a stop request older than model.ServiceStopReleaseAfter, or the
// submission row is gone): the worker may be online.
const ForceReleaseNotifyWorker = "the worker will be told to stop it on its next heartbeat"

// ForceReleaseService implements Store. The caller checks who may do it; this
// method checks, in the same transaction as the write, that the task belongs
// to submissionID, is a RUNNING service and that its worker cannot confirm a
// stop, or has not for too long: service_lost_at is set, the worker row
// (external_id) does not exist, service_stop_requested_at is older than
// model.ServiceStopReleaseAfter, or the submission row submissionID does not
// exist (the caller allows that only to a server admin). The write is a
// compare-and-set from RUNNING with the same external_id that repeats those
// conditions; the task ends FAILED (SKIPPED when service_stop_requested_at
// is set) with no exit code and no retries left, ForceReleasedStderr(actor)
// appended to stderr (with ForceReleaseNotifyWorker when the worker row
// exists and is not lost) and its secrets scrubbed. Its charges then no
// longer count. The worker's current_task is moved off the task when the row
// exists.
func (s *SQLStore) ForceReleaseService(ctx context.Context, submissionID, taskID, actor string) (*model.Task, error) {
	s.logger.Debug("sql", "op", "force_release_service", "submission_id", submissionID, "task_id", taskID)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("force release: begin tx: %w", err)
	}
	defer tx.Rollback()

	task, err := s.scanTask(tx.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE id = ?`, taskID))
	if err != nil {
		return nil, fmt.Errorf("force release: read task %s: %w", taskID, err)
	}
	if task == nil || task.SubmissionID != submissionID {
		return nil, fmt.Errorf("force release %s: %w", taskID, ErrTaskNotFound)
	}
	refuse := func(reason string) (*model.Task, error) {
		return nil, &ServiceReleaseError{TaskID: taskID, Reason: reason}
	}
	if !task.IsService {
		return refuse(ReleaseNotService)
	}
	if task.State != model.TaskStateRunning {
		return refuse(ReleaseNotRunning)
	}
	now := time.Now().UTC()
	stopCutoff := now.Add(-model.ServiceStopReleaseAfter)
	var workers, subs int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM workers WHERE id = ?`, task.ExternalID).
		Scan(&workers); err != nil {
		return nil, fmt.Errorf("force release: read worker %s: %w", task.ExternalID, err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM submissions WHERE id = ?`, submissionID).
		Scan(&subs); err != nil {
		return nil, fmt.Errorf("force release: read submission %s: %w", submissionID, err)
	}
	lost, rowGone := task.ServiceLostAt != nil, workers == 0
	stopOld := task.ServiceStopRequestedAt != nil && task.ServiceStopRequestedAt.Before(stopCutoff)
	if !lost && !rowGone && !stopOld && subs > 0 {
		return refuse(ReleaseWorkerOnline)
	}

	workerID := task.ExternalID
	task.State = model.TaskStateFailed
	if task.ServiceStopRequestedAt != nil {
		task.State = model.TaskStateSkipped
	}
	if task.Stderr != "" && !strings.HasSuffix(task.Stderr, "\n") {
		task.Stderr += "\n"
	}
	task.Stderr += ForceReleasedStderr(actor)
	if !lost && !rowGone {
		task.Stderr += "; " + ForceReleaseNotifyWorker
	}
	task.ExitCode = nil
	task.CompletedAt = &now
	task.MaxRetries = task.RetryCount
	task.RuntimeHints.ScrubSecrets()
	// The release conditions are part of the write too: a worker that
	// heartbeats in between (TouchWorker clears service_lost_at) wins unless
	// another condition still holds.
	n, err := s.execTaskUpdate(ctx, tx, task,
		` WHERE id=? AND state=? AND is_service = 1 AND external_id=?
		   AND (service_lost_at IS NOT NULL
		        OR NOT EXISTS (SELECT 1 FROM workers WHERE id = ?)
		        OR (service_stop_requested_at IS NOT NULL AND service_stop_requested_at < ?)
		        OR NOT EXISTS (SELECT 1 FROM submissions WHERE id = ?))`,
		task.ID, string(model.TaskStateRunning), workerID, workerID, formatTime(stopCutoff), submissionID)
	if err != nil {
		return nil, fmt.Errorf("force release %s: %w", taskID, err)
	}
	if n == 0 {
		return refuse(ReleaseStateChanged)
	}
	if _, err := tx.ExecContext(ctx, releaseWorkerTaskSQL,
		workerID, task.ID, workerID, task.ID, workerID); err != nil {
		return nil, fmt.Errorf("force release: clear current_task of %s: %w", workerID, err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("force release: commit: %w", err)
	}
	return task, nil
}
