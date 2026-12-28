package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/me/gowe/internal/cwlexpr"
	"github.com/me/gowe/internal/cwloutput"
	"github.com/me/gowe/internal/cwltool"
	"github.com/me/gowe/internal/executor"
	"github.com/me/gowe/internal/exprtool"
	"github.com/me/gowe/internal/fileliteral"
	"github.com/me/gowe/internal/groupacl"
	"github.com/me/gowe/internal/loadcontents"
	"github.com/me/gowe/internal/metrics"
	"github.com/me/gowe/internal/parser"
	"github.com/me/gowe/internal/queuepause"
	"github.com/me/gowe/internal/serverfs"
	"github.com/me/gowe/internal/stepinput"
	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/internal/toolhash"
	"github.com/me/gowe/internal/toolmerge"
	"github.com/me/gowe/internal/validate"
	"github.com/me/gowe/pkg/cwl"
	"github.com/me/gowe/pkg/model"
)

// Scheduler lifecycle states, reported via Loop.State() (and surfaced by the
// /api/v1/health endpoint). Stored as an atomic int32 internally; these are
// the string values exposed to callers.
const (
	StateNotStarted = "not_started" // NewLoop constructed, Start not yet called.
	StateRunning    = "running"     // Start has entered its poll loop.
	StateStopped    = "stopped"     // Start returned (ctx cancelled or Stop called).
)

// loopState codes backing the atomic state field. Ordered so the zero value
// matches "not started".
const (
	loopStateNotStarted int32 = iota
	loopStateRunning
	loopStateStopped
)

// Config holds scheduler configuration.
type Config struct {
	PollInterval     time.Duration
	MaxRetries       int    // Default max retries for tasks (0 = no retries).
	DefaultExecutor  string // Server-wide default executor (fallback when no CWL hint). Empty = auto.
	ForceExecutor    string // Force all tasks to this executor, ignoring CWL hints. Empty = respect hints.
	WorkspaceStaging string // "server" = pre/post-stage ws:// on scheduler, "" = passthrough to workers.

	// TokenInjectGroups lists worker groups whose tasks receive the submitter's
	// provider token as a STAGING credential (so the worker can fetch ws:// /
	// shock:// inputs and upload outputs). DEPRECATED and staging-only: it can
	// no longer cause the token to be injected into a tool's environment —
	// that requires the tool to request it and an administrator blessing
	// (credentials.go, SPECIFICATION.md §13.5). Need-based delivery makes the
	// flag unnecessary. Empty = none.
	TokenInjectGroups []string

	// TokenBlessing is the --token-blessing mode: TokenBlessingEnforce
	// (default when empty) or TokenBlessingDev.
	TokenBlessing string

	// DevImageDir is --dev-image-dir: the directory relative .sif image refs
	// are resolved against to pin the image digest of an unblessed tool's
	// grant in dev mode. Ignored in enforce mode.
	DevImageDir string

	// PreflightDeferralTicks is the number of ticks to defer a worker task dispatch
	// when no online worker can satisfy its requirements. After this many ticks,
	// the step is failed with a descriptive error. 0 = disable pre-flight check.
	PreflightDeferralTicks int

	// StuckTaskThreshold is the number of consecutive ticks with zero progress
	// before a class of QUEUED worker tasks is considered stuck. 0 = disable.
	StuckTaskThreshold int

	// StuckTaskAction is the action to take when stuck tasks are detected:
	// "warn" (default) logs an error, "fail" also fails the oldest task.
	StuckTaskAction string

	// ShockIntermediateExpiration (--shock-intermediate-expiration) is the
	// expiration, in Shock's form (e.g. "30D"), of the Shock nodes holding a
	// task's intermediate outputs under a shock:// output destination
	// (RuntimeHints.OutputExpiration). Empty: no node expires.
	ShockIntermediateExpiration string

	// StorageTokenKeepTTL is how long after a submission ended the
	// retention sweep keeps its storage token when its secrets_retention is
	// "keep": the server's default secrets retention TTL when that default
	// is a TTL (--secrets-retention ttl:<d>), else (and when 0)
	// defaultStorageTokenKeepTTL. See secrets_retention.go.
	StorageTokenKeepTTL time.Duration
}

// DefaultConfig returns sensible defaults.
func DefaultConfig() Config {
	return Config{
		PollInterval:           2 * time.Second,
		MaxRetries:             3,
		PreflightDeferralTicks: 30,
		StuckTaskThreshold:     30,
		StuckTaskAction:        "warn",
	}
}

// WorkerCapabilities summarizes what online workers can do. Built once per tick.
type WorkerCapabilities struct {
	OnlineCount  int
	HasContainer bool            // any worker with docker/apptainer
	Groups       map[string]int  // group → count of online workers
	Datasets     map[string]int  // dataset ID → count of online workers
	Workers      []*model.Worker // full list of online workers

	// Largest self-reported capacity among online workers, per group (#324).
	// Workers that did not report a dimension (legacy) are counted in
	// UncappedByGroup instead and never block a task on that dimension.
	MaxCoresByGroup map[string]int
	MaxMemMBByGroup map[string]int64
	UncappedByGroup map[string]int // group → online workers with any unreported capacity

	// Online service-mode workers are counted in none of the fields above:
	// they take service tasks only (CheckoutTask), and these fields describe
	// capacity for ordinary tasks.

	// ExclusiveWorkers are the online batch workers with an exclusive label
	// (--exclusive-label). They take only tasks that require their exclusive
	// labels, so, like service-mode workers, they are counted in none of the
	// fields above (no capacity for unlabeled tasks, no auto-promotion to the
	// worker executor); canMatchTask considers them for labelled tasks only.
	ExclusiveWorkers []*model.Worker
}

// Loop implements the Scheduler interface with a polling-based scheduling loop.
type Loop struct {
	store    store.Store
	registry *executor.Registry
	config   Config
	logger   *slog.Logger
	stopCh   chan struct{}
	doneCh   chan struct{}
	stopOnce sync.Once

	// state tracks the lifecycle for State()/health reporting. Holds one of
	// the loopState* constants; read/written via atomic ops so State() is
	// safe to call from the HTTP handler goroutine while Start()'s loop runs
	// on its own goroutine.
	state atomic.Int32

	// Cached per-tick: structured worker capability snapshot.
	cachedWorkerCaps *WorkerCapabilities
	// Cached per-tick: the queue pause switches (see pause).
	cachedPause *queuepause.State

	// deferredSteps tracks how many ticks each step has been deferred due to
	// pre-flight check failure (no capable worker). Key = stepInstanceID.
	deferredSteps map[string]int

	// missingWorkflowTicks tracks how many consecutive ticks a submission's
	// workflow has failed to load (deleted, or a store error), so
	// getWorkflowOrFail can bound the retry and FAIL the submission instead of
	// looping forever. Key = submissionID. See #128.
	missingWorkflowTicks map[string]int

	// stuckTracker detects classes of QUEUED tasks making zero progress.
	stuck stuckTracker

	// wsStager handles server-side workspace pre/post-staging (nil if disabled).
	wsStager wsStagerInterface

	// prestageFailures tracks how many consecutive ticks server-side
	// workspace pre-staging has failed for a submission. Key = submissionID.
	// Mirrors missingWorkflowTicks's bounded-retry pattern (#128): once
	// prestageFailThreshold is reached, failPrestage FAILs the submission
	// instead of retrying forever (#267). Cleared on success or on give-up.
	prestageFailures map[string]int

	// unsupportedSteps tracks step instances that failed due to unsupported
	// CWL requirements (e.g., InplaceUpdateRequirement). Key = stepInstanceID,
	// value = human-readable reason. Used by buildSubmissionError to set the
	// UNSUPPORTED_REQUIREMENT error code so the CLI can exit with code 33.
	unsupportedSteps map[string]string

	// cache provides per-tick memoization for frequently-read DB entities
	// (submissions, workflows, step instances). Reset at the start of each Tick().
	cache *tickCache

	// metrics is nil unless the server was started with --metrics-addr;
	// every Registry method no-ops on a nil receiver, so instrumentation
	// call sites throughout this file never check for nil themselves.
	metrics *metrics.Registry

	// lastSecretsSweep rate-limits sweepSecretsRetention (secrets_retention.go,
	// #260) to once per minute even though Tick() calls it every tick; zero
	// value runs the sweep on the very first tick.
	lastSecretsSweep time.Time

	// inputValidation is the server's --input-validation mode (#273),
	// stamped into every task's RuntimeHints (populateToolAndJob) so workers
	// follow the same policy, and used directly for server-run
	// ExpressionTools (executeExpressionTool) and tool-level validation on
	// the synchronous executors. Empty (unset) means warn — see
	// validate.Mode.Effective.
	inputValidation validate.Mode

	// groupPolicy decides which submitters may send tasks to a worker group
	// (#261, stored in the database; admins change it at runtime and the
	// handle is reloaded in place). nil allows everything.
	// Checked in dispatchStep before any worker task is created, and in
	// resubmitRetrying before a FAILED worker task is re-queued.
	groupPolicy *groupacl.Policy

	// hostExecutorAllowed decides whether a submitter may use a server host
	// executor (model.IsServerHostExecutor). nil allows everything. Checked
	// in dispatchStep before any task is created, in resubmitRetrying and
	// in AttachRequeueCredentials. Set by server.New before Start.
	hostExecutorAllowed func(username string, t model.ExecutorType) bool

	// serverFileRoots are the directories below which loadContents reads
	// a confined submitter's files (SetServerFileRoots,
	// serverFilePolicy). Set by server.New before Start.
	serverFileRoots []string
	// referenceDirs are the operator's read-only reference directories
	// (SetReferenceDirs), roots of every confined policy too.
	referenceDirs []string
}

// SetGroupPolicy wires the worker-group access policy (#261) into the
// scheduler. Not setting it (nil) allows every submitter every group.
func (l *Loop) SetGroupPolicy(p *groupacl.Policy) {
	l.groupPolicy = p
}

// SetHostExecutorPolicy wires the decision which submitters may use a server
// host executor (model.IsServerHostExecutor). allowed is asked only for host
// executor types. Not setting it (nil) allows every submitter every
// executor. Must be called before Start.
func (l *Loop) SetHostExecutorPolicy(allowed func(username string, t model.ExecutorType) bool) {
	l.hostExecutorAllowed = allowed
}

// HostExecutorAllowed reports whether username may use executor type t:
// always for a type that does not run on the server host, else as the
// policy of SetHostExecutorPolicy decides (no policy: allowed).
func (l *Loop) HostExecutorAllowed(username string, t model.ExecutorType) bool {
	if !model.IsServerHostExecutor(t) || l.hostExecutorAllowed == nil {
		return true
	}
	return l.hostExecutorAllowed(username, t)
}

// SetMetrics wires the Prometheus metrics registry into the scheduler. Not
// setting it (nil) leaves instrumentation disabled.
func (l *Loop) SetMetrics(m *metrics.Registry) {
	l.metrics = m
}

// SetInputValidation wires the server's --input-validation mode (#273) into
// the scheduler. Not setting it (zero value) means warn.
func (l *Loop) SetInputValidation(mode validate.Mode) {
	l.inputValidation = mode
}

// workflowNameForTask looks up a task's workflow name via the per-tick
// submission cache for Prometheus workflow labeling. Returns "" on any
// lookup failure (missing submission, store error) rather than propagating
// the error — a label lookup miss must never block instrumentation-adjacent
// scheduler work.
func (l *Loop) workflowNameForTask(ctx context.Context, task *model.Task) string {
	if l.cache == nil {
		return ""
	}
	sub, err := l.cache.getSubmission(ctx, l.store, task.SubmissionID)
	if err != nil || sub == nil {
		return ""
	}
	return sub.WorkflowName
}

// taskRequirementKey groups QUEUED tasks by their scheduling requirements
// so stuck detection can identify WHICH class of tasks is stuck.
type taskRequirementKey struct {
	WorkerGroup string
	PrestageIDs string // sorted, comma-joined
	Cores       int    // RuntimeHints.Cores (0 = none)
	RamMB       int64  // RuntimeHints.RamMB (0 = none)
	HostTool    bool   // runs without a container (needsHostTools)
	ImageHost   string // RuntimeHints.Image.Host ("" = no Shock image)
	FetchHost   string // RuntimeHints.SquashFSHost of a task that needs squashfs ("" = no fetch dataset)
	Labels      string // RuntimeHints.Labels, canonical ("" = none)
}

// stuckTracker tracks per-requirement-key progress of QUEUED tasks.
type stuckTracker struct {
	lastCounts map[taskRequirementKey]int
	staleTicks map[taskRequirementKey]int
	// loggedAt is when and at which level the stuck message of a key was
	// last logged (rate limit, stuckLogInterval); kept across progress,
	// removed only when the key has no queued task any more.
	loggedAt map[taskRequirementKey]stuckLog
	// freeSlotTicks counts the consecutive ticks at or past the threshold
	// on which a capable worker of the key had a free slot (debounce,
	// stuckFreeSlotTicks); reset when none had one.
	freeSlotTicks map[taskRequirementKey]int
}

// stuckFreeSlotTicks is how many consecutive ticks a capable worker with a
// free slot must be seen before queued tasks count as not being picked up:
// a tick between a task's end and the worker's next checkout sees a free
// slot for a moment although the tasks are only waiting.
const stuckFreeSlotTicks = 10

// stuckLog is the last stuck message logged for a key: when, and its level
// (INFO waiting for a slot < WARN not picked up < ERROR no capable worker).
type stuckLog struct {
	at    time.Time
	level slog.Level
}

// stuckLogInterval is how often the stuck message of one requirement key is
// logged again while its tasks stay queued without progress.
const stuckLogInterval = 10 * time.Minute

// NewLoop creates a new scheduler loop.
func NewLoop(st store.Store, reg *executor.Registry, cfg Config, logger *slog.Logger) *Loop {
	return &Loop{
		store:                st,
		registry:             reg,
		config:               cfg,
		logger:               logger.With("component", "scheduler"),
		stopCh:               make(chan struct{}),
		doneCh:               make(chan struct{}),
		deferredSteps:        make(map[string]int),
		missingWorkflowTicks: make(map[string]int),
		unsupportedSteps:     make(map[string]string),
		prestageFailures:     make(map[string]int),
		stuck: stuckTracker{
			lastCounts:    make(map[taskRequirementKey]int),
			staleTicks:    make(map[taskRequirementKey]int),
			loggedAt:      make(map[taskRequirementKey]stuckLog),
			freeSlotTicks: make(map[taskRequirementKey]int),
		},
	}
}

// Start begins the scheduling loop. Blocks until ctx is cancelled or Stop is called.
func (l *Loop) Start(ctx context.Context) error {
	l.logger.Info("scheduler started", "poll_interval", l.config.PollInterval)
	l.state.Store(loopStateRunning)
	// Belt-and-braces: covers a return via panic recovery or any future exit
	// path that forgets to set the state explicitly. The exit branches below
	// set it before closing doneCh so Stop()'s caller never observes a stale
	// "running" state (close(doneCh) unblocks Stop() before this defer runs).
	defer l.state.Store(loopStateStopped)
	ticker := time.NewTicker(l.config.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			l.logger.Info("scheduler stopping (context cancelled)")
			l.state.Store(loopStateStopped)
			close(l.doneCh)
			return ctx.Err()
		case <-l.stopCh:
			l.logger.Info("scheduler stopping (stop called)")
			l.state.Store(loopStateStopped)
			close(l.doneCh)
			return nil
		case <-ticker.C:
			if err := l.Tick(ctx); err != nil {
				l.logger.Error("tick error", "error", err)
			}
		}
	}
}

// State reports the scheduler's current lifecycle state: "not_started"
// before Start is called, "running" while its poll loop is active, and
// "stopped" once Start has returned (context cancelled or Stop called).
// Safe to call concurrently with Start/Stop from any goroutine.
func (l *Loop) State() string {
	switch l.state.Load() {
	case loopStateRunning:
		return StateRunning
	case loopStateStopped:
		return StateStopped
	default:
		return StateNotStarted
	}
}

// Stop gracefully shuts down the scheduler and waits for the current tick to finish.
// Safe to call multiple times.
func (l *Loop) Stop() error {
	l.stopOnce.Do(func() {
		close(l.stopCh)
	})
	<-l.doneCh
	return nil
}

// updateStepInstance persists a step instance update and invalidates the tick cache.
func (l *Loop) updateStepInstance(ctx context.Context, si *model.StepInstance) error {
	err := l.store.UpdateStepInstance(ctx, si)
	if err == nil && l.cache != nil {
		l.cache.invalidateSteps(si.SubmissionID)
	}
	return err
}

// updateSubmission persists a submission update and invalidates the tick cache.
func (l *Loop) updateSubmission(ctx context.Context, sub *model.Submission) error {
	err := l.store.UpdateSubmission(ctx, sub)
	if err == nil && l.cache != nil {
		l.cache.invalidateSubmission(sub.ID)
	}
	return err
}

// finalizeSubmissionCAS persists a terminal submission update via
// compare-and-set (skipped when the submission is already terminal, e.g. a
// concurrent cancel won) and invalidates the tick cache. Returns whether the
// write was applied.
func (l *Loop) finalizeSubmissionCAS(ctx context.Context, sub *model.Submission) (bool, error) {
	applied, err := l.store.FinalizeSubmission(ctx, sub)
	if err == nil && l.cache != nil {
		l.cache.invalidateSubmission(sub.ID)
	}
	// This is the single instrumentation point for gowe_submission_wall_seconds
	// on the scheduler side: both normal completion (finalizeSubmissions,
	// phase 5) and the scheduler's own cancel cascade (cancelChildSubmission)
	// go through this wrapper. F-M: a submission cancelled via the API/UI
	// handler never reaches here — cancelseq.Run observes its own wall time
	// directly.
	if err == nil && applied {
		l.metrics.ObserveSubmissionWall(sub)
	}
	return applied, err
}

// activateSubmissionCAS moves a submission PENDING→RUNNING via compare-and-set
// (skipped when it is no longer PENDING) and invalidates the tick cache.
// Returns whether the write was applied.
func (l *Loop) activateSubmissionCAS(ctx context.Context, id string) (bool, error) {
	applied, err := l.store.ActivateSubmission(ctx, id)
	if err == nil && l.cache != nil {
		l.cache.invalidateSubmission(id)
	}
	return applied, err
}

// maxSubmissionListPages caps the pagination walk in listSubmissionsByState
// (10,000 submissions per state per tick) so a store bug that keeps returning
// full pages cannot spin the scheduler forever.
const maxSubmissionListPages = 100

// listSubmissionsByState collects every submission in the given state by
// paging through the store before any processing. A single Limit-100 page
// starves older rows: the default created_at DESC ordering returns the newest
// rows first, so anything beyond the first page would never be visited.
// Callers process the collected list only after the walk completes, because
// processing mutates submission states and would shift subsequent pages.
func (l *Loop) listSubmissionsByState(ctx context.Context, state string) ([]*model.Submission, error) {
	var all []*model.Submission
	seen := make(map[string]bool)
	for page := 0; ; page++ {
		if page >= maxSubmissionListPages {
			l.logger.Warn("submission list pagination cap reached; processing partial list",
				"state", state, "pages", maxSubmissionListPages, "collected", len(all))
			return all, nil
		}
		offset := page * model.MaxListLimit
		// created_at ASC keeps the page walk stable under concurrent inserts
		// (new rows land after the current position); the seen-map dedupes the
		// residual boundary shifts from concurrent removals.
		// ExcludeChildren must stay unset here: child submissions (scatter /
		// sub-workflow fan-out) are scheduled through this walk like any other
		// submission and would deadlock if hidden.
		subs, total, err := l.store.ListSubmissions(ctx, model.ListOptions{
			State: state, Limit: model.MaxListLimit, Offset: offset,
			SortBy: "created_at", SortDir: "asc",
		})
		if err != nil {
			return nil, fmt.Errorf("list %s submissions (offset %d): %w", state, offset, err)
		}
		for _, sub := range subs {
			if seen[sub.ID] {
				continue
			}
			seen[sub.ID] = true
			all = append(all, sub)
		}
		// Drive the walk by the row count, not the page length: the store
		// skips corrupt/undecryptable rows AFTER the SQL LIMIT, so a short
		// page does not mean the end of the result set.
		if offset+model.MaxListLimit >= total {
			return all, nil
		}
	}
}

// Tick runs a single scheduling iteration using the 3-level state architecture:
// Submissions → StepInstances → Tasks.
func (l *Loop) Tick(ctx context.Context) error {
	tickStart := time.Now()
	defer func() { l.metrics.ObserveTickPhase("total", time.Since(tickStart)) }()

	l.cachedWorkerCaps = nil          // Reset per-tick worker capability cache.
	l.cachedPause = nil               // Reset per-tick queue pause cache.
	l.cache = newTickCache()          // Reset per-tick entity cache.
	affected := make(map[string]bool) // submissionIDs touched this tick

	// Phase 1: Advance WAITING StepInstances to READY when all dependencies are met.
	phaseStart := time.Now()
	if err := l.advanceWaiting(ctx, affected); err != nil {
		return fmt.Errorf("phase 1 (waiting): %w", err)
	}
	l.metrics.ObserveTickPhase("1", time.Since(phaseStart))

	// Phase 1.5: Pre-stage workspace inputs for PENDING submissions (server-side mode).
	if l.wsStager != nil {
		phaseStart = time.Now()
		if err := l.prestageWorkspaceInputs(ctx, affected); err != nil {
			return fmt.Errorf("phase 1.5 (pre-stage): %w", err)
		}
		l.metrics.ObserveTickPhase("1.5", time.Since(phaseStart))
	}

	// Phase 2: Dispatch READY StepInstances — resolve inputs, create Tasks, submit to executors.
	phaseStart = time.Now()
	if err := l.dispatchReady(ctx, affected); err != nil {
		return fmt.Errorf("phase 2 (dispatch): %w", err)
	}
	l.metrics.ObserveTickPhase("2", time.Since(phaseStart))

	// Phase 2.5: Re-submit RETRYING tasks.
	phaseStart = time.Now()
	if err := l.resubmitRetrying(ctx, affected); err != nil {
		return fmt.Errorf("phase 2.5 (retry): %w", err)
	}
	l.metrics.ObserveTickPhase("2.5", time.Since(phaseStart))

	// Phase 3: Poll QUEUED/RUNNING tasks for status updates (async executors).
	phaseStart = time.Now()
	if err := l.pollInFlight(ctx, affected); err != nil {
		return fmt.Errorf("phase 3 (poll): %w", err)
	}
	l.metrics.ObserveTickPhase("3", time.Since(phaseStart))

	// Phase 3.5: Detect stuck QUEUED worker tasks (progress-based).
	if l.config.StuckTaskThreshold > 0 {
		phaseStart = time.Now()
		if err := l.detectStuckTasks(ctx, affected); err != nil {
			l.logger.Error("phase 3.5 (stuck detection)", "error", err)
		}
		l.metrics.ObserveTickPhase("3.5", time.Since(phaseStart))
	}

	// Phase 4: Advance DISPATCHED/RUNNING StepInstances when all their Tasks are terminal.
	phaseStart = time.Now()
	if err := l.advanceSteps(ctx, affected); err != nil {
		return fmt.Errorf("phase 4 (advance steps): %w", err)
	}
	l.metrics.ObserveTickPhase("4", time.Since(phaseStart))

	// Phase 5: Finalize submissions where all StepInstances are terminal.
	phaseStart = time.Now()
	if err := l.finalizeSubmissions(ctx, affected); err != nil {
		return fmt.Errorf("phase 5 (finalize): %w", err)
	}
	l.metrics.ObserveTickPhase("5", time.Since(phaseStart))

	// Secrets retention sweep (#260): rate-limited internally to once per
	// minute, so calling it every tick is cheap. See secrets_retention.go.
	l.sweepSecretsRetention(ctx, time.Now())

	// Phase 5.5: Upload outputs to workspace for completed submissions (server-side mode).
	if l.wsStager != nil {
		phaseStart = time.Now()
		if err := l.poststageWorkspaceOutputs(ctx, affected); err != nil {
			return fmt.Errorf("phase 5.5 (post-stage): %w", err)
		}
		l.metrics.ObserveTickPhase("5.5", time.Since(phaseStart))
	}

	// Phase 6: Transition newly-FAILED tasks to RETRYING if retries remain.
	phaseStart = time.Now()
	if err := l.markRetries(ctx, affected); err != nil {
		return fmt.Errorf("phase 6 (retries): %w", err)
	}
	l.metrics.ObserveTickPhase("6", time.Since(phaseStart))

	// Phase 7: Refresh state gauges from a fresh snapshot. Not a numbered
	// phase in the architecture doc (it observes, never mutates), so it has
	// no gowe_scheduler_tick_seconds{phase} entry of its own — it's folded
	// into "total".
	l.refreshGauges(ctx)

	return nil
}

// refreshGauges sets gowe_tasks{state}, gowe_submissions{state},
// gowe_workers{state,group}, and gowe_queue_depth{group} from a fresh
// per-tick snapshot. A no-op when metrics are disabled (RefreshGauges is
// nil-safe) except for the store round-trips themselves, which this method
// skips entirely when l.metrics is nil.
func (l *Loop) refreshGauges(ctx context.Context) {
	if l.metrics == nil {
		return
	}
	taskCounts, err := l.store.CountTasksByState(ctx)
	if err != nil {
		l.logger.Error("refresh gauges: count tasks by state", "error", err)
	}
	subCounts, err := l.store.CountSubmissionsByState(ctx, time.Time{}, "")
	if err != nil {
		l.logger.Error("refresh gauges: count submissions by state", "error", err)
	}
	queueDepth, err := l.store.CountTasksQueuedByGroup(ctx)
	if err != nil {
		l.logger.Error("refresh gauges: count tasks queued by group", "error", err)
	}
	// A fresh ListWorkers, not workerCapabilities().Workers: that cache is
	// deliberately online-only (it answers "can a task be scheduled right
	// now"), which would hide offline/draining workers from this gauge
	// entirely instead of reporting them at 0 in their own state bucket.
	workers, err := l.store.ListWorkers(ctx)
	if err != nil {
		l.logger.Error("refresh gauges: list workers", "error", err)
	}
	charged, err := l.store.SumChargedByWorker(ctx)
	if err != nil {
		l.logger.Error("refresh gauges: sum charged by worker", "error", err)
	}
	l.metrics.RefreshGauges(taskCounts, subCounts, workers, queueDepth, charged)
}

// missingWorkflowFailThreshold is the number of consecutive ticks a
// non-terminal submission's workflow may fail to load (deleted, or a store
// error) before the submission itself is FAILED. Mirrors the deferredSteps /
// PreflightDeferralTicks bounded-retry pattern. See #128: without a bound, a
// submission whose workflow was deleted out from under it re-attempted the
// load, logged an error, and gave up for the tick — forever, at 100ms/tick in
// production (304 identical log lines for a single submission).
const missingWorkflowFailThreshold = 10

// orphanedByTerminalSubmission marks si SKIPPED with a diagnostic Error
// explaining that its owning submission is already terminal
// (COMPLETED/FAILED/CANCELLED). Every phase that selects step instances
// purely by state (advanceWaiting, dispatchReady, advanceSteps) must run this
// instead of its normal processing when it discovers the owning submission is
// terminal — otherwise a submission that finalized (or was cancelled) without
// its cancellation cascading to every step instance leaves orphans that get
// re-selected, and re-fail identically, every tick forever (#128).
func (l *Loop) orphanedByTerminalSubmission(ctx context.Context, si *model.StepInstance, sub *model.Submission) {
	now := time.Now().UTC()
	si.State = model.StepStateSkipped
	si.CompletedAt = &now
	si.Error = fmt.Sprintf("orphaned by terminal submission: submission %s is %s", sub.ID, sub.State)
	if err := l.updateStepInstance(ctx, si); err != nil {
		l.logger.Error("terminalize orphaned step instance", "si_id", si.ID, "submission_id", sub.ID, "error", err)
		return
	}
	l.logger.Warn("step instance orphaned by terminal submission; skipped",
		"si_id", si.ID, "step_id", si.StepID, "submission_id", sub.ID, "submission_state", sub.State)
}

// getWorkflowOrFail resolves sub's workflow through the tick cache. The
// caller must already have confirmed sub is non-terminal (terminal
// submissions are handled by orphanedByTerminalSubmission instead). When the
// workflow cannot be loaded, it tracks consecutive-tick failures per
// submission (deduped within a single tick via the tick cache — see
// tickCache.workflowLoadFailureSeen) and, once missingWorkflowFailThreshold is
// reached, FAILs the submission outright via failSubmissionMissingWorkflow so
// the retry is bounded (#128). Logging is rate-limited: a full Warn only on
// the first occurrence and every Nth tick thereafter, so a stuck submission
// cannot flood the log the way #128's production evidence showed. Returns nil
// on any failure — callers should skip the step instance(s) for this tick
// exactly as before.
func (l *Loop) getWorkflowOrFail(ctx context.Context, sub *model.Submission, phase string) *model.Workflow {
	wf, err := l.cache.getWorkflow(ctx, l.store, sub.WorkflowID)
	if err == nil && wf != nil {
		delete(l.missingWorkflowTicks, sub.ID)
		return wf
	}

	if l.cache.workflowLoadFailureSeen[sub.ID] {
		return nil
	}
	l.cache.workflowLoadFailureSeen[sub.ID] = true

	l.missingWorkflowTicks[sub.ID]++
	count := l.missingWorkflowTicks[sub.ID]

	if count == 1 {
		l.logger.Warn("get workflow for "+phase, "submission_id", sub.ID, "workflow_id", sub.WorkflowID, "error", err)
	} else if count%missingWorkflowFailThreshold == 0 {
		l.logger.Warn("get workflow for "+phase, "submission_id", sub.ID, "workflow_id", sub.WorkflowID, "error", err, "consecutive_ticks", count)
	} else {
		l.logger.Debug("get workflow for "+phase, "submission_id", sub.ID, "workflow_id", sub.WorkflowID, "error", err, "consecutive_ticks", count)
	}

	if count >= missingWorkflowFailThreshold {
		l.failSubmissionMissingWorkflow(ctx, sub)
	}

	return nil
}

// failSubmissionMissingWorkflow FAILs sub after its workflow has been
// unreachable for missingWorkflowFailThreshold consecutive ticks (see
// getWorkflowOrFail), persisting a diagnostic Error so the reason survives
// for API/UI consumers. Any of sub's other non-terminal step instances are
// left for the terminal-submission guard (orphanedByTerminalSubmission) to
// pick up and skip — on a later phase this same tick, or the next tick at the
// latest, once the cache reflects the FAILED state (#128).
func (l *Loop) failSubmissionMissingWorkflow(ctx context.Context, sub *model.Submission) {
	now := time.Now().UTC()
	sub.State = model.SubmissionStateFailed
	sub.CompletedAt = &now
	sub.Error = &model.SubmissionError{
		Code:    "WORKFLOW_UNAVAILABLE",
		Message: fmt.Sprintf("workflow %s missing/unloadable", sub.WorkflowID),
	}

	applied, err := l.finalizeSubmissionCAS(ctx, sub)
	if err != nil {
		l.logger.Error("fail submission: workflow missing/unloadable",
			"submission_id", sub.ID, "workflow_id", sub.WorkflowID, "error", err)
		return
	}
	delete(l.missingWorkflowTicks, sub.ID)
	if !applied {
		// Lost the race to a concurrent terminal write (e.g. a cancel) — that
		// write wins, nothing more to do.
		return
	}
	l.logger.Error("submission failed: workflow missing/unloadable",
		"submission_id", sub.ID, "workflow_id", sub.WorkflowID, "consecutive_ticks", missingWorkflowFailThreshold)
}

// advanceWaiting transitions WAITING StepInstances to READY (deps met) or SKIPPED (blocked).
func (l *Loop) advanceWaiting(ctx context.Context, affected map[string]bool) error {
	waiting, err := l.store.ListStepsByState(ctx, model.StepStateWaiting)
	if err != nil {
		return err
	}
	if len(waiting) == 0 {
		return nil
	}

	// Group by submission to load sibling steps once per submission.
	bySubmission := make(map[string][]*model.StepInstance)
	for _, si := range waiting {
		bySubmission[si.SubmissionID] = append(bySubmission[si.SubmissionID], si)
	}

	for subID, steps := range bySubmission {
		sub, err := l.cache.getSubmission(ctx, l.store, subID)
		if err != nil || sub == nil {
			l.logger.Error("get submission for advance", "submission_id", subID, "error", err)
			continue
		}

		// A terminal submission (COMPLETED/FAILED/CANCELLED) can never make
		// progress: these WAITING step instances are orphans (e.g. a cancel
		// whose cascade missed them). Terminalize them once instead of
		// re-selecting and re-attempting them every tick (#128).
		if sub.State.IsTerminal() {
			for _, si := range steps {
				l.orphanedByTerminalSubmission(ctx, si, sub)
			}
			continue
		}

		// Load all step instances for this submission to check dependencies.
		allSteps, err := l.cache.listStepsBySubmission(ctx, l.store, subID)
		if err != nil {
			l.logger.Error("list steps for submission", "submission_id", subID, "error", err)
			continue
		}
		stepByStepID := make(map[string]*model.StepInstance)
		for _, s := range allSteps {
			stepByStepID[s.StepID] = s
		}

		// Load workflow to get step dependencies.
		wf := l.getWorkflowOrFail(ctx, sub, "advance")
		if wf == nil {
			continue
		}
		stepDefs := make(map[string]*model.Step)
		for i := range wf.Steps {
			stepDefs[wf.Steps[i].ID] = &wf.Steps[i]
		}

		for _, si := range steps {
			stepDef := stepDefs[si.StepID]
			if stepDef == nil {
				continue
			}

			satisfied, blocked := areStepDependenciesSatisfied(stepDef.DependsOn, stepByStepID)

			if blocked {
				now := time.Now().UTC()
				si.State = model.StepStateSkipped
				si.CompletedAt = &now
				if err := l.updateStepInstance(ctx, si); err != nil {
					l.logger.Error("skip step", "si_id", si.ID, "error", err)
					continue
				}
				l.logger.Info("step skipped (dependency blocked)", "si_id", si.ID, "step_id", si.StepID)
				affected[subID] = true
			} else if satisfied {
				si.State = model.StepStateReady
				if err := l.updateStepInstance(ctx, si); err != nil {
					l.logger.Error("ready step", "si_id", si.ID, "error", err)
					continue
				}
				l.logger.Debug("step ready", "si_id", si.ID, "step_id", si.StepID)
				affected[subID] = true
			}
		}
	}

	return nil
}

// areStepDependenciesSatisfied checks whether all upstream step dependencies are met.
//
// Per CWL v1.2, there is no "skip cascade": a SKIPPED (when-false) producer
// yields null outputs, and its consumers still run — gated only by their own
// `when` condition. Only a FAILED dependency blocks (and cascades) the consumer.
func areStepDependenciesSatisfied(dependsOn []string, stepByStepID map[string]*model.StepInstance) (satisfied bool, blocked bool) {
	if len(dependsOn) == 0 {
		return true, false
	}
	for _, depStepID := range dependsOn {
		dep, ok := stepByStepID[depStepID]
		if !ok {
			return false, true
		}
		switch dep.State {
		case model.StepStateFailed:
			return false, true
		case model.StepStateCompleted, model.StepStateSkipped:
			continue
		default:
			return false, false
		}
	}
	return true, false
}

// dispatchReady dispatches READY StepInstances by resolving inputs and creating Tasks.
func (l *Loop) dispatchReady(ctx context.Context, affected map[string]bool) error {
	ready, err := l.store.ListStepsByState(ctx, model.StepStateReady)
	if err != nil {
		return err
	}

	for _, si := range ready {
		sub, err := l.cache.getSubmission(ctx, l.store, si.SubmissionID)
		if err != nil || sub == nil {
			l.logger.Error("get submission for dispatch", "si_id", si.ID, "error", err)
			continue
		}

		// A terminal submission can never make progress: this READY step
		// instance is an orphan. Terminalize it once instead of re-attempting
		// dispatch every tick (#128).
		if sub.State.IsTerminal() {
			l.orphanedByTerminalSubmission(ctx, si, sub)
			continue
		}

		// A submission with server-side pre-staging still in flight must not
		// dispatch: its inputs may still carry ws:// locations, and a
		// dispatched task never gets the submitter's credential to resolve
		// them itself (addUserToken only embeds it when l.wsStager == nil —
		// passthrough mode). Defer this step to a later tick; pre-staging
		// either completes (rewriting the inputs to file://, after which this
		// same READY step dispatches normally) or exhausts its retries and
		// FAILs the submission (prestageFailThreshold, see workspace.go),
		// at which point the terminal check above orphans it instead (#267).
		if l.wsStager != nil && sub.PrestageStartedAt != nil && sub.PrestageCompletedAt == nil {
			continue
		}

		wf := l.getWorkflowOrFail(ctx, sub, "dispatch")
		if wf == nil {
			continue
		}
		if err := l.dispatchStep(ctx, si, wf, sub); err != nil {
			l.logger.Error("dispatch step", "si_id", si.ID, "step_id", si.StepID, "error", err)
		}
		affected[si.SubmissionID] = true
	}

	return nil
}

// dispatchStep handles dispatching a single READY StepInstance.
// It resolves inputs, evaluates conditions, creates Tasks, and submits to executors.
// After completion, the StepInstance is either DISPATCHED (async), COMPLETED, FAILED, or SKIPPED.
func (l *Loop) dispatchStep(ctx context.Context, si *model.StepInstance, wf *model.Workflow, sub *model.Submission) error {
	// A service step is started at most once: CreateTask, the submit and the
	// step update are separate writes, so a READY service step may already
	// own a task (the step update failed, or the server stopped in between).
	// Adopt that task instead of creating a second one; checked first, so
	// nothing below can fail the step under a task that is still live.
	if svcStep := findStep(wf, si.StepID); svcStep != nil && svcStep.Hints != nil && svcStep.Hints.Service != nil {
		if adopted, err := l.adoptServiceTask(ctx, si); adopted || err != nil {
			return err
		}
	}

	// Check token expiry.
	if !sub.TokenExpiry.IsZero() && time.Now().After(sub.TokenExpiry) {
		now := time.Now().UTC()
		si.State = model.StepStateFailed
		si.Error = fmt.Sprintf("submission token expired at %s", sub.TokenExpiry.Format(time.RFC3339))
		si.CompletedAt = &now
		l.logger.Warn("step failed due to token expiry", "si_id", si.ID, "submission_id", sub.ID)
		return l.updateStepInstance(ctx, si)
	}

	// Find the step definition.
	step := findStep(wf, si.StepID)
	if step == nil {
		return fmt.Errorf("step %s not found in workflow %s", si.StepID, wf.ID)
	}

	// Build upstream outputs from completed sibling StepInstances.
	allSteps, err := l.cache.listStepsBySubmission(ctx, l.store, si.SubmissionID)
	if err != nil {
		return fmt.Errorf("list sibling steps: %w", err)
	}
	stepOutputs := make(map[string]map[string]any)
	for _, s := range allSteps {
		if s.State == model.StepStateCompleted && s.Outputs != nil {
			stepOutputs[s.StepID] = s.Outputs
		}
	}

	// Merge workflow input defaults.
	// A mark in submitted inputs or defaults is never trusted (contents.go).
	mergedInputs := withoutMarks(MergeWorkflowInputDefaults(wf, sub.Inputs))
	files := l.serverFilePolicy(ctx, sub)
	mergedInputs, workflowSecondary := ResolveWorkflowSecondaryFiles(wf, mergedInputs, "", files, l.inheritedSecondaryFiles(ctx, sub))
	mergedInputs, workflowContents := ResolveWorkflowLoadContents(wf, mergedInputs, "", files, l.inheritedContentsInputs(ctx, sub))

	// Evaluate 'when' condition for non-scatter steps.
	// For scatter steps, the 'when' condition is evaluated per-iteration inside
	// dispatchScatterStep, not at the step level.
	if step.When != "" && len(step.Scatter) == 0 {
		shouldRun, err := l.evaluateWhenConditionFromSteps(step, mergedInputs, stepOutputs, files)
		if err != nil {
			// CWL spec: non-boolean 'when' expressions must fail the step.
			now := time.Now().UTC()
			si.State = model.StepStateFailed
			si.Error = fmt.Sprintf("when condition evaluation: %v", err)
			si.CompletedAt = &now
			l.logger.Error("when condition evaluation failed", "si_id", si.ID, "error", err)
			return l.updateStepInstance(ctx, si)
		} else if !shouldRun {
			now := time.Now().UTC()
			si.State = model.StepStateSkipped
			si.Outputs = make(map[string]any)
			si.CompletedAt = &now
			l.logger.Info("step skipped (when condition false)", "si_id", si.ID, "step_id", si.StepID)
			return l.updateStepInstance(ctx, si)
		}
	}

	// Create a temporary task to use with populateToolAndJob (which expects a Task).
	// This is used to resolve Tool/Job which are then propagated to real Tasks.
	tmpTask := &model.Task{
		SubmissionID: si.SubmissionID,
		StepID:       si.StepID,
		Inputs:       map[string]any{},
		Outputs:      map[string]any{},
	}

	// Build tasksByStepID for backward-compat with populateToolAndJob.
	// Use a synthetic task map built from step instance outputs.
	tasksByStep := buildSyntheticTasksByStep(allSteps)

	var populateErr error
	if err := l.populateToolAndJob(tmpTask, step, wf, mergedInputs, tasksByStep, files); err != nil {
		// The step needs the contents of a file the server does not read
		// (serverFilePolicy, or not a local file): fail it, no fallback.
		if errors.Is(err, serverfs.ErrNotPermitted) || errors.Is(err, cwlexpr.ErrContentsUnavailable) {
			now := time.Now().UTC()
			si.State = model.StepStateFailed
			si.Error = fmt.Sprintf("resolve inputs: %v", err)
			si.CompletedAt = &now
			l.logger.Warn("step failed: contents of a file not available to the server", "si_id", si.ID)
			return l.updateStepInstance(ctx, si)
		}
		// A workflow with a CWL document always runs through the parsed
		// tool: a step whose tool cannot be resolved fails. Only a workflow
		// without one (built in-process, never registered through the API)
		// falls back to the legacy _base_command task.
		if wf.RawCWL != "" {
			now := time.Now().UTC()
			si.State = model.StepStateFailed
			si.Error = fmt.Sprintf("resolve tool: %v", err)
			si.CompletedAt = &now
			l.logger.Error("failed to resolve tool for step", "si_id", si.ID, "error", err)
			return l.updateStepInstance(ctx, si)
		}
		populateErr = err
		l.logger.Warn("failed to populate Tool/Job, falling back to legacy mode",
			"si_id", si.ID, "error", err)
	}
	sc := newStepContents(step, workflowContents, workflowSecondary, mergedInputs, tmpTask.Job)

	// Evaluate ResourceRequirement (including expressions) into the hints so
	// the preflight and CheckoutTask see what the worker will enforce (#324).
	// Scatter steps are evaluated per iteration in dispatchScatterStep: the
	// template job still holds whole arrays for the scattered inputs.
	hinter := l.newResourceHinter(si, tmpTask)
	if len(step.Scatter) == 0 {
		hinter.apply(tmpTask)
	}

	// A Shock image (DockerRequirement.dockerPull shock://... + gowe:Image)
	// is read from the final merged tool, after the workflow, step and job
	// requirements were merged into it: any inconsistency fails the step
	// before a task exists. Every task of the step gets it (scatter
	// iterations clone the template's hints).
	if populateErr == nil && tmpTask.Tool != nil && !isSubWorkflow(tmpTask.Tool) && !isExpressionTool(tmpTask.Tool) {
		image, err := toolShockImage(tmpTask.Tool)
		if err != nil {
			return l.failStepShockImage(ctx, si, sub, err.Error())
		}
		if image != nil {
			if tmpTask.RuntimeHints == nil {
				tmpTask.RuntimeHints = &model.RuntimeHints{}
			}
			tmpTask.RuntimeHints.Image = image
		}
		// Fetch datasets (gowe:ResourceData mode: fetch), the same way: the
		// final merged tool must declare exactly the tool's own (a
		// workflow, step or job requirement may not add, change or remove
		// one); populateToolAndJob put those in RequiredDatasets, after the
		// other datasets. One Shock host for the image and the datasets
		// (checked by the parser function).
		fetch, err := parser.FetchDatasetsFromTool(tmpTask.Tool)
		if err != nil {
			return l.failStepShockImage(ctx, si, sub, err.Error())
		}
		if !slices.Equal(fetch, tmpTask.RuntimeHints.FetchDatasets()) {
			return l.failStepShockImage(ctx, si, sub, "the tool's fetch datasets (gowe:ResourceData mode: fetch) differ from those of the tool as registered: "+
				"a workflow, step or job requirement may not add, change or remove a fetch dataset")
		}
		if image != nil {
			tmpTask.RuntimeHints.ArtifactHost = image.Host
		}
		if len(fetch) > 0 {
			tmpTask.RuntimeHints.ArtifactHost = fetch[0].Host
			tmpTask.RuntimeHints.NeedsSquashFS = true
		}
	}

	// Determine executor type.
	execType := l.determineExecutorType(step, sub)

	// A step whose tool runs a Shock image or has a fetch dataset runs only
	// on the worker executor, like a service step: only a worker fetches
	// them. A server that forces another executor, or an executor hint
	// other than worker / container, fails the step before any task exists;
	// otherwise the executor IS worker, whatever the online workers (the
	// task waits QUEUED for a worker that can fetch from the host).
	if hasShockArtifacts(tmpTask) {
		if reason := shockImageExecutorRefusal(l.config.ForceExecutor, step.Hints); reason != "" {
			return l.failStepShockImage(ctx, si, sub, reason)
		}
		execType = model.ExecutorTypeWorker
	}

	// A step that requires worker labels (gowe:Execution.labels) runs only on
	// the worker executor: without the pin it could fall back to local when
	// no worker is online. A forced or hinted other executor fails the step
	// before any task exists; otherwise its task waits QUEUED for a worker
	// with the labels (no fallback).
	if stepLabels(step) != "" {
		if reason := labelsExecutorRefusal(l.config.ForceExecutor, step.Hints); reason != "" {
			return l.failStepLabels(ctx, si, sub, reason)
		}
		execType = model.ExecutorTypeWorker
	}

	// A service step (gowe:Service) runs only on the worker executor: never
	// inside the scheduler tick on the server host (local), nor anywhere
	// else. A server that forces another executor, or an executor hint other
	// than worker / container, fails the step permanently before any task
	// exists; otherwise the executor IS worker, whatever the default
	// executor or the online workers. The worker-group check below then runs
	// for it like for any worker task.
	if step.Hints != nil && step.Hints.Service != nil {
		if reason := serviceExecutorRefusal(l.config.ForceExecutor, step.Hints.ExecutorType); reason != "" {
			return l.failStepServiceExecutor(ctx, si, sub, reason)
		}
		execType = model.ExecutorTypeWorker
	}

	// A container step that is not on the worker executor only because no
	// worker is online waits while the server or its group is paused: the
	// workers may be stopped for a rollout, and it must not run elsewhere (or
	// be refused there) meanwhile. It stays READY, before anything is
	// created, so after the pause its executor is chosen as usual.
	if execType != model.ExecutorTypeWorker && !isSubWorkflow(tmpTask.Tool) && !isExpressionTool(tmpTask.Tool) &&
		l.promotable(step) && l.workerCapabilities().OnlineCount == 0 {
		if group := resolveWorkerGroup(tmpTask.RuntimeHints, step, sub); l.pause().Covers(group) {
			l.logger.Debug("holding container step: queue paused and no worker online",
				"si_id", si.ID, "step_id", si.StepID, "group", group)
			return nil
		}
	}

	// A server host executor (local, container, apptainer, unknown types)
	// runs the step as a process of the server account: only admins, and
	// the anonymous user for the types --anonymous-executors lists, may use
	// one. Authoritative, before any task row exists (scatter steps
	// included: they share execType); the step fails like a worker-group
	// denial. Sub-workflow proxies (their child submission's own steps pass
	// through here) and ExpressionTools (evaluated inline by the scheduler)
	// are not refused.
	if model.IsServerHostExecutor(execType) && !isSubWorkflow(tmpTask.Tool) && !isExpressionTool(tmpTask.Tool) &&
		!l.HostExecutorAllowed(sub.SubmittedBy, execType) {
		return l.failStepHostExecutor(ctx, si, sub, execType)
	}

	// A service identity has no BV-BRC token and may never use the BV-BRC
	// executor (never the server's own account). Authoritative, before any
	// task row exists: the step fails like a worker-group denial, so no task
	// reaches the executor. Checked for every step that resolves to bvbrc,
	// scatter steps, sub-workflow proxies and ExpressionTools included (fail
	// closed; the submission handler refuses such workflows up front).
	if execType == model.ExecutorTypeBVBRC && model.IsServiceUsername(sub.SubmittedBy) {
		return l.failStepServiceBVBRC(ctx, si, sub)
	}

	// Worker-group access (#261): the submitter must be allowed to use the
	// group the step's tasks would be routed to. Checked before the capacity
	// preflight (a denial is permanent, not worth deferring) and before any
	// task row exists: a QUEUED worker task is visible to CheckoutTask the
	// moment it is stored. Only tasks the worker executor routes by group are
	// checked; sub-workflow proxies (their child submission's own steps pass
	// through here) and ExpressionTools (run inline) are not.
	if execType == model.ExecutorTypeWorker && !isSubWorkflow(tmpTask.Tool) && !isExpressionTool(tmpTask.Tool) {
		group := resolveWorkerGroup(tmpTask.RuntimeHints, step, sub)
		if !l.groupPolicy.Allowed(sub.SubmittedBy, group) {
			return l.failStepGroupDenied(ctx, si, sub, group)
		}
	}

	// Pre-flight check: if executor is "worker", verify a capable worker exists.
	// Not for a service step: its task waits in the queue until a
	// service-mode worker of its group takes it, which the preflight's
	// capacity (ordinary workers only) cannot tell. Nor for a step with a
	// Shock image or a fetch dataset: its task waits, as a service's does, for a worker that
	// can fetch from the Shock host. Nor for a step that requires worker
	// labels: its task waits for a worker with them.
	if execType == model.ExecutorTypeWorker && l.config.PreflightDeferralTicks > 0 &&
		(step.Hints == nil || step.Hints.Service == nil) && !hasShockArtifacts(tmpTask) && stepLabels(step) == "" {
		caps := l.workerCapabilities()
		var req cwltool.ResourceRequest
		if len(step.Scatter) == 0 && tmpTask.RuntimeHints != nil {
			req = cwltool.ResourceRequest{Cores: tmpTask.RuntimeHints.Cores, RamMB: tmpTask.RuntimeHints.RamMB}
		}
		canMatch, reason := canMatchTask(caps, l.preflightHints(tmpTask, step, sub, caps, req), populateErr == nil && needsHostTools(tmpTask))
		if !canMatch {
			return l.deferOrFailPreflight(ctx, si, resolveWorkerGroup(tmpTask.RuntimeHints, step, sub), reason)
		}
		// Worker can match — clear any prior deferral.
		delete(l.deferredSteps, si.ID)
	}

	// InplaceUpdateRequirement requires in-process filesystem sharing between
	// workflow steps. Server mode (both local and worker executors) stages outputs
	// through the store, breaking the in-place mutation contract. Reject with a
	// clear unsupported signal so cwltest classifies this as "unsupported" (exit 33).
	if hasInplaceUpdateReq(tmpTask.Tool) {
		now := time.Now().UTC()
		si.State = model.StepStateFailed
		si.CompletedAt = &now
		reason := "InplaceUpdateRequirement is not supported in server execution mode"
		l.unsupportedSteps[si.ID] = reason
		l.logger.Warn("unsupported requirement", "requirement", "InplaceUpdateRequirement", "si_id", si.ID)
		return l.updateStepInstance(ctx, si)
	}

	// Sub-workflow dispatch.
	if isSubWorkflow(tmpTask.Tool) {
		if len(step.Scatter) > 0 {
			return l.dispatchScatterSubWorkflow(ctx, si, tmpTask, step, wf, sub, mergedInputs, tasksByStep, stepOutputs, sc)
		}
		return l.dispatchSubWorkflowStep(ctx, si, tmpTask, step, wf, sub, mergedInputs, tasksByStep, stepOutputs, sc)
	}

	// Scatter dispatch.
	if len(step.Scatter) > 0 {
		return l.dispatchScatterStep(ctx, si, tmpTask, step, wf, sub, mergedInputs, tasksByStep, stepOutputs, execType, populateErr, hinter, sc)
	}

	// ExpressionTool dispatch.
	if isExpressionTool(tmpTask.Tool) {
		outputs, err := l.executeExpressionTool(tmpTask, files, serverListing(files), sc.marked)
		if err == nil {
			// Materialize file/directory literals in expression tool outputs.
			outputs, err = l.materializeExpressionOutputs(ctx, sub, outputs, "exprtool-"+si.ID+"-", files)
		}
		now := time.Now().UTC()
		if err != nil {
			si.State = model.StepStateFailed
			si.Error = fmt.Sprintf("expression tool: %v", err)
			si.CompletedAt = &now
			l.logger.Error("expression tool failed", "si_id", si.ID, "error", err)
		} else {
			si.State = model.StepStateCompleted
			si.Outputs = withoutMarks(outputs)
			si.CompletedAt = &now
			l.logger.Info("expression tool completed", "si_id", si.ID)
		}
		return l.updateStepInstance(ctx, si)
	}

	// Normal CommandLineTool dispatch — create a single Task.
	task := l.createTaskFromStep(si, tmpTask, step, sub, execType, -1)

	// Resolve legacy inputs.
	if err := ResolveTaskInputs(task, step, mergedInputs, tasksByStep, nil, files); err != nil {
		now := time.Now().UTC()
		si.State = model.StepStateFailed
		si.Error = fmt.Sprintf("resolve inputs: %v", err)
		si.CompletedAt = &now
		return l.updateStepInstance(ctx, si)
	}
	// Job and Inputs are stored without marks (after both are resolved).
	sc.leaveToWorker(task, true)

	// Credential policy: token grant (blessing check), user token for
	// staging, opted-in submission secrets. A denial fails the task
	// pre-dispatch — a task that expected the token never runs without it.
	if err := l.attachCredentials(ctx, task, step, wf, sub); err != nil {
		return l.failTaskPreDispatch(ctx, task, si, err.Error())
	}

	if err := l.store.CreateTask(ctx, task); err != nil {
		// A service task the store refuses for its executor is refused on
		// every tick: fail the step permanently instead of retrying forever.
		if errors.Is(err, store.ErrServiceNotWorker) {
			return l.failStepServiceExecutor(ctx, si, sub, err.Error())
		}
		// The submission was deleted or ended after this tick read it: there
		// is nothing to dispatch (its step instance is gone or orphaned).
		if errors.Is(err, store.ErrServiceSubmissionGone) {
			l.logger.Debug("service task not created: submission deleted or ended meanwhile",
				"si_id", si.ID, "submission_id", si.SubmissionID, "error", err)
			return nil
		}
		// The store's storage-credential guard disagrees with attachCredentials
		// (or the submission's storage token changed meanwhile): it would refuse
		// the task on every tick, so the step fails now.
		if errors.Is(err, store.ErrStorageCredentialNotServiceImage) || errors.Is(err, store.ErrStorageCredentialNotService) ||
			errors.Is(err, store.ErrStorageCredentialNotSubmissions) {
			return l.failStepStorageCredential(ctx, si, sub, err)
		}
		return fmt.Errorf("create task: %w", err)
	}

	// Submit to executor.
	l.submitAndUpdateTask(ctx, task)

	// Update step instance state based on task outcome.
	si.State = model.StepStateDispatched
	if task.State.IsTerminal() {
		now := time.Now().UTC()
		if task.State == model.TaskStateSuccess {
			si.State = model.StepStateCompleted
			si.Outputs = task.Outputs
		} else {
			si.State = model.StepStateFailed
		}
		si.CompletedAt = &now
	}

	return l.updateStepInstance(ctx, si)
}

// resolveWorkerGroup resolves the worker group a task created from step
// will carry, with the precedence createTaskFromStep applies: the tool's own
// hints, then the step's gowe:Execution.worker_group, then the submission
// label (`gowe submit --group`). Empty means the default group.
func resolveWorkerGroup(hints *model.RuntimeHints, step *model.Step, sub *model.Submission) string {
	if hints != nil && hints.WorkerGroup != "" {
		return hints.WorkerGroup
	}
	if step != nil && step.Hints != nil && step.Hints.WorkerGroup != "" {
		return step.Hints.WorkerGroup
	}
	if sub != nil && sub.Labels != nil {
		return sub.Labels["worker_group"]
	}
	return ""
}

// preflightHints builds the hints the dispatch preflight checks for a step.
// The template task carries no worker group (createTaskFromStep adds it from
// the step hints or the submission label), so the preflight resolves the
// effective group here and checks capacity against that group's workers,
// not against "default" or every online worker (#324).
//
// Capacity (req) is only checked when the effective group has online
// workers: with none online nothing can be said about fit, so the preflight
// keeps its pre-#324 group-less semantics and the stuck-task detector owns
// the "group offline" case. With the group online the step is checked as
// CheckoutTask will see it (group, capacity, prestage, GPU) so a task no
// worker in its group can ever take fails here with the reason, instead of
// sitting QUEUED forever.
func (l *Loop) preflightHints(tmpTask *model.Task, step *model.Step, sub *model.Submission,
	caps *WorkerCapabilities, req cwltool.ResourceRequest) *model.RuntimeHints {
	hints := cloneRuntimeHints(tmpTask.RuntimeHints)
	hints.Cores, hints.RamMB = 0, 0
	group := resolveWorkerGroup(tmpTask.RuntimeHints, step, sub)
	if group == "" {
		group = defaultWorkerGroupKey
	}
	if caps.Groups[group] == 0 {
		return hints
	}
	hints.WorkerGroup = group
	hints.Cores, hints.RamMB = req.Cores, req.RamMB
	return hints
}

// failStepGroupDenied fails si because its submitter may not use the worker
// group its tasks would be routed to (#261). Like a preflight failure at its
// bound, the step is FAILED with the reason and no task is created, so
// nothing can reach a worker and there is no task for the retry phase to
// resubmit; finalize then FAILs the submission with the step's reason.
func (l *Loop) failStepGroupDenied(ctx context.Context, si *model.StepInstance, sub *model.Submission, group string) error {
	if group == "" {
		group = defaultWorkerGroupKey
	}
	delete(l.deferredSteps, si.ID)
	now := time.Now().UTC()
	si.State = model.StepStateFailed
	si.Error = groupacl.DeniedReason(sub.SubmittedBy, group)
	si.CompletedAt = &now
	l.logger.Warn("step failed: worker group not allowed for submitter",
		"submission_id", sub.ID, "si_id", si.ID, "step_id", si.StepID,
		"user", sub.SubmittedBy, "worker_group", group)
	return l.updateStepInstance(ctx, si)
}

// failStepServiceBVBRC fails si because its submitter is a service identity
// and the step would run on the BV-BRC executor. Same mechanism as
// failStepGroupDenied: FAILED with the reason, no task created; finalize then
// FAILs the submission with the step's reason.
func (l *Loop) failStepServiceBVBRC(ctx context.Context, si *model.StepInstance, sub *model.Submission) error {
	delete(l.deferredSteps, si.ID)
	now := time.Now().UTC()
	si.State = model.StepStateFailed
	si.Error = model.ServiceBVBRCDenied
	si.CompletedAt = &now
	l.logger.Warn("step failed: service identities cannot use the BV-BRC executor",
		"submission_id", sub.ID, "si_id", si.ID, "step_id", si.StepID, "user", sub.SubmittedBy)
	return l.updateStepInstance(ctx, si)
}

// failStepHostExecutor fails si because its submitter may not use the
// server host executor execType (HostExecutorAllowed). Same mechanism as
// failStepGroupDenied: FAILED with model.HostExecutorDenied, no task
// created; finalize then FAILs the submission with the step's reason.
func (l *Loop) failStepHostExecutor(ctx context.Context, si *model.StepInstance, sub *model.Submission, execType model.ExecutorType) error {
	delete(l.deferredSteps, si.ID)
	now := time.Now().UTC()
	si.State = model.StepStateFailed
	si.Error = model.HostExecutorDenied
	si.CompletedAt = &now
	l.logger.Warn("step failed: server host executor not allowed for submitter",
		"submission_id", sub.ID, "si_id", si.ID, "step_id", si.StepID,
		"user", sub.SubmittedBy, "executor", execType)
	return l.updateStepInstance(ctx, si)
}

// serviceExecutorRefusal returns why a service step may not run with the
// server's forced executor force or the step's executor hint hint, or ""
// when it runs on the worker executor: force unset or worker, and hint
// unset, worker or container (container describes how a tool runs, not
// where).
func serviceExecutorRefusal(force string, hint model.ExecutorType) string {
	if force != "" && model.ExecutorType(force) != model.ExecutorTypeWorker {
		return fmt.Sprintf("a service step runs only on the worker executor; the server forces executor %q (--force-executor)", force)
	}
	switch hint {
	case "", model.ExecutorTypeWorker, model.ExecutorTypeContainer:
		return ""
	}
	return fmt.Sprintf("a service step runs only on the worker executor; its gowe:Execution.executor is %q", hint)
}

// toolShockImage returns the Shock image of a final merged tool document
// (parser.ImageSpecFromTool, which the worker applies again), nil when it
// has none.
func toolShockImage(tool map[string]any) (*model.ImageSpec, error) {
	return parser.ImageSpecFromTool(tool)
}

// hasShockImage reports whether task (a template or a task) runs a Shock
// image (RuntimeHints.Image).
func hasShockImage(task *model.Task) bool {
	return task.RuntimeHints != nil && task.RuntimeHints.Image != nil
}

// hasFetchDatasets reports whether task (a template or a task) has a fetch
// dataset (RuntimeHints.RequiredDatasets with mode fetch).
func hasFetchDatasets(task *model.Task) bool {
	return len(task.RuntimeHints.FetchDatasets()) > 0
}

// hasShockArtifacts reports whether task runs a Shock image or has a fetch
// dataset: something only a worker fetches from Shock, with the task's
// credential.
func hasShockArtifacts(task *model.Task) bool {
	return hasShockImage(task) || hasFetchDatasets(task)
}

// shockImageExecutorRefusal is the reason a step with a Shock image or a
// fetch dataset cannot run: the server forces an executor other than
// worker, or the step's gowe:Execution.executor names one other than
// worker / container. "" when it may run (on the worker executor).
func shockImageExecutorRefusal(force string, hints *model.StepHints) string {
	if force != "" && model.ExecutorType(force) != model.ExecutorTypeWorker {
		return fmt.Sprintf("a step whose image or fetch dataset is a Shock node runs only on the worker executor; the server forces executor %q (--force-executor)", force)
	}
	if hints == nil {
		return ""
	}
	switch hints.ExecutorType {
	case "", model.ExecutorTypeWorker, model.ExecutorTypeContainer:
		return ""
	}
	return fmt.Sprintf("a step whose image or fetch dataset is a Shock node runs only on the worker executor; its gowe:Execution.executor is %q", hints.ExecutorType)
}

// stepLabels returns the worker labels a step's tasks require (canonical,
// "" for none).
func stepLabels(step *model.Step) string {
	if step == nil || step.Hints == nil {
		return ""
	}
	return step.Hints.Labels
}

// labelsExecutorRefusal is the reason a step that requires worker labels
// cannot run: the server forces an executor other than worker, or the
// step's gowe:Execution.executor names one other than worker / container
// (the parser refuses that at registration). "" when it may run.
func labelsExecutorRefusal(force string, hints *model.StepHints) string {
	if force != "" && model.ExecutorType(force) != model.ExecutorTypeWorker {
		return fmt.Sprintf("a step that requires worker labels runs only on the worker executor; the server forces executor %q (--force-executor)", force)
	}
	if hints == nil {
		return ""
	}
	switch hints.ExecutorType {
	case "", model.ExecutorTypeWorker, model.ExecutorTypeContainer:
		return ""
	}
	return fmt.Sprintf("a step that requires worker labels runs only on the worker executor; its gowe:Execution.executor is %q", hints.ExecutorType)
}

// failStepLabels fails si because it requires worker labels and would not
// run on the worker executor. Same mechanism as failStepShockImage: FAILED
// with the reason, no task created.
func (l *Loop) failStepLabels(ctx context.Context, si *model.StepInstance, sub *model.Submission, reason string) error {
	delete(l.deferredSteps, si.ID)
	now := time.Now().UTC()
	si.State = model.StepStateFailed
	si.Error = reason
	si.CompletedAt = &now
	l.logger.Warn("step failed: worker labels need the worker executor",
		"submission_id", sub.ID, "si_id", si.ID, "step_id", si.StepID, "reason", reason)
	return l.updateStepInstance(ctx, si)
}

// failStepShockImage fails si because of its tool's Shock image or fetch
// datasets: an inconsistent declaration of the merged tool, or an executor
// other than worker. Same mechanism as failStepServiceExecutor: FAILED with the
// reason, no task created.
func (l *Loop) failStepShockImage(ctx context.Context, si *model.StepInstance, sub *model.Submission, reason string) error {
	delete(l.deferredSteps, si.ID)
	now := time.Now().UTC()
	si.State = model.StepStateFailed
	si.Error = reason
	si.CompletedAt = &now
	l.logger.Warn("step failed: Shock image or fetch dataset",
		"submission_id", sub.ID, "si_id", si.ID, "step_id", si.StepID, "reason", reason)
	return l.updateStepInstance(ctx, si)
}

// failStepServiceExecutor fails si because it is a service step that would
// not run on the worker executor (serviceExecutorRefusal gives reason). Same
// mechanism as failStepGroupDenied: FAILED with the reason, no task created;
// finalize then FAILs the submission with the step's reason.
func (l *Loop) failStepServiceExecutor(ctx context.Context, si *model.StepInstance, sub *model.Submission, reason string) error {
	delete(l.deferredSteps, si.ID)
	now := time.Now().UTC()
	si.State = model.StepStateFailed
	si.Error = reason
	si.CompletedAt = &now
	l.logger.Warn("step failed: a service step runs only on the worker executor",
		"submission_id", sub.ID, "si_id", si.ID, "step_id", si.StepID, "reason", reason)
	return l.updateStepInstance(ctx, si)
}

// failStepStorageCredential fails step si because the store refused its
// task's storage credential (err names no credential value).
func (l *Loop) failStepStorageCredential(ctx context.Context, si *model.StepInstance, sub *model.Submission, err error) error {
	delete(l.deferredSteps, si.ID)
	now := time.Now().UTC()
	si.State = model.StepStateFailed
	si.Error = "the task's storage credential was refused: " + err.Error()
	si.CompletedAt = &now
	l.logger.Warn("step failed: the store refused the task's storage credential",
		"submission_id", sub.ID, "si_id", si.ID, "step_id", si.StepID, "error", err)
	return l.updateStepInstance(ctx, si)
}

// adoptServiceTask looks for a non-terminal task of the service step si
// (a task created by an earlier dispatch whose step update did not land:
// a failed write, or a server stop between CreateTask and the step update).
// When there is one, no second task is created: the step is set DISPATCHED
// (RUNNING when the task already runs), as the normal dispatch path and
// advanceSteps would have left it, and adopted is true. When the step has
// tasks and all are terminal, no task is created either (a service is never
// started again): the step is set FAILED with the reason (SKIPPED when every
// task is SKIPPED), as the step-failing helpers above do, and adopted is
// true. A listing error leaves the step READY for the next tick (no task is
// created either).
func (l *Loop) adoptServiceTask(ctx context.Context, si *model.StepInstance) (adopted bool, err error) {
	tasks, err := l.store.ListTasksByStepInstance(ctx, si.ID)
	if err != nil {
		return false, fmt.Errorf("list tasks of service step %s: %w", si.ID, err)
	}
	for _, t := range tasks {
		if t.State.IsTerminal() {
			continue
		}
		si.State = model.StepStateDispatched
		if t.State == model.TaskStateRunning {
			si.State = model.StepStateRunning
		}
		l.logger.Warn("service step already has a task: adopting it instead of creating another",
			"submission_id", si.SubmissionID, "si_id", si.ID, "step_id", si.StepID,
			"task_id", t.ID, "task_state", t.State)
		return true, l.updateStepInstance(ctx, si)
	}
	if len(tasks) == 0 {
		return false, nil
	}

	// Every task of the step has ended: the service is not started again.
	allSkipped := true
	for _, t := range tasks {
		if t.State != model.TaskStateSkipped {
			allSkipped = false
		}
	}
	last := tasks[len(tasks)-1]
	delete(l.deferredSteps, si.ID)
	now := time.Now().UTC()
	si.State = model.StepStateFailed
	if allSkipped {
		si.State = model.StepStateSkipped
	}
	si.Error = fmt.Sprintf("service task %s already ended (%s); %s", last.ID, last.State, model.ServiceNotRerun)
	si.CompletedAt = &now
	l.logger.Warn("service step's task already ended: not starting the service again",
		"submission_id", si.SubmissionID, "si_id", si.ID, "step_id", si.StepID,
		"task_id", last.ID, "task_state", last.State, "step_state", si.State)
	return true, l.updateStepInstance(ctx, si)
}

// deferOrFailPreflight records one more preflight deferral for si. Below
// PreflightDeferralTicks the step stays READY for the next tick; at the
// bound it is FAILED with the reason. While the server or group (the step's
// worker group) is paused the step stays READY without counting, and the
// count starts again after the pause: the group's workers may be stopped for
// a rollout.
func (l *Loop) deferOrFailPreflight(ctx context.Context, si *model.StepInstance, group, reason string) error {
	if l.pause().Covers(group) {
		delete(l.deferredSteps, si.ID)
		l.logger.Debug("deferring step dispatch: queue paused",
			"si_id", si.ID, "step_id", si.StepID, "group", group, "reason", reason)
		return nil
	}
	l.deferredSteps[si.ID]++
	count := l.deferredSteps[si.ID]
	if count >= l.config.PreflightDeferralTicks {
		delete(l.deferredSteps, si.ID)
		now := time.Now().UTC()
		si.State = model.StepStateFailed
		si.Error = fmt.Sprintf("no capable worker: %s (deferred %d ticks)", reason, count)
		si.CompletedAt = &now
		l.logger.Error("step failed: no capable worker",
			"si_id", si.ID, "step_id", si.StepID, "reason", reason,
			"deferred_ticks", count)
		return l.updateStepInstance(ctx, si)
	}
	if count == 1 {
		l.logger.Warn("deferring step dispatch: no capable worker",
			"si_id", si.ID, "step_id", si.StepID, "reason", reason)
	} else {
		l.logger.Debug("deferring step dispatch: no capable worker",
			"si_id", si.ID, "step_id", si.StepID, "reason", reason,
			"deferred_ticks", count)
	}
	return nil // Leave step in READY for next tick.
}

// dispatchScatterStep handles scatter dispatch for CommandLineTools and ExpressionTools.
// Creates N Tasks (one per scatter combination) and executes them.
func (l *Loop) dispatchScatterStep(ctx context.Context, si *model.StepInstance, tmpTask *model.Task,
	step *model.Step, wf *model.Workflow, sub *model.Submission,
	mergedInputs map[string]any, tasksByStep map[string]*model.Task,
	stepOutputs map[string]map[string]any, execType model.ExecutorType, populateErr error,
	hinter *resourceHinter, sc *stepContents) error {

	l.logger.Info("dispatching scatter step",
		"si_id", si.ID, "step_id", si.StepID,
		"scatter", step.Scatter, "method", step.ScatterMethod)

	method := step.ScatterMethod
	if method == "" {
		if len(step.Scatter) == 1 {
			method = "dotproduct"
		} else {
			method = "nested_crossproduct"
		}
	}

	scatterArrays := make(map[string][]any)
	for _, scatterInput := range step.Scatter {
		value := tmpTask.Job[scatterInput]
		arr, ok := toAnySlice(value)
		if !ok {
			now := time.Now().UTC()
			si.State = model.StepStateFailed
			if populateErr != nil {
				// Most common root cause: job-input resolution (e.g. a
				// step-level pickValue error) failed earlier, so the scatter
				// input never got its real (array) value.
				si.Error = fmt.Sprintf("scatter input %q: input resolution failed: %v", scatterInput, populateErr)
			} else {
				si.Error = fmt.Sprintf("scatter input %q is not an array (got %T)", scatterInput, value)
			}
			si.CompletedAt = &now
			return l.updateStepInstance(ctx, si)
		}
		scatterArrays[scatterInput] = arr
	}

	var combinations []map[string]any
	switch method {
	case "dotproduct":
		combinations = scatterDotProduct(tmpTask.Job, step.Scatter, scatterArrays)
	case "flat_crossproduct":
		combinations = scatterFlatCrossProduct(tmpTask.Job, step.Scatter, scatterArrays)
	case "nested_crossproduct":
		combinations = scatterFlatCrossProduct(tmpTask.Job, step.Scatter, scatterArrays)
	default:
		now := time.Now().UTC()
		si.State = model.StepStateFailed
		si.Error = fmt.Sprintf("unknown scatterMethod %q", method)
		si.CompletedAt = &now
		return l.updateStepInstance(ctx, si)
	}

	sc.forScatter(step)

	// Apply valueFrom per-iteration.
	if hasStepValueFrom(step) {
		var expressionLib []string
		if tmpTask.RuntimeHints != nil {
			expressionLib = tmpTask.RuntimeHints.ExpressionLib
		}
		for i, combo := range combinations {
			if err := applyScatterValueFrom(step, combo, mergedInputs, expressionLib, sc.marked); err != nil {
				now := time.Now().UTC()
				si.State = model.StepStateFailed
				si.Error = fmt.Sprintf("scatter iteration %d valueFrom: %v", i, err)
				si.CompletedAt = &now
				return l.updateStepInstance(ctx, si)
			}
		}
	}

	isExprTool := isExpressionTool(tmpTask.Tool)

	// Per-iteration ResourceRequirement (#324): evaluated once here, used by
	// the preflight below and stored on each task further down. An iteration
	// that no online worker in the step's group can fit makes the whole step
	// unfinishable, so it is deferred/failed like a non-scatter step rather
	// than left QUEUED forever.
	var reqs []cwltool.ResourceRequest
	if !isExprTool {
		reqs = hinter.evaluateAll(combinations)
		if execType == model.ExecutorTypeWorker && l.config.PreflightDeferralTicks > 0 && !hasShockArtifacts(tmpTask) && stepLabels(step) == "" {
			caps := l.workerCapabilities()
			for i, req := range reqs {
				if req.Cores == 0 && req.RamMB == 0 {
					continue
				}
				if step.When != "" {
					// An iteration `when` skips needs no worker; an evaluation
					// error is reported by the dispatch loop below.
					if run, err := l.evaluateWhenForScatterIterationFromSteps(step, combinations[i], mergedInputs, stepOutputs, sc.marked); err != nil || !run {
						continue
					}
				}
				if ok, reason := canMatchTask(caps, l.preflightHints(tmpTask, step, sub, caps, req), populateErr == nil && needsHostTools(tmpTask)); !ok {
					return l.deferOrFailPreflight(ctx, si, resolveWorkerGroup(tmpTask.RuntimeHints, step, sub), fmt.Sprintf("scatter iteration %d: %s", i, reason))
				}
			}
			delete(l.deferredSteps, si.ID)
		}
	}

	si.ScatterCount = len(combinations)

	// For ExpressionTools, execute inline and collect results.
	if isExprTool {
		files := l.serverFilePolicy(ctx, sub)
		lister := serverListing(files) // one listing budget for the whole step
		var results []map[string]any
		for i, combo := range combinations {
			if step.When != "" {
				shouldRun, err := l.evaluateWhenForScatterIterationFromSteps(step, combo, mergedInputs, stepOutputs, sc.marked)
				if err != nil {
					// CWL spec: non-boolean 'when' expressions must fail the step.
					now := time.Now().UTC()
					si.State = model.StepStateFailed
					si.Error = fmt.Sprintf("scatter iteration %d when evaluation: %v", i, err)
					si.CompletedAt = &now
					l.logger.Error("scatter when eval failed", "si_id", si.ID, "iter", i, "error", err)
					return l.updateStepInstance(ctx, si)
				} else if !shouldRun {
					nullOutputs := make(map[string]any)
					for _, outID := range step.Out {
						nullOutputs[outID] = nil
					}
					results = append(results, nullOutputs)
					continue
				}
			}
			iterTask := *tmpTask
			iterTask.Job = combo
			outputs, err := l.executeExpressionTool(&iterTask, files, lister, sc.marked)
			if err == nil {
				// Materialize file/directory literals in scatter iteration outputs.
				outputs, err = l.materializeExpressionOutputs(ctx, sub, outputs, fmt.Sprintf("exprtool-%s-%d-", si.ID, i), files)
			}
			if err != nil {
				now := time.Now().UTC()
				si.State = model.StepStateFailed
				si.Error = fmt.Sprintf("scatter iteration %d expression tool: %v", i, err)
				si.CompletedAt = &now
				return l.updateStepInstance(ctx, si)
			}
			results = append(results, outputs)
		}
		si.Outputs = withoutMarks(l.mergeScatterOutputs(results, step, method, scatterArrays))
		now := time.Now().UTC()
		si.State = model.StepStateCompleted
		si.CompletedAt = &now
		l.logger.Info("scatter expression tool completed", "si_id", si.ID, "iterations", len(combinations))
		return l.updateStepInstance(ctx, si)
	}

	// For CommandLineTools, create and submit individual Tasks.
	allCompleted := true
	var results []map[string]any

	for i, combo := range combinations {
		// Evaluate 'when' per iteration.
		if step.When != "" {
			shouldRun, err := l.evaluateWhenForScatterIterationFromSteps(step, combo, mergedInputs, stepOutputs, sc.marked)
			if err != nil {
				// CWL spec: non-boolean 'when' expressions must fail.
				now := time.Now().UTC()
				si.State = model.StepStateFailed
				si.Error = fmt.Sprintf("scatter iteration %d when evaluation: %v", i, err)
				si.CompletedAt = &now
				l.logger.Error("scatter when eval failed", "si_id", si.ID, "iter", i, "error", err)
				return l.updateStepInstance(ctx, si)
			} else if !shouldRun {
				nullOutputs := make(map[string]any)
				for _, outID := range step.Out {
					nullOutputs[outID] = nil
				}
				// Create a terminal task so advanceSteps can find skipped iterations.
				task := l.createTaskFromStep(si, tmpTask, step, sub, execType, i)
				task.Outputs = nullOutputs
				task.State = model.TaskStateSuccess
				now := time.Now().UTC()
				task.CompletedAt = &now
				task.Job = combo
				task.Inputs = combo
				sc.leaveToWorker(task, false)
				if err := l.store.CreateTask(ctx, task); err != nil {
					now := time.Now().UTC()
					si.State = model.StepStateFailed
					si.Error = fmt.Sprintf("scatter iteration %d: create task: %v", i, err)
					si.CompletedAt = &now
					return l.updateStepInstance(ctx, si)
				}
				results = append(results, nullOutputs)
				continue
			}
		}

		task := l.createTaskFromStep(si, tmpTask, step, sub, execType, i)
		task.Job = combo
		task.Inputs = combo
		sc.leaveToWorker(task, true)
		hinter.applyRequest(task, reqs[i])

		if err := l.attachCredentials(ctx, task, step, wf, sub); err != nil {
			return l.failTaskPreDispatch(ctx, task, si, fmt.Sprintf("scatter iteration %d: %v", i, err))
		}

		if err := l.store.CreateTask(ctx, task); err != nil {
			now := time.Now().UTC()
			si.State = model.StepStateFailed
			si.Error = fmt.Sprintf("scatter iteration %d: create task: %v", i, err)
			si.CompletedAt = &now
			return l.updateStepInstance(ctx, si)
		}

		l.submitAndUpdateTask(ctx, task)

		if task.State.IsTerminal() {
			if task.State == model.TaskStateSuccess {
				results = append(results, task.Outputs)
			} else {
				// Scatter iteration failed.
				now := time.Now().UTC()
				si.State = model.StepStateFailed
				si.Error = fmt.Sprintf("scatter iteration %d task failed", i)
				si.CompletedAt = &now
				return l.updateStepInstance(ctx, si)
			}
		} else {
			allCompleted = false
		}
	}

	if allCompleted {
		si.Outputs = withoutMarks(l.mergeScatterOutputs(results, step, method, scatterArrays))
		now := time.Now().UTC()
		si.State = model.StepStateCompleted
		si.CompletedAt = &now
		l.logger.Info("scatter step completed", "si_id", si.ID, "iterations", len(combinations))
	} else {
		si.State = model.StepStateDispatched
		si.ScatterMethod = method
		if method == "nested_crossproduct" && len(step.Scatter) > 1 {
			si.ScatterDims = make([]int, len(step.Scatter))
			for i, name := range step.Scatter {
				si.ScatterDims[i] = len(scatterArrays[name])
			}
		}
	}

	return l.updateStepInstance(ctx, si)
}

// dispatchSubWorkflowStep handles a non-scatter sub-workflow step without
// blocking the tick loop: it persists a single proxy task (ExecutorType
// "subworkflow", RUNNING from birth) paired 1:1 with a child submission that
// flows through the normal tick machinery. pollInFlight advances the proxy
// from the child's state, and fan-in is the ordinary single-task path in
// advanceSteps.
func (l *Loop) dispatchSubWorkflowStep(ctx context.Context, si *model.StepInstance, tmpTask *model.Task,
	step *model.Step, wf *model.Workflow, sub *model.Submission,
	mergedInputs map[string]any, tasksByStep map[string]*model.Task,
	stepOutputs map[string]map[string]any, sc *stepContents) error {

	l.logger.Info("dispatching sub-workflow step", "si_id", si.ID, "step_id", si.StepID)

	graphDoc, err := parser.New(l.logger).ParseGraph([]byte(wf.RawCWL))
	if err != nil {
		return fmt.Errorf("parse parent CWL: %w", err)
	}

	subGraph := graphDoc.SubWorkflows[step.ToolRef]
	if subGraph == nil {
		return fmt.Errorf("sub-workflow %q not found", step.ToolRef)
	}

	task := l.createSubworkflowProxyTask(si, tmpTask, step, sub, tmpTask.Job, -1)
	// The child gets its inputs without marks and applies loadContents to
	// the listed ones itself (inheritedContentsInputs).
	sc.leaveToWorker(task, true)

	// Persist the proxy and the DISPATCHED step in ONE transaction: a crash
	// can never leave a DISPATCHED step without its task (or vice versa) —
	// either both land, or the step stays READY and is re-dispatched. [F4]
	si.State = model.StepStateDispatched
	if err := l.store.CreateTasksAndDispatchStep(ctx, []*model.Task{task}, si); err != nil {
		return fmt.Errorf("persist sub-workflow dispatch: %w", err)
	}
	l.cache.invalidateSteps(si.SubmissionID)

	childSub, err := l.createChildSubmission(ctx, task, subGraph, task.Job, sub, wf)
	if err != nil {
		// Child creation is not retryable (e.g. plaintext-token refusal):
		// surface the error on the proxy and fail the step outright. [F11]
		l.failSubworkflowProxy(ctx, task, si, fmt.Sprintf("create child submission: %v", err))
		return nil
	}

	l.reconcileDispatchWithCancel(ctx, sub.ID, si.ID, []*model.Task{task}, []*model.Submission{childSub})
	return nil
}

// dispatchScatterSubWorkflow handles scatter over a sub-workflow without
// blocking the tick loop: every scatter combination gets one persisted proxy
// task (RUNNING, Job=combo, MaxRetries=0) paired 1:1 with a child submission
// that flows through the normal tick machinery. The step fans in through the
// ordinary ScatterIndex merge in advanceSteps once pollInFlight has advanced
// every proxy from its child's state.
func (l *Loop) dispatchScatterSubWorkflow(ctx context.Context, si *model.StepInstance, tmpTask *model.Task,
	step *model.Step, wf *model.Workflow, sub *model.Submission,
	mergedInputs map[string]any, tasksByStep map[string]*model.Task,
	stepOutputs map[string]map[string]any, sc *stepContents) error {

	l.logger.Info("dispatching scatter sub-workflow", "si_id", si.ID, "step_id", si.StepID)

	graphDoc, err := parser.New(l.logger).ParseGraph([]byte(wf.RawCWL))
	if err != nil {
		return fmt.Errorf("parse parent CWL: %w", err)
	}

	subGraph := graphDoc.SubWorkflows[step.ToolRef]
	if subGraph == nil {
		return fmt.Errorf("sub-workflow %q not found", step.ToolRef)
	}

	method := step.ScatterMethod
	if method == "" {
		if len(step.Scatter) == 1 {
			method = "dotproduct"
		} else {
			method = "nested_crossproduct"
		}
	}

	scatterArrays := make(map[string][]any)
	for _, scatterInput := range step.Scatter {
		value := tmpTask.Job[scatterInput]
		arr, ok := toAnySlice(value)
		if !ok {
			now := time.Now().UTC()
			si.State = model.StepStateFailed
			si.Error = fmt.Sprintf("scatter input %q is not an array (got %T)", scatterInput, value)
			si.CompletedAt = &now
			return l.updateStepInstance(ctx, si)
		}
		scatterArrays[scatterInput] = arr
	}

	var combinations []map[string]any
	switch method {
	case "dotproduct":
		combinations = scatterDotProduct(tmpTask.Job, step.Scatter, scatterArrays)
	case "flat_crossproduct", "nested_crossproduct":
		combinations = scatterFlatCrossProduct(tmpTask.Job, step.Scatter, scatterArrays)
	}
	sc.forScatter(step)

	if hasStepValueFrom(step) {
		var expressionLib []string
		if tmpTask.RuntimeHints != nil {
			expressionLib = tmpTask.RuntimeHints.ExpressionLib
		}
		for i, combo := range combinations {
			if err := applyScatterValueFrom(step, combo, mergedInputs, expressionLib, sc.marked); err != nil {
				now := time.Now().UTC()
				si.State = model.StepStateFailed
				si.Error = fmt.Sprintf("scatter iteration %d valueFrom: %v", i, err)
				si.CompletedAt = &now
				return l.updateStepInstance(ctx, si)
			}
		}
	}

	// Empty scatter completes inline with empty merged outputs: advanceSteps
	// skips zero-task steps, so a DISPATCHED empty scatter would hang
	// forever. [M1]
	if len(combinations) == 0 {
		si.Outputs = l.mergeScatterOutputs(nil, step, method, scatterArrays)
		now := time.Now().UTC()
		si.State = model.StepStateCompleted
		si.CompletedAt = &now
		l.logger.Info("scatter sub-workflow completed (empty scatter)", "si_id", si.ID)
		return l.updateStepInstance(ctx, si)
	}

	// Build all proxy tasks up front. When-skipped combinations become
	// terminal SUCCESS tasks with null outputs — exactly like plain scatter —
	// so the ScatterIndex fan-in still sees a full index set.
	tasks := make([]*model.Task, 0, len(combinations))
	childless := make(map[string]bool) // task IDs of when-skipped combos: no child
	for i, combo := range combinations {
		if step.When != "" {
			shouldRun, err := l.evaluateWhenForScatterIterationFromSteps(step, combo, mergedInputs, stepOutputs, sc.marked)
			if err != nil {
				// CWL spec: non-boolean 'when' expressions must fail the step.
				now := time.Now().UTC()
				si.State = model.StepStateFailed
				si.Error = fmt.Sprintf("scatter iteration %d when evaluation: %v", i, err)
				si.CompletedAt = &now
				l.logger.Error("scatter when eval failed", "si_id", si.ID, "iter", i, "error", err)
				return l.updateStepInstance(ctx, si)
			} else if !shouldRun {
				nullOutputs := make(map[string]any)
				for _, outID := range step.Out {
					nullOutputs[outID] = nil
				}
				now := time.Now().UTC()
				task := l.createTaskFromStep(si, tmpTask, step, sub, model.ExecutorTypeSubworkflow, i)
				task.Outputs = nullOutputs
				task.State = model.TaskStateSuccess
				task.CompletedAt = &now
				task.Job = combo
				task.Inputs = combo
				sc.leaveToWorker(task, false)
				task.MaxRetries = 0
				tasks = append(tasks, task)
				childless[task.ID] = true
				continue
			}
		}
		proxy := l.createSubworkflowProxyTask(si, tmpTask, step, sub, combo, i)
		sc.leaveToWorker(proxy, true)
		tasks = append(tasks, proxy)
	}

	// Persist all proxies and the DISPATCHED step in ONE transaction — a
	// crash mid-dispatch leaves the step READY with zero tasks, so the next
	// tick re-dispatches cleanly with no duplicates. [F4]
	si.State = model.StepStateDispatched
	si.ScatterCount = len(combinations)
	si.ScatterMethod = method
	if method == "nested_crossproduct" && len(step.Scatter) > 1 {
		si.ScatterDims = make([]int, len(step.Scatter))
		for i, name := range step.Scatter {
			si.ScatterDims[i] = len(scatterArrays[name])
		}
	}
	if err := l.store.CreateTasksAndDispatchStep(ctx, tasks, si); err != nil {
		return fmt.Errorf("persist scatter sub-workflow dispatch: %w", err)
	}
	l.cache.invalidateSteps(si.SubmissionID)

	// Create the child submissions outside the transaction (idempotent per
	// proxy: a crash between the transaction and any child creation is
	// repaired by pollInFlight from the persisted task.Job).
	children := make([]*model.Submission, 0, len(tasks))
	for _, task := range tasks {
		if childless[task.ID] {
			continue
		}
		childSub, err := l.createChildSubmission(ctx, task, subGraph, task.Job, sub, wf)
		if err != nil {
			// Not retryable (e.g. plaintext-token refusal): fail the step
			// outright. Already-created siblings keep running until
			// pollInFlight's reconciliation cancels them against the
			// now-terminal step. [F11]
			l.failSubworkflowProxy(ctx, task, si, fmt.Sprintf("create child submission: %v", err))
			return nil
		}
		children = append(children, childSub)
	}

	l.reconcileDispatchWithCancel(ctx, sub.ID, si.ID, tasks, children)

	l.logger.Info("scatter sub-workflow dispatched",
		"si_id", si.ID, "iterations", len(combinations), "children", len(children))
	return nil
}

// createSubworkflowProxyTask builds the persisted proxy task that pairs 1:1
// with a child submission. Proxies are RUNNING from birth — never QUEUED, so
// CheckoutTask, the stuck detector, and requeue/reconcile (which all filter
// on executor_type='worker') never see them — and carry the fully-resolved
// child inputs in Job, so recovery can recreate the child without re-running
// scatter combination or valueFrom/when JavaScript. MaxRetries is pinned to
// 0: a FAILED proxy must never cycle through resubmitRetrying, which would
// erase the child's error. [F8]
func (l *Loop) createSubworkflowProxyTask(si *model.StepInstance, tmpTask *model.Task, step *model.Step,
	sub *model.Submission, job map[string]any, scatterIndex int) *model.Task {

	task := l.createTaskFromStep(si, tmpTask, step, sub, model.ExecutorTypeSubworkflow, scatterIndex)
	now := time.Now().UTC()
	task.State = model.TaskStateRunning
	task.StartedAt = &now
	// Proxies are "dispatched" the instant they're created — there is no
	// separate submit step (the child submission itself is the dispatch).
	createdAt := task.CreatedAt
	task.DispatchedAt = &createdAt
	task.Job = job
	task.Inputs = job
	task.MaxRetries = 0
	// No addUserToken: the proxy never executes, so a token at rest on a
	// long-lived RUNNING row is pure exposure, and propagating the parent's
	// OutputDestination here would contradict the child-level drop. [F6]
	// No addSecrets either, for the same reason: the proxy never executes,
	// so it carries none of the submission's secrets at rest. The paired
	// child submission inherits Secrets/SecretNames/SecretsRetention
	// directly (see createChildSubmission) and re-derives its own tasks'
	// secret subsets when it dispatches its own steps.
	return task
}

// failSubworkflowProxy records a non-retryable sub-workflow dispatch failure:
// the proxy task goes FAILED with the reason in Stderr, the step instance's
// Error is set to the same reason (so buildSubmissionError surfaces it even
// when no failed task is found under the step), and the step instance is
// failed. [F11]
func (l *Loop) failSubworkflowProxy(ctx context.Context, task *model.Task, si *model.StepInstance, reason string) {
	now := time.Now().UTC()
	task.State = model.TaskStateFailed
	task.Stderr = reason
	task.CompletedAt = &now
	// Defense in depth: proxy tasks never carry RuntimeHints.Secrets (see
	// reconcileDispatchWithCancel's identical note) — scrub unconditionally.
	scrubTaskToken(task)
	if applied, err := l.store.TerminalizeTask(ctx, task); err != nil {
		l.logger.Error("fail subworkflow proxy", "task_id", task.ID, "error", err)
	} else if applied {
		l.metrics.ObserveTaskTerminal(task, l.workflowNameForTask(ctx, task), "subworkflow")
	}
	si.State = model.StepStateFailed
	si.Error = reason
	si.CompletedAt = &now
	if err := l.updateStepInstance(ctx, si); err != nil {
		l.logger.Error("fail subworkflow step", "si_id", si.ID, "error", err)
	}
	l.logger.Error("sub-workflow dispatch failed", "si_id", si.ID, "task_id", task.ID, "reason", reason)
}

// reconcileDispatchWithCancel closes the cancel-during-dispatch race: the
// cancel handler's CancelNonTerminalSteps/Tasks fan-out may have run between
// this step's READY read and the dispatch transaction, in which case the
// transaction's DISPATCHED write clobbered the handler's SKIPPED and the
// proxies/children were created after the handler's snapshot. Re-read the
// parent; if it went terminal, cancel the created children, SKIP the proxy
// tasks, and conditionally re-SKIP the step. pollInFlight's reconciliation is
// the per-tick backstop for anything this misses. [F2,M2]
func (l *Loop) reconcileDispatchWithCancel(ctx context.Context, subID, siID string,
	tasks []*model.Task, children []*model.Submission) {

	// Fresh read (not tickCache): the whole point is to observe a cancel that
	// landed after this tick's snapshot.
	fresh, err := l.store.GetSubmission(ctx, subID)
	if err != nil || fresh == nil {
		l.logger.Error("re-read submission after dispatch", "submission_id", subID, "error", err)
		return
	}
	if !fresh.State.IsTerminal() {
		return
	}
	l.logger.Info("submission went terminal during sub-workflow dispatch; undoing fan-out",
		"submission_id", subID, "si_id", siID, "state", fresh.State)
	for _, child := range children {
		l.cancelChildSubmission(ctx, child)
	}
	now := time.Now().UTC()
	for _, task := range tasks {
		task.State = model.TaskStateSkipped
		task.CompletedAt = &now
		// Defense in depth: these are sub-workflow proxy tasks, which never
		// carry RuntimeHints.Secrets in the first place (createSubworkflowProxyTask
		// never calls addSecrets), so this is a no-op today — but every
		// path that terminalizes a task row scrubs unconditionally so a
		// future caller of reconcileDispatchWithCancel with a non-proxy task
		// can't reintroduce H2.
		scrubTaskToken(task)
		// CAS: when-skipped synthetic SUCCESS tasks are already terminal and
		// stay as they are. Proxies are excluded from CancelNonTerminalTasks,
		// so this is the one per-row SKIP count, gated on the write applying.
		if applied, err := l.store.TerminalizeTask(ctx, task); err != nil {
			l.logger.Error("skip proxy task after cancel", "task_id", task.ID, "error", err)
		} else if applied {
			l.metrics.AddTasksSkipped(1)
		}
	}
	l.skipStepInstanceIfActive(ctx, siID)
}

// cancelChildSubmission cancels an active child submission and skips its
// steps and tasks, mirroring the server's cancel handler. The CAS finalize
// leaves a concurrently-terminalized child alone; the step/task writes only
// touch non-terminal rows either way, so a worker can never check out
// orphaned child work.
//
// Nested sub-workflows cascade one level per tick with no explicit recursion:
// CancelNonTerminalTasks excludes the child's own subworkflow proxies, so they
// stay RUNNING here — next tick pollSubworkflowTask observes their (now
// CANCELLED) submission, cancels the grandchildren, and SKIPs those proxies.
func (l *Loop) cancelChildSubmission(ctx context.Context, child *model.Submission) {
	now := time.Now().UTC()
	child.State = model.SubmissionStateCancelled
	child.CompletedAt = &now
	if _, err := l.finalizeSubmissionCAS(ctx, child); err != nil {
		l.logger.Error("cancel child submission", "child_id", child.ID, "error", err)
		return
	}
	if _, err := l.store.CancelNonTerminalSteps(ctx, child.ID, now); err != nil {
		l.logger.Error("cancel child steps", "child_id", child.ID, "error", err)
	}
	tasksCancelled, err := l.store.CancelNonTerminalTasks(ctx, child.ID, now)
	if err != nil {
		l.logger.Error("cancel child tasks", "child_id", child.ID, "error", err)
	}
	// H2/H3: CancelNonTerminalTasks is a bulk state/completed_at UPDATE — it
	// does not touch runtime_hints, so a cancelled child's tasks would keep
	// any addSecrets-attached secret values at rest. This is the scheduler's
	// own sub-workflow cancel cascade, which bypasses the server's cancel
	// handler (internal/cancelseq) where the scrub is already wired.
	if _, err := l.store.ScrubTaskSecretsForSubmission(ctx, child.ID); err != nil {
		l.logger.Warn("scrub secrets after cancel", "submission_id", child.ID, "error", err)
	}
	l.metrics.AddTasksSkipped(tasksCancelled)
	l.logger.Info("child submission cancelled", "child_id", child.ID)
}

// skipStepInstanceIfActive re-reads a step instance and marks it SKIPPED
// unless a concurrent writer already made it terminal. This is the
// "conditionally re-SKIP" half of the cancel-during-dispatch defense: the
// dispatch transaction may have clobbered the cancel handler's SKIPPED with
// DISPATCHED, and the cancel handler may crash between its submission and
// step writes. [F2,M2]
func (l *Loop) skipStepInstanceIfActive(ctx context.Context, siID string) {
	si, err := l.store.GetStepInstance(ctx, siID)
	if err != nil || si == nil {
		l.logger.Error("re-read step instance for skip", "si_id", siID, "error", err)
		return
	}
	if si.State.IsTerminal() {
		return
	}
	now := time.Now().UTC()
	si.State = model.StepStateSkipped
	si.CompletedAt = &now
	if err := l.updateStepInstance(ctx, si); err != nil {
		l.logger.Error("skip step instance", "si_id", siID, "error", err)
		return
	}
	l.logger.Info("step instance skipped (cancel reconciliation)", "si_id", siID)
}

// createTaskFromStep creates a new Task linked to a StepInstance.
func (l *Loop) createTaskFromStep(si *model.StepInstance, tmpTask *model.Task, step *model.Step,
	sub *model.Submission, execType model.ExecutorType, scatterIndex int) *model.Task {

	now := time.Now().UTC()
	task := &model.Task{
		ID:             "task_" + uuid.New().String(),
		SubmissionID:   si.SubmissionID,
		StepID:         si.StepID,
		StepInstanceID: si.ID,
		State:          model.TaskStateQueued,
		ExecutorType:   execType,
		ScatterIndex:   scatterIndex,
		Tool:           tmpTask.Tool,
		Job:            tmpTask.Job,
		Inputs:         map[string]any{},
		Outputs:        map[string]any{},
		MaxRetries:     l.config.MaxRetries,
		CreatedAt:      now,
	}
	// Private copy: the group/GPU/dataset propagation below must not leak
	// into the template's hints, which the preflight and the other scatter
	// iterations read. nil stays nil.
	if tmpTask.RuntimeHints != nil {
		task.RuntimeHints = cloneRuntimeHints(tmpTask.RuntimeHints)
	}

	if step.Hints != nil {
		if step.Hints.BVBRCAppID != "" {
			task.BVBRCAppID = step.Hints.BVBRCAppID
		}
		// Propagate the GPU requirement and count from step hints;
		// RequiresGPU stays true whenever GPUs > 0 (older workers read only
		// the boolean).
		if step.Hints.RequiresGPU || step.Hints.GPUs > 0 {
			if task.RuntimeHints == nil {
				task.RuntimeHints = &model.RuntimeHints{}
			}
			task.RuntimeHints.RequiresGPU = true
			if step.Hints.GPUs > 0 {
				task.RuntimeHints.GPUs = step.Hints.GPUs
			}
		}
		// The token request is NOT propagated from step hints: only
		// attachCredentials (credentials.go) may set InjectBVBRCToken, and only
		// for a blessed tool that itself requests it.
		// Propagate dataset requirements from step hints to task runtime hints.
		if len(step.Hints.RequiredDatasets) > 0 {
			if task.RuntimeHints == nil {
				task.RuntimeHints = &model.RuntimeHints{}
			}
			// The tool's fetch datasets (never in step hints) do not count:
			// the step's datasets come first, as when the tool has none.
			if fetch := task.RuntimeHints.FetchDatasets(); len(task.RuntimeHints.RequiredDatasets) == len(fetch) {
				task.RuntimeHints.RequiredDatasets = append(slices.Clone(step.Hints.RequiredDatasets), fetch...)
			}
		}
		// Required worker labels (gowe:Execution.labels, canonical): the
		// step's merged hints decide, never the template's.
		if step.Hints.Labels != "" {
			if task.RuntimeHints == nil {
				task.RuntimeHints = &model.RuntimeHints{}
			}
			task.RuntimeHints.Labels = step.Hints.Labels
		}
		// gowe:Service (experimental): a private copy, so the task never
		// shares the workflow's spec.
		if step.Hints.Service != nil {
			if task.RuntimeHints == nil {
				task.RuntimeHints = &model.RuntimeHints{}
			}
			svc := *step.Hints.Service
			task.RuntimeHints.Service = &svc
			// Only a service carries a GPU memory declaration.
			if step.Hints.GPUMemoryMB > 0 {
				task.RuntimeHints.GPUMemoryMB = step.Hints.GPUMemoryMB
				// Only spread is stored; pack (the default) leaves it empty.
				if step.Hints.GPUPlacement == model.GPUPlacementSpread {
					task.RuntimeHints.GPUPlacement = model.GPUPlacementSpread
				}
			}
		}
	}
	// Never a service inside a sub-workflow (a child submission): the
	// registration rule only sees top-level steps. createChildSubmission
	// refuses such a child; this covers anything that got past it (e.g. a
	// child created before that check).
	if sub.ParentTaskID != "" && task.RuntimeHints != nil && task.RuntimeHints.Service != nil {
		l.logger.Warn("gowe:Service dropped: a service cannot run inside a sub-workflow",
			"submission_id", sub.ID, "parent_task_id", sub.ParentTaskID, "step_id", si.StepID)
		task.RuntimeHints.Service = nil
		task.RuntimeHints.GPUMemoryMB = 0
		task.RuntimeHints.GPUPlacement = ""
	}
	// Only a service task carries a GPU memory declaration, whatever the
	// template held.
	if task.RuntimeHints != nil && task.RuntimeHints.Service == nil {
		task.RuntimeHints.GPUMemoryMB = 0
		task.RuntimeHints.GPUPlacement = ""
	}

	// Worker group: tool hints, then step hints, then the submission label
	// (same resolution the dispatch preflight uses, see resolveWorkerGroup).
	if wg := resolveWorkerGroup(task.RuntimeHints, step, sub); wg != "" {
		if task.RuntimeHints == nil {
			task.RuntimeHints = &model.RuntimeHints{}
		}
		task.RuntimeHints.WorkerGroup = wg
	}

	if sub.Labels != nil {
		// Debug submissions: workers keep all task working data for inspection.
		if sub.Labels["debug"] == "true" {
			if task.RuntimeHints == nil {
				task.RuntimeHints = &model.RuntimeHints{}
			}
			task.RuntimeHints.Debug = true
		}
	}

	// A service task is never retried by the scheduler.
	if task.RuntimeHints != nil && task.RuntimeHints.Service != nil {
		task.MaxRetries = 0
	}

	return task
}

// determineExecutorType determines the executor type for a step.
//
// Priority order:
//  1. ForceExecutor (server flag) — overrides everything, ignores all hints
//  2. CWL hint (gowe:Execution.executor) — explicit per-step routing
//  3. Auto-promote: DockerRequirement + online workers → worker executor
//  4. DefaultExecutor (server flag) — fallback when no hint is set
//  5. local
func (l *Loop) determineExecutorType(step *model.Step, sub *model.Submission) model.ExecutorType {
	// Force executor overrides everything.
	if l.config.ForceExecutor != "" {
		return model.ExecutorType(l.config.ForceExecutor)
	}
	// Explicit step hint from CWL (gowe:Execution.executor) — but not "container",
	// which describes HOW to run (use container runtime), not WHERE to run.
	if step.Hints != nil && step.Hints.ExecutorType != "" && step.Hints.ExecutorType != model.ExecutorTypeContainer {
		return step.Hints.ExecutorType
	}
	// Auto-promote container tasks to worker when workers are available.
	// (A service step does not depend on this: dispatchStep makes its
	// executor worker.)
	if l.promotable(step) {
		if l.workerCapabilities().OnlineCount > 0 {
			return model.ExecutorTypeWorker
		}
	}
	// Server-wide default executor as fallback.
	if l.config.DefaultExecutor != "" {
		return model.ExecutorType(l.config.DefaultExecutor)
	}
	return model.ExecutorTypeLocal
}

// promotable reports whether step goes to the worker executor when a worker is
// online (OnlineCount > 0), whatever the default executor: it names a
// container image, and neither the server nor the step forces an executor.
func (l *Loop) promotable(step *model.Step) bool {
	return l.config.ForceExecutor == "" && step.Hints != nil && step.Hints.DockerImage != "" &&
		(step.Hints.ExecutorType == "" || step.Hints.ExecutorType == model.ExecutorTypeContainer)
}

// pause returns the queue pause switches, read once per tick. When they
// cannot be read, everything counts as paused for this tick, so that no step
// or task is failed for missing workers during a pause.
func (l *Loop) pause() queuepause.State {
	if l.cachedPause == nil {
		st, err := queuepause.Load(context.Background(), l.store)
		if err != nil {
			l.logger.Warn("queue pause unknown: treated as paused for this tick", "error", err)
			st = queuepause.State{Server: true}
		}
		l.cachedPause = &st
	}
	return *l.cachedPause
}

// workerCapabilities returns a cached snapshot of online worker capabilities.
// Built once per tick from ListWorkers().
func (l *Loop) workerCapabilities() *WorkerCapabilities {
	if l.cachedWorkerCaps != nil {
		return l.cachedWorkerCaps
	}
	caps := &WorkerCapabilities{
		Groups:          make(map[string]int),
		Datasets:        make(map[string]int),
		MaxCoresByGroup: make(map[string]int),
		MaxMemMBByGroup: make(map[string]int64),
		UncappedByGroup: make(map[string]int),
	}
	workers, err := l.store.ListWorkers(context.Background())
	if err != nil {
		l.cachedWorkerCaps = caps
		return caps
	}
	for _, w := range workers {
		if !w.IsBatchCapacity() {
			// An exclusive worker takes labelled tasks only: kept apart for
			// canMatchTask's labelled tasks.
			if w.State == model.WorkerStateOnline && !w.ServiceMode {
				caps.ExclusiveWorkers = append(caps.ExclusiveWorkers, w)
			}
			continue
		}
		caps.OnlineCount++
		caps.Workers = append(caps.Workers, w)
		if model.HasContainerRuntime(w.Runtime) {
			caps.HasContainer = true
		}
		group := w.Group
		if group == "" {
			group = "default"
		}
		caps.Groups[group]++
		// Effective capacity: max_cpus / max_mem_mb bounded by the host's
		// capacity, as CheckoutTask's host gate applies it.
		maxCPUs, maxMemMB := w.EffectiveMaxCPUs(), w.EffectiveMaxMemMB()
		if maxCPUs != nil {
			if *maxCPUs > caps.MaxCoresByGroup[group] {
				caps.MaxCoresByGroup[group] = *maxCPUs
			}
		}
		if maxMemMB != nil {
			if *maxMemMB > caps.MaxMemMBByGroup[group] {
				caps.MaxMemMBByGroup[group] = *maxMemMB
			}
		}
		if maxCPUs == nil || maxMemMB == nil {
			caps.UncappedByGroup[group]++
		}
		for dsID := range w.Datasets {
			caps.Datasets[dsID]++
		}
	}
	l.cachedWorkerCaps = caps
	return caps
}

// canMatchTask checks if any single online worker can satisfy ALL of a task's
// scheduling constraints simultaneously. Returns (true, "") if at least one
// worker matches, or (false, reason) with a human-readable explanation.
//
// Only GoWe-specific hard constraints are checked:
//   - Worker group (gowe:Execution.worker_group)
//   - Prestage datasets (gowe:ResourceData with mode=prestage)
//   - Capacity: RuntimeHints.Cores / RamMB against each worker's self-reported
//     max CPUs / memory bounded by its host's capacity (EffectiveMaxCPUs /
//     EffectiveMaxMemMB; a worker that reports neither fits, #324)
//   - Host tools: hostTool (a task that runs without a container,
//     needsHostTools) needs a worker that did not register host_tools false
//     (CheckoutTask's rule; an older worker that reported nothing counts)
//   - Shock image: a task with RuntimeHints.Image needs a worker that can
//     fetch from the image's host (model.Worker.CanFetchImageFrom,
//     CheckoutTask's rule)
//   - Fetch datasets: a task with RuntimeHints.NeedsSquashFS or a fetch
//     dataset needs a worker that can fetch squashfs from its host
//     (RuntimeHints.SquashFSHost, model.Worker.CanFetchArtifact,
//     CheckoutTask's rule)
//   - Labels: a worker takes a task only when it accepts the task's
//     required labels (model.LabelsAccepted, CheckoutTask's rule); the
//     exclusive workers (caps.ExclusiveWorkers) are considered only for a
//     task that requires labels
//
// DockerRequirement (DockerImage) is NOT checked here because CWL treats it as
// a hint — workers without container runtimes can still execute tools bare.
// Container runtime matching is handled by CheckoutTask at checkout time.
func canMatchTask(caps *WorkerCapabilities, hints *model.RuntimeHints, hostTool bool) (bool, string) {
	ok, _, reason := matchWorkers(caps, hints, hostTool, false)
	return ok, reason
}

// matchWorkers is canMatchTask's rule: it reports whether the task can be
// matched, the online workers that could run it (only the first one found
// unless all is set; the fast path gives caps.Workers, which may be empty
// when OnlineCount disagrees with it) and, when it cannot, the reason.
func matchWorkers(caps *WorkerCapabilities, hints *model.RuntimeHints, hostTool, all bool) (bool, []*model.Worker, string) {
	wantLabels := ""
	if hints != nil {
		wantLabels = hints.Labels
	}
	if caps.OnlineCount == 0 && (wantLabels == "" || len(caps.ExclusiveWorkers) == 0) {
		return false, nil, "no online workers"
	}

	wantGroup := ""
	if hints != nil && hints.WorkerGroup != "" {
		wantGroup = hints.WorkerGroup
	}
	var prestageIDs []string
	if hints != nil {
		for _, ds := range hints.RequiredDatasets {
			if ds.Mode == "prestage" {
				prestageIDs = append(prestageIDs, ds.ID)
			}
		}
	}

	wantGPUs := hints.GPUCount() // nil-safe
	wantGPU := wantGPUs > 0
	wantCores, wantRam := 0, int64(0)
	if hints != nil {
		wantCores, wantRam = hints.Cores, hints.RamMB
	}

	wantImageHost := ""
	if hints != nil && hints.Image != nil {
		wantImageHost = hints.Image.Host
	}
	wantImage := hints != nil && hints.Image != nil
	wantFetchHost, wantFetch := hints.SquashFSHost()

	// Fast path: no constraints beyond "any worker" (caps.Workers holds no
	// exclusive worker, and every other worker takes a task without labels).
	if wantLabels == "" && wantGroup == "" && len(prestageIDs) == 0 && !wantGPU && wantCores == 0 && wantRam == 0 && !hostTool && !wantImage && !wantFetch {
		return true, caps.Workers, ""
	}

	var matched []*model.Worker
	candidates := caps.Workers
	if wantLabels != "" {
		candidates = append(slices.Clone(caps.Workers), caps.ExclusiveWorkers...)
	}
	for _, w := range candidates {
		// Check the labels: only a worker that accepts the task's labels.
		if !model.LabelsAccepted(wantLabels, w.RouteLabels, w.ExclusiveLabels) {
			continue
		}
		// Check the Shock image: only a worker that can fetch from its host.
		if wantImage && !w.CanFetchImageFrom(wantImageHost) {
			continue
		}
		// Check the fetch datasets: only a worker that can fetch squashfs
		// from their host.
		if wantFetch && !w.CanFetchArtifact(model.ArtifactFormatSquashFS, wantFetchHost) {
			continue
		}
		// Check host tools: a worker that declared it runs no tool on its
		// host takes only tasks that run in a container.
		if hostTool && !runsHostTools(w) {
			continue
		}
		// Check GPU requirement: a GPU worker, whose GPU capacity fits the
		// count (unknown capacity: at most one GPU, as CheckoutTask).
		if wantGPU && !w.GPUEnabled {
			continue
		}
		if wantGPU && gpuLimit(w) < wantGPUs {
			continue
		}
		// Check worker group.
		if wantGroup != "" {
			wGroup := w.Group
			if wGroup == "" {
				wGroup = "default"
			}
			if wGroup != wantGroup {
				continue
			}
		}
		// Check effective capacity (max bounded by the host's capacity, as
		// CheckoutTask applies it); an unreported (nil) dimension fits.
		if c := w.EffectiveMaxCPUs(); wantCores > 0 && c != nil && *c < wantCores {
			continue
		}
		if m := w.EffectiveMaxMemMB(); wantRam > 0 && m != nil && *m < wantRam {
			continue
		}
		// Check prestage datasets — worker must have ALL of them.
		if len(prestageIDs) > 0 {
			allPresent := true
			for _, dsID := range prestageIDs {
				if _, ok := w.Datasets[dsID]; !ok {
					allPresent = false
					break
				}
			}
			if !allPresent {
				continue
			}
		}
		matched = append(matched, w)
		if !all {
			break
		}
	}
	if len(matched) > 0 {
		return true, matched, ""
	}

	// Build descriptive reason.
	var reasons []string
	inGroup := func(w *model.Worker) bool {
		wGroup := w.Group
		if wGroup == "" {
			wGroup = "default"
		}
		return wantGroup == "" || wGroup == wantGroup
	}
	if wantGroup != "" {
		exclusiveInGroup := false
		if wantLabels != "" {
			exclusiveInGroup = slices.ContainsFunc(caps.ExclusiveWorkers, inGroup)
		}
		if caps.Groups[wantGroup] == 0 && !exclusiveInGroup {
			reasons = append(reasons, fmt.Sprintf("no workers in group %q", wantGroup))
		}
	}
	if wantLabels != "" && !slices.ContainsFunc(candidates, func(w *model.Worker) bool {
		return inGroup(w) && model.LabelsAccepted(wantLabels, w.RouteLabels, w.ExclusiveLabels)
	}) {
		labelText := strings.ReplaceAll(wantLabels, ",", ", ")
		// Some worker carries every label but is exclusive to others.
		hasAll := slices.ContainsFunc(candidates, func(w *model.Worker) bool {
			return inGroup(w) && len(model.MissingLabels(strings.Join(w.RouteLabels, ","), model.LabelSet(wantLabels))) == 0
		})
		switch {
		case hasAll && wantGroup != "":
			reasons = append(reasons, fmt.Sprintf("the online workers of group %q with label(s) %s are exclusive to other labels", wantGroup, labelText))
		case hasAll:
			reasons = append(reasons, fmt.Sprintf("the online workers with label(s) %s are exclusive to other labels", labelText))
		case wantGroup != "":
			reasons = append(reasons, fmt.Sprintf("no online worker in group %q has label(s) %s", wantGroup, labelText))
		default:
			reasons = append(reasons, fmt.Sprintf("no online worker has label(s) %s", labelText))
		}
	}
	for _, dsID := range prestageIDs {
		if caps.Datasets[dsID] == 0 {
			reasons = append(reasons, fmt.Sprintf("no workers with prestage dataset %q", dsID))
		}
	}
	capGroup := wantGroup
	if capGroup == "" {
		capGroup = "default"
	}
	if caps.Groups[capGroup] > 0 {
		if wantCores > 0 && caps.UncappedByGroup[capGroup] == 0 && caps.MaxCoresByGroup[capGroup] < wantCores {
			reasons = append(reasons, fmt.Sprintf("no online worker in group %q has >= %d cores (largest %d)",
				capGroup, wantCores, caps.MaxCoresByGroup[capGroup]))
		}
		if wantRam > 0 && caps.UncappedByGroup[capGroup] == 0 && caps.MaxMemMBByGroup[capGroup] < wantRam {
			reasons = append(reasons, fmt.Sprintf("no online worker in group %q has >= %d MiB (largest %d MiB)",
				capGroup, wantRam, caps.MaxMemMBByGroup[capGroup]))
		}
	}
	// The per-worker reasons below look at the workers that may take the
	// task: for a labelled task those that accept its labels (exclusive
	// ones included); none of them leaves the label reason alone.
	pool := caps.Workers
	if wantLabels != "" {
		pool = nil
		for _, w := range candidates {
			if model.LabelsAccepted(wantLabels, w.RouteLabels, w.ExclusiveLabels) {
				pool = append(pool, w)
			}
		}
	}
	poolReasons := wantLabels == "" || len(pool) > 0
	if wantGPU && poolReasons {
		hasGPU, largest := false, 0
		for _, w := range pool {
			if w.GPUEnabled {
				hasGPU = true
				if n := gpuLimit(w); n > largest {
					largest = n
				}
			}
		}
		if !hasGPU {
			reasons = append(reasons, "no GPU-enabled workers")
		} else if largest < wantGPUs {
			reasons = append(reasons, fmt.Sprintf("no online GPU worker can give a task %d GPUs (largest %d; a GPU worker without a GPU inventory counts as 1)",
				wantGPUs, largest))
		}
	}
	if hostTool && poolReasons {
		hasHostTools := false
		for _, w := range pool {
			wGroup := w.Group
			if wGroup == "" {
				wGroup = "default"
			}
			if runsHostTools(w) && (wantGroup == "" || wGroup == wantGroup) {
				hasHostTools = true
				break
			}
		}
		if !hasHostTools {
			where := "online"
			if wantGroup != "" {
				where = fmt.Sprintf("online in group %q", wantGroup)
			}
			reasons = append(reasons, fmt.Sprintf("no worker %s runs tools without a container: the tool declares no DockerRequirement, "+
				"so it needs a worker started with --allow-host-tools", where))
		}
	}
	if wantImage && poolReasons {
		canFetch := false
		for _, w := range pool {
			wGroup := w.Group
			if wGroup == "" {
				wGroup = "default"
			}
			if w.CanFetchImageFrom(wantImageHost) && (wantGroup == "" || wGroup == wantGroup) {
				canFetch = true
				break
			}
		}
		if !canFetch {
			where := "online"
			if wantGroup != "" {
				where = fmt.Sprintf("online in group %q", wantGroup)
			}
			reasons = append(reasons, fmt.Sprintf("no worker %s can fetch a container image from Shock host %q", where, wantImageHost))
		}
	}
	if wantFetch && poolReasons {
		canFetch := false
		for _, w := range pool {
			wGroup := w.Group
			if wGroup == "" {
				wGroup = "default"
			}
			if w.CanFetchArtifact(model.ArtifactFormatSquashFS, wantFetchHost) && (wantGroup == "" || wGroup == wantGroup) {
				canFetch = true
				break
			}
		}
		if !canFetch {
			where := "online"
			if wantGroup != "" {
				where = fmt.Sprintf("online in group %q", wantGroup)
			}
			reasons = append(reasons, fmt.Sprintf("no worker %s can fetch squashfs data from Shock host %q", where, wantFetchHost))
		}
	}
	if len(reasons) == 0 {
		reasons = append(reasons, "no single worker satisfies all constraints simultaneously")
	}
	return false, nil, strings.Join(reasons, "; ")
}

// runsHostTools reports whether w takes tasks that run without a container:
// it did not register host_tools false (an older worker that reported
// nothing counts), as CheckoutTask applies it.
func runsHostTools(w *model.Worker) bool {
	return w.HostTools == nil || *w.HostTools
}

// needsHostTools reports whether task, a worker task, runs without a
// container (model.Task.RunsInContainer is false) and so needs a worker that
// runs tools on its host. A sub-workflow proxy and an ExpressionTool run
// on no worker and never need one.
func needsHostTools(task *model.Task) bool {
	return !isSubWorkflow(task.Tool) && !isExpressionTool(task.Tool) && !task.RunsInContainer()
}

// gpuLimit is the most GPUs one task can get on w, as CheckoutTask applies
// it: 0 for a CPU-only worker, its GPU capacity when known, else 1.
func gpuLimit(w *model.Worker) int {
	if !w.GPUEnabled {
		return 0
	}
	if c := w.GPUCapacity(); c != nil {
		return *c
	}
	return 1
}

// hasOnlineWorkers checks if any workers are currently online.
func (l *Loop) hasOnlineWorkers() bool {
	return l.workerCapabilities().OnlineCount > 0
}

// scrubTaskToken removes the user authentication token and any delivered
// submission secrets from a task's runtime hints so that credentials are not
// persisted in the database after the task reaches a terminal state. Both
// are only needed while the task is in flight; once complete, keeping them
// at rest is unnecessary exposure. RuntimeHints.SecretInputs/SecretEnvNames
// (naming which inputs/env vars were secret, not their values) are
// deliberately kept — see model.RuntimeHints.ScrubSecrets, the single
// implementation every terminal-marking call site in this file delegates to.
func scrubTaskToken(task *model.Task) {
	task.RuntimeHints.ScrubSecrets()
}

// submitAndUpdateTask submits a task to its executor and updates its state.
// The final persist is a guarded write: a concurrent HTTP cancel may have
// already terminalized (SKIPPED) the task, and the submit outcome must not
// resurrect it under a cancelled submission.
//
// task.State on entry must be the state the row was last written in by the
// caller (QUEUED at dispatch, written by CreateTask; SCHEDULED at retry,
// written by ArchiveAndResetTask): persistSubmitOutcome compare-and-sets a
// worker task's non-terminal outcome from it.
func (l *Loop) submitAndUpdateTask(ctx context.Context, task *model.Task) {
	rowState := task.State
	exec, err := l.registry.Get(task.ExecutorType)
	if err != nil {
		// No executor lookup succeeded, so the task was never actually
		// dispatched — DispatchedAt deliberately stays nil here (unlike the
		// success path below, which always stamps it).
		now := time.Now().UTC()
		task.State = model.TaskStateFailed
		task.Stderr = err.Error()
		task.CompletedAt = &now
		// H2: this terminal write does not go through the success branch
		// below, which is where scrubTaskToken used to live exclusively —
		// scrub explicitly so a task that had addSecrets-attached
		// RuntimeHints.Secrets (dispatch always runs addSecrets before
		// submitAndUpdateTask) doesn't keep them at rest just because its
		// executor type failed to resolve.
		scrubTaskToken(task)
		l.persistSubmitOutcome(ctx, task, rowState)
		return
	}

	// DispatchedAt is stamped for every executor on every dispatch attempt
	// (including retries — resubmitRetrying calls back into this function).
	// StartedAt is kept in step with it only for synchronous executors
	// (local/container/apptainer), whose Submit() call IS the execution
	// start. worker and bvbrc tasks run asynchronously: worker's StartedAt is
	// written solely by CheckoutTask (real pickup time), and bvbrc's solely
	// by MarkTaskRunning on first observed platform RUNNING (PR0) — stamping
	// it here would just be the stale "dispatch time" value the PR1 trust
	// rules warn QUEUED consumers never to trust (F-J class).
	now := time.Now().UTC()
	task.DispatchedAt = &now
	if isSyncExecutor(task.ExecutorType) {
		task.StartedAt = &now
	}
	externalID, submitErr := exec.Submit(ctx, task)
	task.ExternalID = externalID

	if submitErr != nil {
		task.State = model.TaskStateFailed
		task.Stderr = submitErr.Error()
		completedAt := time.Now().UTC()
		task.CompletedAt = &completedAt

		errMsg := submitErr.Error()
		if strings.Contains(errMsg, "signal: killed") ||
			strings.Contains(errMsg, "context deadline exceeded") ||
			strings.Contains(errMsg, "context canceled") {
			task.MaxRetries = task.RetryCount
		}
		// #273: a synchronous executor (local/docker/apptainer) failed
		// because a supplied input value did not match its declared CWL
		// type (enforce mode) — retrying would fail identically every time,
		// so make this FAILED terminal rather than consume the task's
		// retry budget.
		if validate.IsPermanent(submitErr) {
			task.MaxRetries = task.RetryCount
		}
		// The BV-BRC executor refused a task without the submitter's token
		// (attachCredentials normally fails it before this point): every
		// retry would be refused the same way.
		if errors.Is(submitErr, executor.ErrNoBVBRCToken) {
			task.MaxRetries = task.RetryCount
		}
		// H2: this is a THIRD terminal-marking branch (beyond the
		// newState.IsTerminal() success-path branch scrubTaskToken
		// previously lived in exclusively) — a synchronous executor
		// (local/container/apptainer) that runs the tool and then returns a
		// non-nil error (e.g. the command exited non-zero) goes FAILED here,
		// carrying whatever addSecrets attached at dispatch. Without this,
		// every local/docker/apptainer task that simply fails (the common
		// case, not just a cancel) keeps its secret values at rest forever.
		scrubTaskToken(task)
		l.logger.Info("task failed (submit error)", "task_id", task.ID, "error", submitErr)
	} else {
		newState, statusErr := exec.Status(ctx, task)
		if statusErr != nil {
			l.logger.Error("status check", "task_id", task.ID, "error", statusErr)
			task.State = model.TaskStateQueued
		} else if newState.IsTerminal() {
			task.State = newState
			completedAt := time.Now().UTC()
			task.CompletedAt = &completedAt
			stdout, stderr, _ := exec.Logs(ctx, task)
			task.Stdout = stdout
			task.Stderr = stderr
			scrubTaskToken(task)
			l.logger.Info("task completed", "task_id", task.ID, "state", newState, "step_id", task.StepID)
		} else {
			task.State = model.TaskStateQueued
			l.logger.Debug("task queued", "task_id", task.ID, "step_id", task.StepID)
		}
	}

	l.persistSubmitOutcome(ctx, task, rowState)
}

// isSyncExecutor reports whether task submission and execution start happen
// in the same call (local/container/apptainer run inline in Submit()).
// worker and bvbrc are asynchronous: their real run-start is observed later
// (worker checkout, bvbrc's first polled RUNNING), never at submit time.
func isSyncExecutor(t model.ExecutorType) bool {
	switch t {
	case model.ExecutorTypeWorker, model.ExecutorTypeBVBRC:
		return false
	default:
		return true
	}
}

// persistSubmitOutcome writes a submit result without overwriting a state a
// concurrent cancel already made terminal (TerminalizeTask's guard: write
// only while the row is non-terminal). from is the state this code path last
// wrote the row in (QUEUED at dispatch: CreateTask; SCHEDULED at retry:
// ArchiveAndResetTask).
//
// A non-terminal outcome of a worker task is written with an exact-state
// compare-and-set from `from` instead (TerminalizeTaskFrom), the same fix as
// pollInFlight's for the F-J zombie: the row is visible to CheckoutTask from
// the moment it is QUEUED, and a worker that checked it out in between
// (RUNNING, external_id = the worker) must not be put back to QUEUED by this
// stale snapshot (the worker would keep running it and the next checkout
// would start a second copy). When the CAS loses, the winning write stands:
// the row is left alone (DEBUG), which is not an error.
func (l *Loop) persistSubmitOutcome(ctx context.Context, task *model.Task, from model.TaskState) {
	task.Outputs = withoutMarks(task.Outputs)
	if task.ExecutorType == model.ExecutorTypeWorker && !task.State.IsTerminal() {
		applied, err := l.store.TerminalizeTaskFrom(ctx, task, from)
		if err != nil {
			l.logger.Error("persist submit outcome", "task_id", task.ID, "error", err)
			return
		}
		if !applied {
			l.logger.Debug("task left its dispatch state concurrently (checkout, cancel), submit outcome discarded",
				"task_id", task.ID, "from", from, "outcome_state", task.State)
			return
		}
		l.metrics.ObserveTaskTerminal(task, l.workflowNameForTask(ctx, task), "submit")
		return
	}
	applied, err := l.store.TerminalizeTask(ctx, task)
	if err != nil {
		l.logger.Error("persist submit outcome", "task_id", task.ID, "error", err)
		return
	}
	if !applied {
		l.logger.Info("task reached a terminal state concurrently, submit outcome discarded",
			"task_id", task.ID, "outcome_state", task.State)
		return
	}
	l.metrics.ObserveTaskTerminal(task, l.workflowNameForTask(ctx, task), "submit")
}

// mergeScatterOutputs merges scatter results into arrays with proper nesting.
func (l *Loop) mergeScatterOutputs(results []map[string]any, step *model.Step,
	method string, scatterArrays map[string][]any) map[string]any {

	if method == "nested_crossproduct" && len(step.Scatter) > 1 {
		dims := make([]int, len(step.Scatter))
		for i, name := range step.Scatter {
			dims[i] = len(scatterArrays[name])
		}
		return mergeScatterResultsNested(results, step.Out, dims)
	}
	return mergeScatterResults(results, step.Out)
}

// buildSyntheticTasksByStep creates a fake tasksByStepID map from StepInstance outputs,
// for backward compatibility with populateToolAndJob.
func buildSyntheticTasksByStep(steps []*model.StepInstance) map[string]*model.Task {
	m := make(map[string]*model.Task)
	for _, si := range steps {
		if si.State == model.StepStateCompleted && si.Outputs != nil {
			m[si.StepID] = &model.Task{
				StepID:  si.StepID,
				State:   model.TaskStateSuccess,
				Outputs: si.Outputs,
			}
		}
	}
	return m
}

// evaluateWhenConditionFromSteps evaluates 'when' using step instance outputs.
// Step-level loadContents applies before the condition is evaluated, as for
// the scatter iterations (whose inputs come from the step job).
func (l *Loop) evaluateWhenConditionFromSteps(step *model.Step, submissionInputs map[string]any, stepOutputs map[string]map[string]any, files *serverfs.Policy) (bool, error) {
	if step.When == "" {
		return true, nil
	}

	inputs := make(map[string]any)
	for k, v := range submissionInputs {
		inputs[k] = v
	}

	resolveWhenSource := func(src string) any {
		if strings.Contains(src, "/") {
			parts := strings.SplitN(src, "/", 2)
			stepID, outputID := parts[0], parts[1]
			if outputs, ok := stepOutputs[stepID]; ok {
				return outputs[outputID]
			}
			return nil
		}
		// Always set the input, even if nil. CWL spec requires
		// null (not undefined) for missing optional inputs so
		// that when expressions like $(inputs.x !== null) work.
		return submissionInputs[src]
	}

	for _, si := range step.In {
		if si.Source == "" && len(si.Sources) == 0 {
			continue
		}
		// Use Sources array, fall back to Source string.
		sources := si.Sources
		if len(sources) == 0 && si.Source != "" {
			sources = strings.Split(si.Source, ",")
		}
		if len(sources) == 1 {
			v := resolveWhenSource(sources[0])
			// pickValue-aware resolution mirrors stepinput.ResolveInputs so that
			// `when` sees the same flat, picked value as the step's job inputs
			// (a single source may itself be an array from a scattered
			// conditional producer).
			if si.PickValue != "" {
				values := []any{v}
				if arr, ok := v.([]any); ok {
					values = arr
				}
				picked, err := cwloutput.ApplyPickValue(values, si.PickValue)
				if err != nil {
					return false, fmt.Errorf("when condition input %s: %w", si.ID, err)
				}
				v = picked
			}
			inputs[si.ID] = v
		} else if len(sources) > 1 {
			values := make([]any, len(sources))
			for i, src := range sources {
				values[i] = resolveWhenSource(src)
			}
			merged := cwloutput.ApplyLinkMerge(values, si.LinkMerge)
			if si.PickValue != "" {
				picked, err := cwloutput.ApplyPickValue(merged, si.PickValue)
				if err != nil {
					return false, fmt.Errorf("when condition input %s: %w", si.ID, err)
				}
				inputs[si.ID] = picked
			} else {
				inputs[si.ID] = merged
			}
		}
	}

	for _, si := range step.In {
		if v := inputs[si.ID]; si.LoadContents && v != nil {
			loaded, err := stepinput.ApplyLoadContents(v, "", files)
			if err != nil {
				return false, fmt.Errorf("when condition input %s: %w", si.ID, err)
			}
			inputs[si.ID] = loaded
		}
	}

	evaluator := cwlexpr.NewEvaluator(nil)
	ctx := cwlexpr.NewContext(inputs).WithUnavailable(loadcontents.HasUnavailable(inputs))
	return evaluator.EvaluateBool(step.When, ctx)
}

// evaluateWhenForScatterIterationFromSteps evaluates 'when' for a scatter iteration using step outputs.
// marked is stepContents.marked, decided once per step.
func (l *Loop) evaluateWhenForScatterIterationFromSteps(step *model.Step, iterInputs map[string]any,
	submissionInputs map[string]any, stepOutputs map[string]map[string]any, marked bool) (bool, error) {

	inputs := make(map[string]any)
	for k, v := range submissionInputs {
		inputs[k] = v
	}
	for k, v := range iterInputs {
		inputs[k] = v
	}

	evaluator := cwlexpr.NewEvaluator(nil)
	evalCtx := cwlexpr.NewContext(inputs).WithUnavailable(marked)
	return evaluator.EvaluateBool(step.When, evalCtx)
}

// resubmitRetrying re-submits RETRYING tasks to their executor. Each task is
// first CLAIMED with a RETRYING→SCHEDULED CAS: a concurrent cancel may have
// SKIPPED the task since the snapshot above was taken, and re-submitting it
// would resurrect a terminal task; applied=false means someone else moved the
// task and this loop must leave it alone.
func (l *Loop) resubmitRetrying(ctx context.Context, affected map[string]bool) error {
	// Reclaim stranded claims first: a crash between the RETRYING→SCHEDULED
	// claim below and the submit persist leaves a SCHEDULED row that no other
	// phase scans. The scheduler is single-goroutine, so any SCHEDULED task
	// observed at the start of this phase is such a stranded claim — sweep it
	// back to RETRYING so the normal path below reclaims it this tick.
	stranded, err := l.store.GetTasksByState(ctx, model.TaskStateScheduled)
	if err != nil {
		return err
	}
	for _, task := range stranded {
		applied, err := l.store.CASTaskState(ctx, task.ID, model.TaskStateScheduled, model.TaskStateRetrying)
		if err != nil {
			l.logger.Error("reclaim stranded scheduled task", "task_id", task.ID, "error", err)
			continue
		}
		if applied {
			l.logger.Warn("reclaimed stranded SCHEDULED task (crash mid-resubmit)", "task_id", task.ID)
		}
	}

	retrying, err := l.store.GetTasksByState(ctx, model.TaskStateRetrying)
	if err != nil {
		return err
	}

	for _, task := range retrying {
		applied, err := l.store.CASTaskState(ctx, task.ID, model.TaskStateRetrying, model.TaskStateScheduled)
		if err != nil {
			l.logger.Error("claim retrying task", "task_id", task.ID, "error", err)
			continue
		}
		if !applied {
			l.logger.Info("retry resubmit skipped: task no longer RETRYING", "task_id", task.ID)
			continue
		}
		task.State = model.TaskStateScheduled

		// A service task is never re-run (it is created with MaxRetries 0,
		// and markRetries skips it; this covers a task that reached RETRYING
		// or a stranded SCHEDULED claim anyway). Permanent, like the group
		// denial below, and decided BEFORE the failed attempt is archived or
		// the row blanked: the row keeps its stdout and stderr (the reason is
		// appended to stderr on a new line, see failRetryingTaskNow), nothing
		// is archived (ArchiveAndResetTask refuses a service anyway) and no
		// retry is counted.
		if isServiceTask(task) {
			l.logger.Warn("retry refused: a service task is not re-run",
				"task_id", task.ID, "submission_id", task.SubmissionID)
			l.failRetryingTaskNow(ctx, task, model.ServiceNotRerun)
			affected[task.SubmissionID] = true
			continue
		}

		task.ExitCode = nil
		task.Stdout = ""
		task.Stderr = ""
		task.CompletedAt = nil
		task.StartedAt = nil
		task.StageInMs = nil
		task.StageOutMs = nil

		// Keep the failed attempt and write the blanked record now, in one
		// transaction and only while the task is still SCHEDULED (a cancel
		// may have SKIPPED it since the claim). The row still holds the
		// failed attempt: markRetries' FAILED→RETRYING and the claim above
		// are state-only CAS writes; a row already blanked by an earlier
		// pass (crash before the submit persisted) archives nothing. The
		// worker executor's Status reads stdout, stderr and the exit code
		// back from the row during the submit below, so without this write
		// the queued task would show the failed attempt's output again.
		if applied, err := l.store.ArchiveAndResetTask(ctx, task, model.TaskStateScheduled, model.AttemptReasonRetry); err != nil {
			l.logger.Error("archive and blank retried task", "task_id", task.ID, "error", err)
			continue
		} else if !applied {
			l.logger.Info("retry resubmit skipped: task left SCHEDULED", "task_id", task.ID)
			continue
		}

		// Count the retry only now: the write above keeps the old
		// retry_count, and submitAndUpdateTask / failRetryingTaskNow persist
		// the new one with the outcome. A crash in between must not cost
		// the retry twice (the stranded-SCHEDULED reclaim above retries the
		// task again and counts it then).
		task.RetryCount++

		// Worker-group access (#261): a retry puts the task back in the
		// queue, so the submitter must still be allowed its group. A denial
		// is permanent: failRetryingTaskNow exhausts the retry budget
		// (MaxRetries = RetryCount), so markRetries never picks it up again.
		if reason, denied := l.retryGroupDenied(ctx, task); denied {
			l.logger.Warn("retry refused: worker group not allowed for submitter",
				"task_id", task.ID, "submission_id", task.SubmissionID, "reason", reason)
			l.failRetryingTaskNow(ctx, task, reason)
			affected[task.SubmissionID] = true
			continue
		}

		// A server host executor task is resubmitted only while its
		// submitter may still use that executor. Permanent, like the group
		// denial above.
		if l.retryHostExecutorDenied(ctx, task) {
			l.logger.Warn("retry refused: server host executor not allowed for submitter",
				"task_id", task.ID, "submission_id", task.SubmissionID, "executor", task.ExecutorType)
			l.failRetryingTaskNow(ctx, task, model.HostExecutorDenied)
			affected[task.SubmissionID] = true
			continue
		}

		// A BV-BRC task of a service identity is never resubmitted (a task
		// created before this check existed, or by any other path). Permanent,
		// like the group denial above.
		if l.retryServiceBVBRCDenied(ctx, task) {
			l.logger.Warn("retry refused: service identities cannot use the BV-BRC executor",
				"task_id", task.ID, "submission_id", task.SubmissionID)
			l.failRetryingTaskNow(ctx, task, model.ServiceBVBRCDenied)
			affected[task.SubmissionID] = true
			continue
		}

		// Re-run the whole credential policy for the retry: the previous
		// attempt's terminal scrub cleared the delivered token and secrets,
		// and the blessing must be re-checked (it may have been revoked
		// since). See reattachCredentialsForRetry.
		if failed := l.reattachCredentialsForRetry(ctx, task); failed {
			affected[task.SubmissionID] = true
			continue
		}

		l.logger.Info("retrying task", "task_id", task.ID, "attempt", task.RetryCount)
		l.submitAndUpdateTask(ctx, task)
		affected[task.SubmissionID] = true
	}

	return nil
}

// reattachCredentialsForRetry re-runs attachCredentials on a task being
// resubmitted out of RETRYING, using the same sub/step/wf lookups the original
// dispatch used. It resets the task's SecretInputs/SecretEnvNames metadata
// first so a second (or third...) retry does not accumulate duplicate entries
// from the still-present pre-scrub metadata; the token grant is recomputed
// from scratch (a revoked blessing now fails the retry). Returns true when the
// task could not be re-attached (submission/workflow unavailable, a denial, or
// a missing secret) — in that case the task has already been persisted FAILED
// (mirroring failTaskPreDispatch) and the caller must not call
// submitAndUpdateTask.
//
// Tasks that carry no credentials and cannot need any (no secrets metadata, no
// grant, not BV-BRC/worker) are left untouched so a retry never depends on the
// submission still being loadable for them.
func (l *Loop) reattachCredentialsForRetry(ctx context.Context, task *model.Task) bool {
	expects := task.ExecutorType == model.ExecutorTypeBVBRC || task.ExecutorType == model.ExecutorTypeWorker
	if h := task.RuntimeHints; h != nil &&
		(len(h.SecretEnvNames) > 0 || len(h.SecretInputs) > 0 || h.InjectBVBRCToken || h.TokenBlessingID != "") {
		expects = true
	}
	if !expects {
		return false
	}
	sub, err := l.cache.getSubmission(ctx, l.store, task.SubmissionID)
	if err != nil || sub == nil {
		l.logger.Error("retry: load submission to re-attach credentials", "task_id", task.ID, "error", err)
		return l.failRetryingTaskNow(ctx, task, "retry: submission unavailable to re-attach credentials")
	}
	wf, err := l.cache.getWorkflow(ctx, l.store, sub.WorkflowID)
	if err != nil || wf == nil {
		l.logger.Error("retry: load workflow to re-attach credentials", "task_id", task.ID, "error", err)
		return l.failRetryingTaskNow(ctx, task, "retry: workflow unavailable to re-attach credentials")
	}
	step := findStep(wf, task.StepID)

	if task.RuntimeHints != nil {
		task.RuntimeHints.SecretInputs = nil
		task.RuntimeHints.SecretEnvNames = nil
	}
	if err := l.attachCredentials(ctx, task, step, wf, sub); err != nil {
		l.logger.Error("retry: re-attach credentials failed", "task_id", task.ID, "error", err)
		return l.failRetryingTaskNow(ctx, task, err.Error())
	}
	return false
}

// isServiceTask reports whether task is a service (gowe:Service): stored as
// one (is_service) or carrying the spec in its hints.
func isServiceTask(task *model.Task) bool {
	return task.IsService || (task.RuntimeHints != nil && task.RuntimeHints.Service != nil)
}

// retryGroupDenied reports whether the worker-group policy (#261) refuses
// re-queueing task, with the reason. Only worker tasks are checked; the group
// is the one stored on the task (nil hints or "" = the default group) and the
// user is the submission's SubmittedBy. When the submission cannot be loaded
// the check is left to reattachCredentialsForRetry, which fails a worker task
// for that reason anyway.
func (l *Loop) retryGroupDenied(ctx context.Context, task *model.Task) (string, bool) {
	if l.groupPolicy == nil || task.ExecutorType != model.ExecutorTypeWorker {
		return "", false
	}
	sub, err := l.cache.getSubmission(ctx, l.store, task.SubmissionID)
	if err != nil || sub == nil {
		return "", false
	}
	group := ""
	if task.RuntimeHints != nil {
		group = task.RuntimeHints.WorkerGroup
	}
	if l.groupPolicy.Allowed(sub.SubmittedBy, group) {
		return "", false
	}
	return groupacl.DeniedReason(sub.SubmittedBy, group), true
}

// retryHostExecutorDenied reports whether task runs on a server host
// executor its submitter may not use (HostExecutorAllowed). With a policy
// set, a submission that cannot be loaded counts as denied (fail closed:
// reattachCredentialsForRetry does not load it for such tasks).
func (l *Loop) retryHostExecutorDenied(ctx context.Context, task *model.Task) bool {
	if l.hostExecutorAllowed == nil || !model.IsServerHostExecutor(task.ExecutorType) {
		return false
	}
	sub, err := l.cache.getSubmission(ctx, l.store, task.SubmissionID)
	if err != nil || sub == nil {
		return true
	}
	return !l.HostExecutorAllowed(sub.SubmittedBy, task.ExecutorType)
}

// retryServiceBVBRCDenied reports whether task is a BV-BRC task of a
// submission by a service identity, which must not be resubmitted. When the
// submission cannot be loaded the check is left to
// reattachCredentialsForRetry, which fails every BV-BRC task for that reason.
func (l *Loop) retryServiceBVBRCDenied(ctx context.Context, task *model.Task) bool {
	if task.ExecutorType != model.ExecutorTypeBVBRC {
		return false
	}
	sub, err := l.cache.getSubmission(ctx, l.store, task.SubmissionID)
	if err != nil || sub == nil {
		return false
	}
	return model.IsServiceUsername(sub.SubmittedBy)
}

// failRetryingTaskNow terminalizes a SCHEDULED (claimed-for-retry) task as
// FAILED with no further retries, for use when reattachCredentialsForRetry
// cannot proceed or the worker-group policy denies the retry (#261). Mirrors failTaskPreDispatch's task-side effects; unlike
// that helper it has no step instance in hand, so it persists through
// persistSubmitOutcome (TerminalizeTask), same as submitAndUpdateTask's own
// no-executor-found branch. A service task keeps the stdout and stderr of
// its run (never blanked before this call): the reason is appended to
// stderr on a new line. Any other task's stderr is set to the reason.
func (l *Loop) failRetryingTaskNow(ctx context.Context, task *model.Task, reason string) bool {
	now := time.Now().UTC()
	task.State = model.TaskStateFailed
	if isServiceTask(task) {
		if task.Stderr != "" && !strings.HasSuffix(task.Stderr, "\n") {
			task.Stderr += "\n"
		}
		task.Stderr += reason
	} else {
		task.Stderr = reason
	}
	task.CompletedAt = &now
	task.MaxRetries = task.RetryCount
	task.RuntimeHints.ScrubSecrets() // never persist a half-attached credential
	// A terminal outcome: persisted through TerminalizeTask (the row was
	// claimed SCHEDULED).
	l.persistSubmitOutcome(ctx, task, model.TaskStateScheduled)
	return true
}

// pollInFlight checks QUEUED and RUNNING tasks for status updates (for async executors).
func (l *Loop) pollInFlight(ctx context.Context, affected map[string]bool) error {
	for _, state := range []model.TaskState{model.TaskStateQueued, model.TaskStateRunning} {
		tasks, err := l.store.GetTasksByState(ctx, state)
		if err != nil {
			return err
		}

		for _, task := range tasks {
			// Sub-workflow proxy tasks pair 1:1 with child submissions and
			// advance from the child's state, not from an executor backend —
			// intercept them before the registry lookup. [F8]
			if task.ExecutorType == model.ExecutorTypeSubworkflow {
				l.pollSubworkflowTask(ctx, task, affected)
				continue
			}
			// QUEUED worker tasks change state only via server handlers
			// (checkout → RUNNING, complete → terminal): polling them here
			// races the checkout transaction — the stale snapshot write was
			// the F-J zombie (external_id clobbered, task invisible to
			// Requeue/ReconcileWorkerTasks). They stay in the RUNNING scan so
			// worker-reported terminal states are still collected.
			if state == model.TaskStateQueued && task.ExecutorType == model.ExecutorTypeWorker {
				continue
			}
			exec, err := l.registry.Get(task.ExecutorType)
			if err != nil {
				l.logger.Error("get executor for poll", "task_id", task.ID, "error", err)
				continue
			}

			newState, err := exec.Status(ctx, task)
			if err != nil {
				l.logger.Error("poll status", "task_id", task.ID, "error", err)
				continue
			}

			if newState == task.State {
				continue
			}

			if newState.IsTerminal() {
				task.State = newState
				now := time.Now().UTC()
				task.CompletedAt = &now
				stdout, stderr, _ := exec.Logs(ctx, task)
				task.Stdout = stdout
				task.Stderr = stderr
				scrubTaskToken(task)
				task.Outputs = withoutMarks(task.Outputs)
				l.logger.Info("task completed (poll)", "task_id", task.ID, "state", newState)

				// CAS write: a concurrent cancel may have already terminalized
				// this task (SKIPPED); the poll result must not overwrite it.
				applied, err := l.store.TerminalizeTask(ctx, task)
				if err != nil {
					l.logger.Error("terminalize polled task", "task_id", task.ID, "error", err)
					continue
				}
				if !applied {
					l.logger.Info("task reached a terminal state concurrently, leaving as-is",
						"task_id", task.ID, "polled_state", newState)
				} else {
					l.metrics.ObserveTaskTerminal(task, l.workflowNameForTask(ctx, task), "poll")
				}
				affected[task.SubmissionID] = true
				continue
			}

			// Non-terminal observations persist through narrow CAS writes only —
			// never a full-row UpdateTask, which would clobber concurrent
			// handler writes (external_id, started_at; the F-J zombie).
			if task.State == model.TaskStateQueued && newState == model.TaskStateRunning {
				applied, err := l.store.MarkTaskRunning(ctx, task.ID)
				if err != nil {
					l.logger.Error("mark polled task running", "task_id", task.ID, "error", err)
					continue
				}
				if !applied {
					// The task left QUEUED concurrently (checkout, cancel SKIP,
					// worker report) — the winning write stands.
					l.logger.Debug("task no longer QUEUED, leaving as-is",
						"task_id", task.ID, "polled_state", newState)
					continue
				}
				affected[task.SubmissionID] = true
				continue
			}

			// Any other non-terminal observation — e.g. a transient bvbrc
			// RUNNING→QUEUED regression — is deliberately NOT persisted:
			// MarkTaskRunning cannot express it, and rewriting the row from a
			// stale snapshot is exactly the F-J clobber. The platform state is
			// re-observed next tick. [N1]
			l.logger.Debug("ignoring non-terminal state observation",
				"task_id", task.ID, "state", task.State, "polled_state", newState)
		}
	}

	return nil
}

// pollSubworkflowTask advances an in-flight sub-workflow proxy task from its
// child submission's state:
//
//	(a) reconciliation — the proxy's own submission or step instance is
//	    already terminal: cancel the child, retire the proxy as SKIPPED, and
//	    conditionally SKIP the step. This is the ONLY path that cancels a
//	    proxy: CancelNonTerminalTasks deliberately excludes subworkflow
//	    proxies so a parent cancel leaves them RUNNING (in this scan) until
//	    the cascade has reached their children — nested sub-workflows thus
//	    cancel one level per tick with no explicit recursion [F2,M2]
//	(b) repair — no child exists (crash between the dispatch transaction and
//	    child creation): recreate it deterministically from task.Job [F4]
//	(c) advancement — child COMPLETED → proxy SUCCESS with the child's
//	    outputs; child FAILED or CANCELLED → proxy FAILED with the child's
//	    error in Stderr. CANCELLED maps to FAILED (not SKIPPED) because
//	    advanceSteps sets anyFailed only for FAILED tasks — a SKIPPED proxy
//	    would let the parent COMPLETE with a null hole in the gathered
//	    array. [F1,F9]
//
// All child reads go through GetChildSubmissions, which is uncached — the
// tickCache could hold a pre-cancel snapshot. [F11]
func (l *Loop) pollSubworkflowTask(ctx context.Context, task *model.Task, affected map[string]bool) {
	// Fresh reads (not tickCache): reconciliation exists to observe cancels
	// that landed after this tick's cache was primed.
	sub, err := l.store.GetSubmission(ctx, task.SubmissionID)
	if err != nil {
		l.logger.Error("get submission for subworkflow poll", "task_id", task.ID, "error", err)
		return
	}
	si, err := l.store.GetStepInstance(ctx, task.StepInstanceID)
	if err != nil {
		l.logger.Error("get step instance for subworkflow poll", "task_id", task.ID, "error", err)
		return
	}

	// (a) Reconciliation.
	if sub == nil || sub.State.IsTerminal() || si == nil || si.State.IsTerminal() {
		children, err := l.store.GetChildSubmissions(ctx, task.ID)
		if err != nil {
			// Strict scan: a corrupt child row surfaces as an error. Skip the
			// task this tick (no terminalization) — the proxy stays RUNNING
			// and is retried next tick.
			l.logger.Error("list children for subworkflow reconcile", "task_id", task.ID, "error", err)
			return
		}
		for _, child := range children {
			if !child.State.IsTerminal() {
				l.cancelChildSubmission(ctx, child)
			}
		}
		now := time.Now().UTC()
		task.State = model.TaskStateSkipped
		task.CompletedAt = &now
		// Defense in depth: subworkflow proxy tasks never carry
		// RuntimeHints.Secrets (see reconcileDispatchWithCancel's identical
		// note) — scrub unconditionally anyway.
		scrubTaskToken(task)
		applied, err := l.store.TerminalizeTask(ctx, task)
		if err != nil {
			l.logger.Error("skip orphaned subworkflow proxy", "task_id", task.ID, "error", err)
			return
		}
		// Proxies are excluded from CancelNonTerminalTasks (its RETURN
		// COUNT never sees them) — this reconciliation retirement is the
		// one per-row SKIP count, gated on the CAS write applying.
		if applied {
			l.metrics.AddTasksSkipped(1)
		}
		if si != nil && !si.State.IsTerminal() {
			l.skipStepInstanceIfActive(ctx, si.ID)
		}
		l.logger.Info("subworkflow proxy reconciled (parent terminal)",
			"task_id", task.ID, "submission_id", task.SubmissionID)
		affected[task.SubmissionID] = true
		return
	}

	children, err := l.store.GetChildSubmissions(ctx, task.ID)
	if err != nil {
		// Strict scan: "child exists but its row is corrupt" surfaces as an
		// error, NOT as an empty list — running the repair below on it would
		// create a duplicate child. Skip the task this tick.
		l.logger.Error("list children for subworkflow poll", "task_id", task.ID, "error", err)
		return
	}

	// (b) Repair.
	if len(children) == 0 {
		l.repairSubworkflowChild(ctx, task, sub, si, affected)
		return
	}

	// (c) Advancement.
	child := children[0]
	switch child.State {
	case model.SubmissionStateCompleted:
		task.State = model.TaskStateSuccess
		task.Outputs = withoutMarks(child.Outputs)
	case model.SubmissionStateFailed:
		task.State = model.TaskStateFailed
		task.Stderr = formatChildError(child)
	case model.SubmissionStateCancelled:
		task.State = model.TaskStateFailed
		task.Stderr = fmt.Sprintf("child submission %s cancelled", child.ID)
	default:
		return // Child still in flight — poll again next tick.
	}
	now := time.Now().UTC()
	task.CompletedAt = &now
	// Defense in depth: proxy tasks never carry RuntimeHints.Secrets (see
	// reconcileDispatchWithCancel's identical note) — scrub unconditionally.
	scrubTaskToken(task)
	// CAS write: a concurrent cancel may have already terminalized this proxy
	// (SKIPPED); the child's result must not overwrite it. [F3]
	applied, err := l.store.TerminalizeTask(ctx, task)
	if err != nil {
		l.logger.Error("terminalize subworkflow proxy", "task_id", task.ID, "error", err)
		return
	}
	if !applied {
		l.logger.Info("subworkflow proxy reached a terminal state concurrently, leaving as-is",
			"task_id", task.ID)
	} else {
		l.logger.Info("subworkflow proxy advanced",
			"task_id", task.ID, "state", task.State, "child_id", child.ID)
		l.metrics.ObserveTaskTerminal(task, l.workflowNameForTask(ctx, task), "subworkflow")
	}
	affected[task.SubmissionID] = true
}

// repairSubworkflowChild recreates a missing child submission from its
// persisted proxy: the dispatch crashed after the task transaction but before
// child creation. task.Job already holds the fully-resolved combination, so
// the repair re-parses the sub-workflow graph but never re-runs scatter
// combination or valueFrom/when JavaScript (deterministic recovery). [F4]
func (l *Loop) repairSubworkflowChild(ctx context.Context, task *model.Task,
	sub *model.Submission, si *model.StepInstance, affected map[string]bool) {

	fail := func(reason string) {
		// Same policy as dispatch-time child-creation failure. [F11]
		l.failSubworkflowProxy(ctx, task, si, reason)
		affected[task.SubmissionID] = true
	}

	wf, err := l.cache.getWorkflow(ctx, l.store, sub.WorkflowID)
	if err != nil || wf == nil {
		l.logger.Error("get workflow for subworkflow repair", "task_id", task.ID, "error", err)
		return
	}
	step := findStep(wf, task.StepID)
	if step == nil {
		fail(fmt.Sprintf("repair child submission: step %s not found in workflow %s", task.StepID, wf.ID))
		return
	}
	graphDoc, err := parser.New(l.logger).ParseGraph([]byte(wf.RawCWL))
	if err != nil {
		fail(fmt.Sprintf("repair child submission: parse parent CWL: %v", err))
		return
	}
	subGraph := graphDoc.SubWorkflows[step.ToolRef]
	if subGraph == nil {
		fail(fmt.Sprintf("repair child submission: sub-workflow %q not found", step.ToolRef))
		return
	}
	child, err := l.createChildSubmission(ctx, task, subGraph, task.Job, sub, wf)
	if err != nil {
		fail(fmt.Sprintf("repair child submission: %v", err))
		return
	}
	l.logger.Info("subworkflow child repaired", "task_id", task.ID, "child_id", child.ID)
	affected[task.SubmissionID] = true
}

// formatChildError renders a failed child submission's error for the proxy
// task's Stderr, so the parent's buildSubmissionError surfaces the child's
// failure detail. [F9]
func formatChildError(child *model.Submission) string {
	if child.Error == nil {
		return fmt.Sprintf("child submission %s failed", child.ID)
	}
	msg := fmt.Sprintf("child submission %s failed: %s: %s", child.ID, child.Error.Code, child.Error.Message)
	if child.Error.Context != nil && child.Error.Context.Stderr != "" {
		msg += "\n" + child.Error.Context.Stderr
	}
	return msg
}

// detectStuckTasks identifies classes of QUEUED worker tasks making zero progress.
// Tasks are grouped by their scheduling requirements; if a group's count hasn't
// decreased for StuckTaskThreshold consecutive ticks AND no capable worker exists,
// an error is logged and optionally the oldest task is failed. With a capable
// worker it is a WARN, or an INFO when every capable worker has no free slot.
// The message of a key is logged at the threshold, then at most once per
// stuckLogInterval while the key has queued tasks (progress does not reset
// it), except at once when its kind is more severe than the last logged;
// the fail action is not rate limited. A key whose worker group is paused
// (or the server) is not judged; its stale ticks start again after the pause.
func (l *Loop) detectStuckTasks(ctx context.Context, affected map[string]bool) error {
	queuedTasks, err := l.store.GetTasksByState(ctx, model.TaskStateQueued)
	if err != nil {
		return err
	}

	// Group QUEUED worker tasks by requirement key. A service task is left
	// out: it waits in the queue until a service-mode worker of its group
	// takes it and is never failed as stuck (the capacity checked here is
	// that of ordinary workers).
	currentCounts := make(map[taskRequirementKey]int)
	tasksByKey := make(map[taskRequirementKey][]*model.Task)
	for _, task := range queuedTasks {
		if task.ExecutorType != model.ExecutorTypeWorker || isServiceTask(task) {
			continue
		}
		key := requirementKeyForTask(task)
		currentCounts[key]++
		tasksByKey[key] = append(tasksByKey[key], task)
	}

	caps := l.workerCapabilities()
	// RUNNING worker tasks per worker id, read at most once per call and
	// only when a matchable key is at or past the threshold.
	var running map[string]int
	runningRead := false

	for key, count := range currentCounts {
		if l.pause().Covers(key.WorkerGroup) {
			l.stuck.lastCounts[key] = count
			l.stuck.staleTicks[key] = 0
			delete(l.stuck.freeSlotTicks, key)
			continue
		}
		lastCount, existed := l.stuck.lastCounts[key]
		if existed && count >= lastCount {
			// No progress (count didn't decrease).
			l.stuck.staleTicks[key]++
		} else {
			// Progress made or new key.
			l.stuck.staleTicks[key] = 0
			// Tasks were taken: the free slots seen were used.
			delete(l.stuck.freeSlotTicks, key)
		}
		l.stuck.lastCounts[key] = count

		// Build a synthetic RuntimeHints for canMatchTask from the key.
		hints := hintsFromRequirementKey(key)
		canMatch, reason := canMatchTask(caps, hints, key.HostTool)

		// Emit an early warning at half the stuck threshold when no worker can match.
		if l.stuck.staleTicks[key] == l.config.StuckTaskThreshold/2 && !canMatch {
			l.logger.Warn("tasks approaching stuck threshold: no capable worker",
				"count", count, "reason", reason,
				"group", key.WorkerGroup,
				"prestage", key.PrestageIDs,
				"cores", key.Cores, "ram_mb", key.RamMB, "host_tool", key.HostTool, "image_host", key.ImageHost, "fetch_host", key.FetchHost, "labels", key.Labels,
				"stale_ticks", l.stuck.staleTicks[key],
				"threshold", l.config.StuckTaskThreshold)
		}

		if l.stuck.staleTicks[key] < l.config.StuckTaskThreshold {
			continue
		}

		level := slog.LevelError
		if canMatch {
			if !runningRead {
				runningRead = true
				if running, err = l.store.CountRunningTasksByWorker(ctx); err != nil {
					l.logger.Debug("stuck detection: count running tasks", "error", err)
					running = nil
				}
			}
			switch {
			case running == nil:
				// Slots unknown: WARN, as before slots were looked at, so a
				// store failure never hides tasks that are not picked up.
				level = slog.LevelWarn
			case anyFreeSlot(caps, hints, key.HostTool, running):
				// A free slot counts only once seen on
				// stuckFreeSlotTicks ticks in a row.
				l.stuck.freeSlotTicks[key]++
				level = slog.LevelInfo
				if l.stuck.freeSlotTicks[key] >= stuckFreeSlotTicks {
					level = slog.LevelWarn
				}
			default:
				// Every capable worker busy: the tasks wait their turn.
				l.stuck.freeSlotTicks[key] = 0
				level = slog.LevelInfo
			}
		} else {
			l.stuck.freeSlotTicks[key] = 0
		}
		// Logged when the threshold is reached, then at most once per
		// stuckLogInterval while the key has queued tasks, except at once
		// when the kind is more severe than the one last logged.
		if last, logged := l.stuck.loggedAt[key]; !logged || level > last.level || time.Since(last.at) >= stuckLogInterval {
			l.stuck.loggedAt[key] = stuckLog{at: time.Now(), level: level}
			switch level {
			case slog.LevelError:
				l.logger.Error("stuck tasks: no capable worker",
					"count", count, "reason", reason,
					"group", key.WorkerGroup,
					"prestage", key.PrestageIDs,
					"cores", key.Cores, "ram_mb", key.RamMB, "host_tool", key.HostTool, "image_host", key.ImageHost, "fetch_host", key.FetchHost, "labels", key.Labels,
					"stale_ticks", l.stuck.staleTicks[key])
			default:
				msg := "stuck tasks: queued but not being picked up"
				if level == slog.LevelInfo {
					msg = "tasks waiting for a free worker slot"
				}
				l.logger.Log(ctx, level, msg,
					"count", count,
					"group", key.WorkerGroup,
					"prestage", key.PrestageIDs,
					"cores", key.Cores, "ram_mb", key.RamMB, "host_tool", key.HostTool, "image_host", key.ImageHost, "fetch_host", key.FetchHost, "labels", key.Labels,
					"stale_ticks", l.stuck.staleTicks[key])
			}
		}

		// A task that requires worker labels waits for a worker with them
		// and is never failed as stuck (warn only).
		if l.config.StuckTaskAction == "fail" && !canMatch && key.Labels == "" {
			// Fail the oldest task in this group (by CreatedAt).
			oldest := tasksByKey[key][0]
			for _, t := range tasksByKey[key][1:] {
				if t.CreatedAt.Before(oldest.CreatedAt) {
					oldest = t
				}
			}

			// Build a rich error message with task requirements and worker summary.
			stderrMsg := buildStuckTaskError(key, reason, caps, l.stuck.staleTicks[key])

			now := time.Now().UTC()
			oldest.State = model.TaskStateFailed
			oldest.Stderr = stderrMsg
			oldest.CompletedAt = &now
			// No capable worker exists — retrying won't help. Exhaust retries
			// so markRetries does not re-queue this task.
			oldest.MaxRetries = oldest.RetryCount
			// H2: this is a real (non-proxy) task that may have been
			// dispatched with addSecrets-attached RuntimeHints.Secrets and
			// then sat QUEUED long enough to be declared stuck — this
			// terminal write does not go through submitAndUpdateTask or
			// pollInFlight, so it must scrub explicitly or the secret values
			// stay at rest on a FAILED row forever.
			scrubTaskToken(oldest)
			// CAS write: oldest was snapshotted as QUEUED, but a worker may
			// have checked it out (QUEUED->RUNNING with a new external_id)
			// between the snapshot and this write, or a concurrent cancel
			// may have already terminalized it (SKIPPED). TerminalizeTask's
			// "not already terminal" guard would still let this stale
			// full-row write through against a checked-out RUNNING task,
			// clobbering the worker's external_id; require the task to
			// still be exactly QUEUED instead.
			applied, err := l.store.TerminalizeTaskFrom(ctx, oldest, model.TaskStateQueued)
			if err != nil {
				l.logger.Error("fail stuck task", "task_id", oldest.ID, "error", err)
			} else if !applied {
				l.logger.Debug("stuck task no longer queued, leaving",
					"task_id", oldest.ID)
			} else {
				l.logger.Info("failed stuck task", "task_id", oldest.ID, "reason", reason)
				affected[oldest.SubmissionID] = true
				// A stuck QUEUED task never had a started_at, so the
				// duration histograms are skipped by ObserveTaskTerminal's
				// own guard — only the failures{reason="stuck"} counter
				// increments (S1).
				l.metrics.ObserveTaskTerminal(oldest, l.workflowNameForTask(ctx, oldest), "stuck")
			}
		}
	}

	// Clean up keys that no longer have queued tasks.
	for key := range l.stuck.lastCounts {
		if currentCounts[key] == 0 {
			delete(l.stuck.lastCounts, key)
			delete(l.stuck.staleTicks, key)
			delete(l.stuck.loggedAt, key)
			delete(l.stuck.freeSlotTicks, key)
		}
	}

	return nil
}

// anyFreeSlot reports whether a worker that could run tasks with these hints
// holds fewer RUNNING tasks than its slots (--concurrency; a worker that did
// not report slots runs one task at a time). running is
// CountRunningTasksByWorker's map. Only the slot count is looked at: a
// worker with a free slot whose cores, RAM or GPUs are taken counts as free.
// A paused worker takes nothing, so it has no free slot.
func anyFreeSlot(caps *WorkerCapabilities, hints *model.RuntimeHints, hostTool bool, running map[string]int) bool {
	_, workers, _ := matchWorkers(caps, hints, hostTool, true)
	for _, w := range workers {
		if w.Paused {
			continue
		}
		slots := 1
		if w.Slots != nil {
			slots = *w.Slots
		}
		if running[w.ID] < slots {
			return true
		}
	}
	return false
}

// requirementKeyForTask builds a taskRequirementKey from a task's runtime hints.
func requirementKeyForTask(task *model.Task) taskRequirementKey {
	key := taskRequirementKey{HostTool: needsHostTools(task)}
	if task.RuntimeHints != nil {
		key.WorkerGroup = task.RuntimeHints.WorkerGroup
		key.Labels = task.RuntimeHints.Labels
		if task.RuntimeHints.Image != nil {
			key.ImageHost = task.RuntimeHints.Image.Host
		}
		if host, needs := task.RuntimeHints.SquashFSHost(); needs {
			key.FetchHost = host
		}
		key.Cores = task.RuntimeHints.Cores
		key.RamMB = task.RuntimeHints.RamMB
		var prestageIDs []string
		for _, ds := range task.RuntimeHints.RequiredDatasets {
			if ds.Mode == "prestage" {
				prestageIDs = append(prestageIDs, ds.ID)
			}
		}
		if len(prestageIDs) > 0 {
			sort.Strings(prestageIDs)
			key.PrestageIDs = strings.Join(prestageIDs, ",")
		}
	}
	return key
}

// hintsFromRequirementKey reconstructs a RuntimeHints from a taskRequirementKey
// for use with canMatchTask.
func hintsFromRequirementKey(key taskRequirementKey) *model.RuntimeHints {
	hints := &model.RuntimeHints{}
	// An untagged task is only ever checked out by default-group workers
	// (CheckoutTask), so judge it against that group rather than against
	// every online worker: a large task that only a non-default worker could
	// fit would otherwise read as matchable and never be reported (#324).
	hints.WorkerGroup = key.WorkerGroup
	if hints.WorkerGroup == "" {
		hints.WorkerGroup = defaultWorkerGroupKey
	}
	hints.Cores = key.Cores
	hints.RamMB = key.RamMB
	hints.Labels = key.Labels
	if key.ImageHost != "" {
		hints.Image = &model.ImageSpec{Host: key.ImageHost}
	}
	if key.FetchHost != "" {
		hints.ArtifactHost, hints.NeedsSquashFS = key.FetchHost, true
	}
	if key.PrestageIDs != "" {
		for _, id := range strings.Split(key.PrestageIDs, ",") {
			hints.RequiredDatasets = append(hints.RequiredDatasets, model.DatasetRequirement{
				ID:   id,
				Mode: "prestage",
			})
		}
	}
	return hints
}

// buildStuckTaskError constructs a detailed error message for a stuck task,
// including what the task required and what workers are currently available.
func buildStuckTaskError(key taskRequirementKey, reason string, caps *WorkerCapabilities, staleTicks int) string {
	var b strings.Builder
	b.WriteString("Task stuck: no capable worker available\n")

	b.WriteString("Required:")
	if key.WorkerGroup != "" {
		fmt.Fprintf(&b, " worker_group=%s", key.WorkerGroup)
	}
	if key.PrestageIDs != "" {
		fmt.Fprintf(&b, " prestage=[%s]", key.PrestageIDs)
	}
	if key.Cores > 0 || key.RamMB > 0 {
		fmt.Fprintf(&b, " cores>=%d ram_mb>=%d", key.Cores, key.RamMB)
	}
	if key.HostTool {
		b.WriteString(" host_tools (no container: --allow-host-tools)")
	}
	if key.ImageHost != "" {
		fmt.Fprintf(&b, " image_fetch_from=%s", key.ImageHost)
	}
	if key.FetchHost != "" {
		fmt.Fprintf(&b, " squashfs_fetch_from=%s", key.FetchHost)
	}
	if key.Labels != "" {
		fmt.Fprintf(&b, " labels=[%s]", key.Labels)
	}
	if key.WorkerGroup == "" && key.PrestageIDs == "" && key.Cores == 0 && key.RamMB == 0 && !key.HostTool && key.ImageHost == "" && key.FetchHost == "" && key.Labels == "" {
		b.WriteString(" (no specific constraints)")
	}
	b.WriteString("\n")

	if caps.OnlineCount == 0 {
		b.WriteString("Available workers: 0 online\n")
	} else {
		groupSet := make(map[string]bool)
		runtimeSet := make(map[string]bool)
		datasetSet := make(map[string]bool)
		for _, w := range caps.Workers {
			g := w.Group
			if g == "" {
				g = "default"
			}
			groupSet[g] = true
			runtimeSet[string(w.Runtime)] = true
			for dsID := range w.Datasets {
				datasetSet[dsID] = true
			}
		}
		groups := sortedKeys(groupSet)
		runtimes := sortedKeys(runtimeSet)
		datasets := sortedKeys(datasetSet)

		fmt.Fprintf(&b, "Available workers: %d online (groups: [%s], runtimes: [%s]",
			caps.OnlineCount, strings.Join(groups, ", "), strings.Join(runtimes, ", "))
		if len(datasets) > 0 {
			fmt.Fprintf(&b, ", datasets: [%s]", strings.Join(datasets, ", "))
		}
		b.WriteString(")\n")
		if key.Cores > 0 || key.RamMB > 0 {
			var parts []string
			for _, g := range groups {
				if caps.UncappedByGroup[g] > 0 {
					parts = append(parts, fmt.Sprintf("%s: (some workers unreported)", g))
					continue
				}
				parts = append(parts, fmt.Sprintf("%s: %d cores, %d MiB", g, caps.MaxCoresByGroup[g], caps.MaxMemMBByGroup[g]))
			}
			fmt.Fprintf(&b, "Largest capacity per group: %s\n", strings.Join(parts, "; "))
		}
	}

	fmt.Fprintf(&b, "Reason: %s\n", reason)
	fmt.Fprintf(&b, "Stale ticks: %d", staleTicks)
	return b.String()
}

// sortedKeys returns the keys of a map[string]bool in sorted order.
func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// advanceSteps checks DISPATCHED/RUNNING StepInstances and completes them
// when all their Tasks are terminal.
func (l *Loop) advanceSteps(ctx context.Context, affected map[string]bool) error {
	for _, state := range []model.StepInstanceState{model.StepStateDispatched, model.StepStateRunning} {
		steps, err := l.store.ListStepsByState(ctx, state)
		if err != nil {
			return err
		}

		for _, si := range steps {
			sub, err := l.cache.getSubmission(ctx, l.store, si.SubmissionID)
			if err != nil || sub == nil {
				l.logger.Error("get submission for advance steps", "si_id", si.ID, "error", err)
				continue
			}

			// A terminal submission can never make progress: this
			// DISPATCHED/RUNNING step instance is an orphan (e.g. a cancel
			// whose cascade missed it, or its workflow was deleted after
			// finalization). Terminalize it once instead of re-selecting and
			// re-processing it every tick (#128).
			if sub.State.IsTerminal() {
				l.orphanedByTerminalSubmission(ctx, si, sub)
				continue
			}

			tasks, err := l.store.ListTasksByStepInstance(ctx, si.ID)
			if err != nil {
				l.logger.Error("list tasks for step", "si_id", si.ID, "error", err)
				continue
			}

			if len(tasks) == 0 {
				continue
			}

			allTerminal := true
			anyFailed := false
			anyRunning := false
			anySkipped := false
			for _, t := range tasks {
				if t.State == model.TaskStateFailed && t.RetryCount < t.MaxRetries && !isServiceTask(t) {
					// Task will be retried — treat as non-terminal. (Never a
					// service: markRetries skips it, so it stays FAILED.)
					allTerminal = false
					continue
				}
				if !t.State.IsTerminal() {
					allTerminal = false
					if t.State == model.TaskStateRunning {
						anyRunning = true
					}
				}
				if t.State == model.TaskStateFailed {
					anyFailed = true
				}
				if t.State == model.TaskStateSkipped {
					anySkipped = true
				}
			}

			if allTerminal && si.ScatterCount > 0 {
				// Scatter fan-in requires the full index set: a crash during
				// legacy serial task creation can leave fewer task rows than
				// ScatterCount, and completing over the gap would emit an
				// undersized output array. Duplicate rows (same index twice)
				// are harmless — the results slice below is sized by
				// ScatterCount, never len(tasks). [F5]
				distinct := make(map[int]bool)
				for _, t := range tasks {
					if t.ScatterIndex >= 0 && t.ScatterIndex < si.ScatterCount {
						distinct[t.ScatterIndex] = true
					}
				}
				if len(distinct) < si.ScatterCount {
					l.logger.Warn("scatter fan-in waiting: incomplete task index set",
						"si_id", si.ID, "have", len(distinct), "want", si.ScatterCount)
					continue
				}
			}

			if !allTerminal {
				// Update to RUNNING if any task is running.
				if anyRunning && si.State == model.StepStateDispatched {
					si.State = model.StepStateRunning
					if err := l.updateStepInstance(ctx, si); err != nil {
						l.logger.Error("update step running", "si_id", si.ID, "error", err)
					}
					affected[si.SubmissionID] = true
				}
				continue
			}

			// All tasks terminal — merge outputs and complete.
			now := time.Now().UTC()
			if anyFailed {
				si.State = model.StepStateFailed
			} else if anySkipped {
				// SKIPPED tasks arise only from cancellation
				// (CancelNonTerminalTasks or subworkflow reconciliation) —
				// when-skip synthetics are terminal SUCCESS, never SKIPPED.
				// Completing over a SKIPPED task would produce a COMPLETED
				// step under a cancelled submission (with null holes, for
				// scatter). Mirror the cancel and skip the step, scatter or
				// not. [M2]
				si.State = model.StepStateSkipped
			} else {
				si.State = model.StepStateCompleted

				// Merge outputs from tasks, ordered by ScatterIndex.
				if si.ScatterCount > 0 {
					// Scatter step: merge by scatter index.
					// Load step definition for output IDs.
					sub, _ := l.cache.getSubmission(ctx, l.store, si.SubmissionID)
					if sub != nil {
						wf, _ := l.cache.getWorkflow(ctx, l.store, sub.WorkflowID)
						if wf != nil {
							step := findStep(wf, si.StepID)
							if step != nil {
								results := make([]map[string]any, si.ScatterCount)
								for _, t := range tasks {
									if t.ScatterIndex >= 0 && t.ScatterIndex < len(results) {
										results[t.ScatterIndex] = t.Outputs
									}
								}
								if si.ScatterMethod == "nested_crossproduct" && len(si.ScatterDims) > 1 {
									si.Outputs = withoutMarks(mergeScatterResultsNested(results, step.Out, si.ScatterDims))
								} else {
									si.Outputs = withoutMarks(mergeScatterResults(results, step.Out))
								}
							}
						}
					}
				} else if len(tasks) == 1 {
					si.Outputs = withoutMarks(tasks[0].Outputs)
				}
			}
			si.CompletedAt = &now

			if err := l.updateStepInstance(ctx, si); err != nil {
				l.logger.Error("complete step", "si_id", si.ID, "error", err)
				continue
			}
			l.logger.Info("step completed", "si_id", si.ID, "step_id", si.StepID, "state", si.State)
			affected[si.SubmissionID] = true
		}
	}

	return nil
}

// finalizeSubmissions updates submission state based on StepInstance states.
func (l *Loop) finalizeSubmissions(ctx context.Context, affected map[string]bool) error {
	// Check RUNNING and PENDING submissions.
	for _, state := range []string{"RUNNING", "PENDING"} {
		subs, err := l.listSubmissionsByState(ctx, state)
		if err != nil {
			l.logger.Error("list submissions for finalize", "state", state, "error", err)
			continue
		}
		for _, sub := range subs {
			affected[sub.ID] = true
		}
	}

	for subID := range affected {
		sub, err := l.cache.getSubmission(ctx, l.store, subID)
		if err != nil {
			l.logger.Error("get submission for finalize", "submission_id", subID, "error", err)
			continue
		}
		if sub == nil || sub.State.IsTerminal() {
			continue
		}

		// Load step instances instead of tasks.
		steps, err := l.cache.listStepsBySubmission(ctx, l.store, subID)
		if err != nil {
			l.logger.Error("list steps for finalize", "submission_id", subID, "error", err)
			continue
		}

		allTerminal := true
		anyFailed := false
		anyActive := false

		for _, si := range steps {
			if !si.State.IsTerminal() {
				allTerminal = false
				if si.State != model.StepStateWaiting {
					anyActive = true
				}
			}
			if si.State == model.StepStateFailed {
				anyFailed = true
			}
		}

		if allTerminal {
			if anyFailed {
				sub.State = model.SubmissionStateFailed
				sub.Error = l.buildSubmissionError(ctx, steps)
			} else {
				sub.State = model.SubmissionStateCompleted

				// Collect workflow outputs from step instance outputs.
				wf, wfErr := l.cache.getWorkflow(ctx, l.store, sub.WorkflowID)
				if wfErr != nil {
					l.logger.Error("get workflow for output collection", "submission_id", subID, "error", wfErr)
				} else if wf != nil {
					stepOutputs := make(map[string]map[string]any)
					for _, si := range steps {
						if si.Outputs != nil {
							stepOutputs[si.StepID] = si.Outputs
						}
					}
					outputs, outErr := l.collectWorkflowOutputsFromSteps(wf, stepOutputs, sub.Inputs)
					if outErr != nil {
						l.logger.Error("collect workflow outputs", "submission_id", subID, "error", outErr)
						sub.State = model.SubmissionStateFailed
						sub.Error = &model.SubmissionError{
							Code:    "OUTPUT_COLLECTION_FAILED",
							Message: outErr.Error(),
						}
					} else {
						sub.Outputs = withoutMarks(outputs)
						l.logger.Debug("collected workflow outputs", "submission_id", subID, "outputs", len(outputs))
					}
				}
			}
			now := time.Now().UTC()
			sub.CompletedAt = &now
			if applied, err := l.finalizeSubmissionCAS(ctx, sub); err != nil {
				l.logger.Error("finalize submission", "submission_id", subID, "error", err)
			} else if !applied {
				// Lost the race to a concurrent terminal write (e.g. a
				// cancel): leave the winning state alone.
				l.logger.Info("finalize skipped: submission already terminal", "submission_id", subID)
			} else {
				l.logger.Info("submission finalized", "submission_id", subID, "state", sub.State)
			}
		} else if (anyActive || anyFailed) && sub.State == model.SubmissionStatePending {
			// A submission whose server-side workspace pre-staging is still in
			// flight must not become RUNNING yet: dispatchReady already defers
			// its READY steps until PrestageCompletedAt is set (see the
			// mirrored gate there), so activating it here would just leave it
			// RUNNING with zero tasks until pre-staging catches up — and if
			// prestageWorkspaceInputs only ever revisited PENDING submissions,
			// it would never catch up at all (#269). Leaving it PENDING keeps
			// it in prestageWorkspaceInputs' PENDING scan; once pre-staging
			// completes (or exhausts its retries and FAILs the submission),
			// this branch activates it normally on a later tick.
			if l.wsStager != nil && sub.PrestageStartedAt != nil && sub.PrestageCompletedAt == nil {
				continue
			}
			if applied, err := l.activateSubmissionCAS(ctx, sub.ID); err != nil {
				l.logger.Error("activate submission", "submission_id", subID, "error", err)
			} else if applied {
				l.logger.Info("submission running", "submission_id", subID)
			}
		}
	}

	return nil
}

// buildSubmissionError constructs a SubmissionError from the first failed step
// and its associated failed task (if any), including exit code and stderr snippet.
func (l *Loop) buildSubmissionError(ctx context.Context, steps []*model.StepInstance) *model.SubmissionError {
	// Find the first failed step instance.
	var failedStep *model.StepInstance
	for _, si := range steps {
		if si.State == model.StepStateFailed {
			failedStep = si
			break
		}
	}
	if failedStep == nil {
		return &model.SubmissionError{
			Code:    "STEP_FAILED",
			Message: "one or more steps failed",
		}
	}

	// Check if this step failed due to an unsupported requirement.
	if reason, ok := l.unsupportedSteps[failedStep.ID]; ok {
		delete(l.unsupportedSteps, failedStep.ID)
		return &model.SubmissionError{
			Code:    string(model.ErrUnsupportedRequirement),
			Message: reason,
			Context: &model.SubmissionErrDetail{StepID: failedStep.StepID},
		}
	}

	subErr := &model.SubmissionError{
		Code:    "STEP_FAILED",
		Message: fmt.Sprintf("step '%s' failed", failedStep.StepID),
		Context: &model.SubmissionErrDetail{
			StepID: failedStep.StepID,
		},
	}

	// Prefer the step instance's own diagnostic (set at dispatch/evaluation
	// failure time, e.g. a scatter shape error or a pickValue resolution
	// failure) — it is more specific than the generic "step failed" message
	// and, unlike task-level errors below, is the only diagnostic available
	// when the step never got as far as creating a task.
	if failedStep.Error != "" {
		subErr.Message = fmt.Sprintf("step '%s' failed: %s", failedStep.StepID, failedStep.Error)
	}

	// Look for a failed task under this step to get exit code and stderr.
	tasks, err := l.store.ListTasksByStepInstance(ctx, failedStep.ID)
	if err != nil {
		return subErr
	}

	for _, task := range tasks {
		if task.State == model.TaskStateFailed {
			subErr.Code = "TASK_FAILED"
			subErr.Context.TaskID = task.ID
			subErr.Context.ExitCode = task.ExitCode

			// Include a stderr snippet for the submission error. Keep the
			// first line (the executor's own message) and the end, where
			// tracebacks put the actual error.
			if stderr := stderrSnippet(task.Stderr, maxSubmissionStderr); stderr != "" {
				subErr.Context.Stderr = stderr
			}

			// A non-empty StepInstance.Error (set above) is more specific than
			// this generic task-derived message — keep it as Message and let
			// the task only enrich Context (exit code, stderr). See #205.
			if failedStep.Error == "" {
				subErr.Message = fmt.Sprintf("step '%s' task failed", failedStep.StepID)
				if task.ExitCode != nil {
					subErr.Message = fmt.Sprintf("step '%s' task failed with exit code %d", failedStep.StepID, *task.ExitCode)
				}
			}
			break
		}
	}

	return subErr
}

// markRetries transitions FAILED tasks with remaining retries to RETRYING.
func (l *Loop) markRetries(ctx context.Context, affected map[string]bool) error {
	failed, err := l.store.GetTasksByState(ctx, model.TaskStateFailed)
	if err != nil {
		return err
	}

	for _, task := range failed {
		if task.RetryCount >= task.MaxRetries {
			continue
		}
		// A service task is never retried, whatever its MaxRetries (a row
		// from an older server, or edited by hand).
		if isServiceTask(task) {
			continue
		}
		// CAS write: only flip FAILED→RETRYING while the task is still FAILED
		// — a concurrent cancel may have SKIPPED it since the list above was
		// taken, and a retry must not resurrect a terminal task.
		applied, err := l.store.CASTaskState(ctx, task.ID, model.TaskStateFailed, model.TaskStateRetrying)
		if err != nil {
			l.logger.Error("mark retrying", "task_id", task.ID, "error", err)
			continue
		}
		if !applied {
			l.logger.Info("retry skipped: task no longer FAILED", "task_id", task.ID)
			continue
		}
		l.logger.Info("task marked for retry", "task_id", task.ID, "retry_count", task.RetryCount, "max_retries", task.MaxRetries)
		l.metrics.IncTaskRetry(task, l.workflowNameForTask(ctx, task))
		affected[task.SubmissionID] = true
	}

	return nil
}

// collectWorkflowOutputsFromSteps gathers workflow outputs from step instance outputs.
func (l *Loop) collectWorkflowOutputsFromSteps(wf *model.Workflow, stepOutputs map[string]map[string]any, submissionInputs map[string]any) (map[string]any, error) {
	mergedInputs := MergeWorkflowInputDefaults(wf, submissionInputs)
	return cwloutput.CollectWorkflowOutputs(wf.Outputs, mergedInputs, stepOutputs)
}

// findStep returns the Step with the given ID from the workflow, or nil.
func findStep(wf *model.Workflow, stepID string) *model.Step {
	for i := range wf.Steps {
		if wf.Steps[i].ID == stepID {
			return &wf.Steps[i]
		}
	}
	return nil
}

// populateToolAndJob extracts the full CWL tool definition from the workflow's
// RawCWL and resolves inputs for the task. This enables workers to build the
// full command line with inputBindings, requirements, etc.
func (l *Loop) populateToolAndJob(task *model.Task, step *model.Step, wf *model.Workflow, submissionInputs map[string]any, tasksByStepID map[string]*model.Task, files *serverfs.Policy) error {
	if wf.RawCWL == "" {
		return fmt.Errorf("workflow has no RawCWL")
	}

	// Use the parser to get proper CWL objects with inputBindings, etc.
	p := parser.New(l.logger)
	graphDoc, err := p.ParseGraph([]byte(wf.RawCWL))
	if err != nil {
		return fmt.Errorf("parse RawCWL: %w", err)
	}

	// Find the tool for this step.
	// ToolRef already has the # prefix stripped by the parser.
	// Use it directly as the lookup key - the parser stores tools with consistent IDs.
	var toolID string
	if step.ToolRef != "" {
		toolID = step.ToolRef
	} else if step.ToolInline != nil {
		toolID = step.ToolInline.ID
	}

	// Look up tool in the parsed graph.
	var tool map[string]any
	var runtimeHints *model.RuntimeHints

	// Check CommandLineTools
	for id, clt := range graphDoc.Tools {
		normalizedID := strings.TrimPrefix(id, "#")
		if normalizedID == toolID || id == toolID {
			// Convert cwl.CommandLineTool to map[string]any via JSON.
			var err error
			tool, err = toolmerge.StructToToolMap(clt)
			if err != nil {
				return err
			}
			runtimeHints = extractRuntimeHintsFromCWLTool(clt)
			// The fetch datasets of the tool as registered (before any
			// merge), after its other datasets; dispatchStep requires the
			// final merged tool to declare exactly these.
			fetch, err := parser.FetchDatasetsFromDocument(clt.Hints, clt.Requirements)
			if err != nil {
				return fmt.Errorf("tool %s: %w", toolID, err)
			}
			runtimeHints.RequiredDatasets = append(runtimeHints.RequiredDatasets, fetch...)
			// A workflow registered by a server that did not know
			// gowe:Execution.labels has stored step hints without them:
			// running it would drop the requirement.
			if err := staleLabelsError(graphDoc, step, toolID); err != nil {
				return err
			}
			break
		}
	}

	// Check ExpressionTools if not found
	if tool == nil {
		for id, et := range graphDoc.ExpressionTools {
			normalizedID := strings.TrimPrefix(id, "#")
			if normalizedID == toolID || id == toolID {
				data, err := json.Marshal(et)
				if err != nil {
					return fmt.Errorf("marshal expression tool: %w", err)
				}
				if err := json.Unmarshal(data, &tool); err != nil {
					return fmt.Errorf("unmarshal expression tool: %w", err)
				}
				break
			}
		}
	}

	// Check SubWorkflows if not found
	if tool == nil {
		for id := range graphDoc.SubWorkflows {
			normalizedID := strings.TrimPrefix(id, "#")
			if normalizedID == toolID || id == toolID {
				// Mark as sub-workflow so submitTask can detect it.
				tool = subWorkflowMarker(normalizedID)
				break
			}
		}
	}

	if tool == nil {
		return fmt.Errorf("tool %q not found in parsed workflow", toolID)
	}

	// Build stepOutputs from completed upstream tasks.
	stepOutputs := make(map[string]map[string]any)
	for stepID, t := range tasksByStepID {
		if t.State == model.TaskStateSuccess && t.Outputs != nil {
			stepOutputs[stepID] = t.Outputs
		}
	}

	// Convert model.StepInput to stepinput.InputDef and resolve using shared logic.
	inputs := make([]stepinput.InputDef, len(step.In))
	for i, si := range step.In {
		inputs[i] = stepinput.InputDefFromModel(
			si.ID,
			si.Sources,
			si.Source,
			si.Default,
			si.ValueFrom,
			si.LoadContents,
			si.LinkMerge,
			si.PickValue,
		)
	}

	// Use shared resolution logic (handles defaults, multiple sources, valueFrom).
	// For scatter steps, skip ALL valueFrom — it must be applied per-iteration
	// AFTER scatter splits the array (CWL v1.2 spec). Non-scattered inputs with
	// valueFrom may reference scattered variables, so they need per-iteration eval too.
	// A File whose loadContents the server cannot apply is marked
	// (loadcontents.UnavailableKey): an expression evaluated here that reads
	// its contents fails the step; a worker task loads them itself, and a
	// child submission applies loadContents again (contents.go).
	opts := stepinput.Options{Files: files,
		LiteralDir: func() (string, error) { return serverfs.LiteralDir(task.SubmissionID) }}
	if len(step.Scatter) > 0 {
		opts.SkipAllValueFrom = true
	}
	job, err := stepinput.ResolveInputs(inputs, submissionInputs, stepOutputs, opts)
	if err != nil {
		return fmt.Errorf("resolve job inputs: %w", err)
	}

	// Merge workflow-level and step-level requirements into the tool.
	// CWL spec priority: job requirements > tool requirements > step requirements > workflow requirements.
	toolmerge.MergeRequirementsIntoTool(tool, graphDoc.Workflow, step.ID)

	// Merge cwl:requirements from the job input document (highest priority),
	// never into a service's tool (see jobRequirements).
	if jobReqs := jobRequirements(step, submissionInputs); len(jobReqs) > 0 {
		toolmerge.MergeJobRequirementsIntoTool(tool, jobReqs)
	}

	task.Tool = tool
	task.Job = job
	task.RuntimeHints = runtimeHints

	// Refresh runtime hints after requirement merge (picks up inherited Docker, etc.).
	if merged := extractRuntimeHints(tool); merged != nil {
		if runtimeHints != nil {
			// Preserve existing hints, overlay merged ones.
			if merged.DockerImage != "" {
				runtimeHints.DockerImage = merged.DockerImage
			}
			if len(merged.ExpressionLib) > 0 {
				runtimeHints.ExpressionLib = merged.ExpressionLib
			}
		} else {
			runtimeHints = merged
		}
		task.RuntimeHints = runtimeHints
	}

	// Add namespaces from the graph document for format resolution.
	if len(graphDoc.Namespaces) > 0 {
		if task.RuntimeHints == nil {
			task.RuntimeHints = &model.RuntimeHints{}
		}
		task.RuntimeHints.Namespaces = graphDoc.Namespaces
	}

	// Stamp the server's --input-validation mode (#273) so the executing
	// worker (or synchronous local/docker/apptainer executor) applies the
	// same policy without a worker-side flag. Empty (an old server, or a
	// server started with the code default) is interpreted as warn
	// downstream — see validate.Mode.Effective. Every scatter-combination
	// Task built from this StepInstance's tmpTask (createTaskFromStep)
	// shares this same RuntimeHints pointer, so they all inherit it.
	if task.RuntimeHints == nil {
		task.RuntimeHints = &model.RuntimeHints{}
	}
	task.RuntimeHints.InputValidation = string(l.inputValidation)

	// Stamp the content digest of the FINAL post-merge tool (the map the worker
	// parses, so it is authoritative). applyTokenGrant re-derives it at
	// attach time; this makes it visible on every task with a tool.
	if h, herr := toolhash.Digest(tool); herr == nil {
		task.RuntimeHints.ToolHash = h
	}

	return nil
}

// staleLabelsError returns an error when the registered text declares
// gowe:Execution.labels for step (on the step or on the tool it runs) that
// the stored step hints lack or state differently: the workflow was
// registered by a server that did not know the key, and must be registered
// again.
func staleLabelsError(graph *cwl.GraphDocument, step *model.Step, toolID string) error {
	declared, has, err := parser.RegisteredStepLabels(graph, step.ID, toolID)
	if err != nil {
		return fmt.Errorf("step %s: %w", step.ID, err)
	}
	if !has {
		return nil
	}
	stored := ""
	if step.Hints != nil {
		stored = step.Hints.Labels
	}
	if declared == stored {
		return nil
	}
	return fmt.Errorf("step %s: the workflow's text declares gowe:Execution.labels [%s] but its stored hints have [%s]: "+
		"it was registered by a server that did not know labels; register the workflow again (the same text stores a new "+
		"workflow with the labels) and submit again against the new workflow (by name, or by its new id)", step.ID, declared, stored)
}

// jobRequirements returns the job's cwl:requirements (from inputs) that are
// merged into the tool step runs: none for a service step (gowe:Service in
// the step's hints), whose image and environment are fixed by its
// registration (the submission handlers refuse cwl:requirements for a
// service workflow; this is defence in depth). populateToolAndJob and
// inheritedHint both use it, so the tool that runs and the digest explained
// for an unblessed request are the same.
func jobRequirements(step *model.Step, inputs map[string]any) []any {
	if step != nil && step.Hints != nil && step.Hints.Service != nil {
		return nil
	}
	reqs, _ := inputs["cwl:requirements"].([]any)
	return reqs
}

// extractRuntimeHints extracts expression library and other hints from a tool (map form).
func extractRuntimeHints(tool map[string]any) *model.RuntimeHints {
	hints := &model.RuntimeHints{}

	// Check requirements for InlineJavascriptRequirement.
	if reqs, ok := tool["requirements"].(map[string]any); ok {
		if ijsReq, ok := reqs["InlineJavascriptRequirement"].(map[string]any); ok {
			if lib, ok := ijsReq["expressionLib"].([]any); ok {
				for _, item := range lib {
					if s, ok := item.(string); ok {
						hints.ExpressionLib = append(hints.ExpressionLib, s)
					}
				}
			}
		}

		// Extract DockerRequirement.
		if dockerReq, ok := reqs["DockerRequirement"].(map[string]any); ok {
			if pull, ok := dockerReq["dockerPull"].(string); ok {
				hints.DockerImage = pull
			}
		}

	}

	// Also check hints section.
	if toolHints, ok := tool["hints"].(map[string]any); ok {
		if dockerReq, ok := toolHints["DockerRequirement"].(map[string]any); ok {
			if hints.DockerImage == "" {
				if pull, ok := dockerReq["dockerPull"].(string); ok {
					hints.DockerImage = pull
				}
			}
		}
	}

	// Extract gowe:ResourceData from both requirements and hints.
	for _, section := range []string{"requirements", "hints"} {
		var m map[string]any
		if section == "requirements" {
			m, _ = tool["requirements"].(map[string]any)
		} else {
			m, _ = tool["hints"].(map[string]any)
		}
		if m == nil {
			continue
		}
		if rd, ok := m["gowe:ResourceData"].(map[string]any); ok {
			if datasets, ok := rd["datasets"].([]any); ok {
				for _, d := range datasets {
					dm, _ := d.(map[string]any)
					if dm == nil || parser.IsFetchDatasetEntry(dm) { // a fetch dataset: dispatchStep, never a cache dataset
						continue
					}
					hints.RequiredDatasets = append(hints.RequiredDatasets, model.DatasetRequirement{
						ID:     stringFromAny(dm["id"]),
						Path:   stringFromAny(dm["path"]),
						Size:   stringFromAny(dm["size"]),
						Mode:   stringFromAny(dm["mode"]),
						Source: stringFromAny(dm["source"]),
					})
				}
			}
			break
		}
	}

	return hints
}

// stringFromAny converts any value to string (helper for map field extraction).
func stringFromAny(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// extractRuntimeHintsFromCWLTool extracts runtime hints from a parsed CWL CommandLineTool.
func extractRuntimeHintsFromCWLTool(tool *cwl.CommandLineTool) *model.RuntimeHints {
	hints := &model.RuntimeHints{}

	// Check requirements map.
	if tool.Requirements != nil {
		// InlineJavascriptRequirement
		if ijsReq, ok := tool.Requirements["InlineJavascriptRequirement"].(map[string]any); ok {
			if lib, ok := ijsReq["expressionLib"].([]any); ok {
				for _, item := range lib {
					if s, ok := item.(string); ok {
						hints.ExpressionLib = append(hints.ExpressionLib, s)
					}
				}
			}
		}

		// DockerRequirement
		if dockerReq, ok := tool.Requirements["DockerRequirement"].(map[string]any); ok {
			if pull, ok := dockerReq["dockerPull"].(string); ok {
				hints.DockerImage = pull
			}
		}

	}

	// Check hints map.
	if tool.Hints != nil {
		if dockerReq, ok := tool.Hints["DockerRequirement"].(map[string]any); ok {
			if hints.DockerImage == "" {
				if pull, ok := dockerReq["dockerPull"].(string); ok {
					hints.DockerImage = pull
				}
			}
		}
	}

	// Extract gowe:ResourceData from requirements and hints.
	for _, m := range []map[string]any{tool.Requirements, tool.Hints} {
		if m == nil {
			continue
		}
		if rd, ok := m["gowe:ResourceData"].(map[string]any); ok {
			if datasets, ok := rd["datasets"].([]any); ok {
				for _, d := range datasets {
					dm, _ := d.(map[string]any)
					if dm == nil || parser.IsFetchDatasetEntry(dm) { // a fetch dataset: dispatchStep, never a cache dataset
						continue
					}
					hints.RequiredDatasets = append(hints.RequiredDatasets, model.DatasetRequirement{
						ID:     stringFromAny(dm["id"]),
						Path:   stringFromAny(dm["path"]),
						Size:   stringFromAny(dm["size"]),
						Mode:   stringFromAny(dm["mode"]),
						Source: stringFromAny(dm["source"]),
					})
				}
			}
			break
		}
	}

	return hints
}

// hasInplaceUpdateReq checks if a tool map has InplaceUpdateRequirement enabled.
func hasInplaceUpdateReq(tool map[string]any) bool {
	if tool == nil {
		return false
	}
	reqs, ok := tool["requirements"].(map[string]any)
	if !ok {
		return false
	}
	iur, ok := reqs["InplaceUpdateRequirement"].(map[string]any)
	if !ok {
		return false
	}
	enabled, _ := iur["inplaceUpdate"].(bool)
	return enabled
}

// isExpressionTool checks if a tool map represents a CWL ExpressionTool.
// mergeExpressionToolInputDefaults mirrors exprtool.Execute's own default-
// merge step (defaults fill inputs not provided; an explicit null on an
// Any-typed input with a default keeps that default, per the CWL spec) so
// #273's tool-level validation can run against the values the tool will
// actually see, without exprtool needing to export this — Execute itself
// re-merges from the raw inputs right after this function's caller uses the
// result only for validation.
func mergeExpressionToolInputDefaults(tool *cwl.ExpressionTool, inputs map[string]any) map[string]any {
	merged := make(map[string]any, len(tool.Inputs)+len(inputs))
	for inputID, inputDef := range tool.Inputs {
		if inputDef.Default != nil {
			merged[inputID] = inputDef.Default
		}
	}
	for inputID, val := range inputs {
		if val == nil {
			if inputDef, ok := tool.Inputs[inputID]; ok {
				if inputDef.Type == "Any" && inputDef.Default != nil {
					continue
				}
			}
		}
		merged[inputID] = val
	}
	return merged
}

func isExpressionTool(tool map[string]any) bool {
	if tool == nil {
		return false
	}
	class, ok := tool["class"].(string)
	return ok && class == "ExpressionTool"
}

// executeExpressionTool executes an ExpressionTool directly in the scheduler.
// ExpressionTools evaluate JavaScript expressions and don't need external execution.
// materializeExpressionOutputs writes the file/directory literals of an
// ExpressionTool's outputs into a fresh directory (named by pattern, one per
// call) below the submission tree's expression output root. A failure fails
// the step; what was written is removed. Metadata of an existing file is
// computed only for a file files allows, and its checksum only within the
// server's limits and never below a reference directory.
func (l *Loop) materializeExpressionOutputs(ctx context.Context, sub *model.Submission, outputs map[string]any, pattern string, files *serverfs.Policy) (map[string]any, error) {
	tmpDir, err := l.exprOutputDir(ctx, sub, pattern)
	if err != nil {
		l.logger.Warn("expression tool output directory", "submission_id", sub.ID, "error", err)
		return nil, errors.New("materialize outputs: cannot create output directory")
	}
	// Metadata work is bounded per result, reference data is never hashed
	// and a listed file is linked, never copied.
	materialized, err := fileliteral.MaterializeOutputsLimited(outputs, tmpDir, files, fileliteral.ServerLimits(l.referenceDirs))
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("materialize outputs: %w", err)
	}
	return materialized, nil
}

// loadContents reads only the files allowed by files (serverFilePolicy).
// marked is stepContents.marked: the job may hold Files whose contents
// are not available to the server.
func (l *Loop) executeExpressionTool(task *model.Task, files *serverfs.Policy, lister *cwltool.Lister, marked bool) (map[string]any, error) {
	// Convert task.Tool map back to cwl.ExpressionTool.
	data, err := json.Marshal(task.Tool)
	if err != nil {
		return nil, fmt.Errorf("marshal tool: %w", err)
	}
	var tool cwl.ExpressionTool
	if err := json.Unmarshal(data, &tool); err != nil {
		return nil, fmt.Errorf("unmarshal expression tool: %w", err)
	}

	// Populate directory listings for inputs with loadListing before evaluation.
	// ExpressionTools need listings populated just like CommandLineTools.
	// Listings read only directories files allows, within serverListing's
	// limits; anything else fails the step.
	if err := cwltool.PopulateDirectoryListingsWith(tool.Inputs, tool.Requirements, task.Job, lister); err != nil {
		return nil, fmt.Errorf("load listing: %w", err)
	}

	// Validate inputs AFTER defaults are merged (#273): a null/missing value
	// backed by a declared default must not be flagged. exprtool.Execute
	// below re-merges from the raw task.Job itself (idempotent — merging
	// already-present keys is a no-op), so this does not change what
	// actually runs.
	mergedForValidation := mergeExpressionToolInputDefaults(&tool, task.Job)
	if err := validate.ExpressionToolInputs(&tool, mergedForValidation, l.inputValidation, l.logger); err != nil {
		return nil, err
	}

	// Get expression library from RuntimeHints.
	var expressionLib []string
	var cwlDir string
	if task.RuntimeHints != nil {
		expressionLib = task.RuntimeHints.ExpressionLib
		cwlDir = task.RuntimeHints.CWLDir
	}

	// Also extract from the tool itself if not in RuntimeHints.
	if len(expressionLib) == 0 {
		expressionLib = extractExpressionLibFromTool(task.Tool)
	}

	// Execute using the shared exprtool package.
	return exprtool.Execute(&tool, task.Job, exprtool.ExecuteOptions{
		ExpressionLib: expressionLib,
		CWLDir:        cwlDir,
		Files:         files,
		Unavailable:   marked,
	})
}

// extractExpressionLibFromTool extracts expressionLib from a tool's requirements.
func extractExpressionLibFromTool(tool map[string]any) []string {
	if tool == nil {
		return nil
	}
	reqs, ok := tool["requirements"].(map[string]any)
	if !ok {
		return nil
	}
	ijsReq, ok := reqs["InlineJavascriptRequirement"].(map[string]any)
	if !ok {
		return nil
	}
	lib, ok := ijsReq["expressionLib"].([]any)
	if !ok {
		return nil
	}
	var result []string
	for _, item := range lib {
		if s, ok := item.(string); ok {
			result = append(result, s)
		}
	}
	return result
}
