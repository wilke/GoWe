# GoWe Specification

> **Status**: Living specification · **Version**: draft-9 (2026-08-26)
> **Applies to**: GoWe server, worker, CLI, and `cwl-runner`
> **Companion documents**: [`docs/adr/`](docs/adr/) (why), [`docs/cwl-hints.md`](docs/cwl-hints.md)
> (hint reference), [`docs/GoWe-Vocabulary.md`](docs/GoWe-Vocabulary.md) (concepts),
> [`CONFORMANCE.md`](CONFORMANCE.md) (CWL conformance)

This document is the normative reference for how GoWe interprets workflows and executes
them. It consolidates the vocabulary, the CWL hint extensions, the execution model, and the
worker/API contracts into one place. Where this specification and prose docs disagree, this
document governs; where this document and the running code disagree, that is a bug in one of
them — file it.

---

## 1. Conformance language

The key words **MUST**, **MUST NOT**, **SHOULD**, **SHOULD NOT**, and **MAY** are used as
defined in RFC 2119. They apply to GoWe implementations (server, worker, runner), not to
workflow authors, except where a statement is explicitly about a valid workflow document.

---

## 2. Scope

GoWe is a workflow engine that:

- accepts workflows and tools written in **CWL v1.2** (§4);
- runs them through a **three-level execution model** (§6) driven by a **tick-based
  scheduler** (§7);
- dispatches concrete work to **five interchangeable executor backends** (§8);
- distributes work to remote machines through a **pull-based worker protocol** (§9);
- persists all state in an embedded **SQLite** store (default) or in **PostgreSQL** 16+, with a
  single connection on both (§11), and exposes an **HTTP API** (§12).

Out of scope for this document: the internal CWL expression engine, the BV-BRC JSON-RPC wire
format (see [`docs/BVBRC-API.md`](docs/BVBRC-API.md)), and the web UI.

---

## 3. Terminology (normative)

These terms are normative. Code, docs, and API responses MUST use them consistently.

| Term | Definition |
|------|------------|
| **Workflow** | A declarative DAG of Steps with typed Inputs and Outputs. CWL `class: Workflow`. Describes *what* to compute, never *how* or *where*. |
| **Tool** | A reusable single operation. CWL `class: CommandLineTool` or `ExpressionTool`. The unit of reuse. |
| **Step** | One node in a Workflow's DAG; binds a Tool (or sub-Workflow) to input sources. Not executable alone. |
| **Submission** (a.k.a. **Run**) | One execution of a Workflow with concrete input values. Top-level tracking entity. |
| **StepInstance** | One runtime instance of a Step within a Submission. A scatter Step yields **one** StepInstance owning N Tasks (§7.2). |
| **Task** | A concrete, schedulable unit of work bound to resolved inputs and assigned to an Executor. |
| **Executor** | A pluggable backend that knows *how* to run a Task in one environment. |
| **Scheduler** | The engine loop that advances the model, resolves dependencies, dispatches, retries, and finalizes. |
| **Worker** | A remote process that pulls Tasks from the server and executes them. |

Disambiguation: "job" (BV-BRC) ≈ **Task**; "job" (AWE) ≈ **Submission**; "pipeline" is an
informal synonym for **Workflow**. Code and docs MUST use the normative term.

---

## 4. Workflow definition

Rationale for adopting CWL as the sole definition format:
[ADR-0001](docs/adr/0001-adopt-cwl-v1.2-as-workflow-definition-format.md).

### 4.1 Format

A workflow or tool definition MUST be a CWL v1.2 YAML or JSON document. GoWe supports:

- `class: Workflow`, `class: CommandLineTool`, `class: ExpressionTool`;
- `$graph` bundles (resolved by the bundler);
- typed inputs/outputs (`File`, `Directory`, `string`, `int`, `long`, `float`, `double`,
  `boolean`, records, arrays, enums, and `null`/optional unions);
- `scatter` with `scatterMethod` ∈ {`dotproduct`, `flat_crossproduct`, `nested_crossproduct`};
- conditional steps via `when` (v1.2);
- standard requirements/hints including `DockerRequirement`, `ResourceRequirement`,
  `InlineJavascriptRequirement`, `InitialWorkDirRequirement`, `EnvVarRequirement`,
  `SecondaryFiles`, and `loadContents`.

`ResourceRequirement` (`coresMin`/`cores`, `ramMin`, literal or expression) is evaluated by the
scheduler at dispatch against the task's job, using the same rules as the worker, and recorded in the
task's runtime hints (`cores`, `ram_mb`). Workers report their effective CPU and memory capacity at
registration, and checkout never hands a task to a worker whose reported capacity is smaller; a worker
that reported nothing is not fit-checked. A step no online worker in its effective group (tool hint, step
hint, submission `--group`) can fit is refused by the dispatch preflight with a capacity reason, per scatter
iteration; a task queued while its group was offline is reported by stuck-task detection (ADR-0013).

### 4.2 Portability requirement

A conforming workflow MUST remain valid CWL that other engines can parse. All GoWe-specific
metadata MUST be expressed as namespaced hints (§5) so that engines which do not understand
them ignore them rather than failing.

### 4.3 Conformance

GoWe tracks the upstream CWL v1.2 conformance suite (378 tests). Supported execution modes
and their current pass rates are recorded in [`docs/Execution-Modes.md`](docs/Execution-Modes.md)
and [`CONFORMANCE.md`](CONFORMANCE.md). Known deviations (e.g. Apptainer network isolation,
test 227) MUST be documented there.

---

## 5. GoWe hint extensions (normative)

All extensions live under the namespace:

```yaml
$namespaces:
  gowe: https://github.com/wilke/GoWe#
```

Extensions MUST be placed in `hints` unless noted. Rationale: [ADR-0002](docs/adr/0002-extend-cwl-via-namespaced-hints.md).

### 5.1 `gowe:Execution`

Controls placement of a Tool/Step. Recognized **only in `hints`**. A legacy `goweHint`
alias is accepted for backward compatibility; new documents SHOULD use `gowe:Execution`.

| Field | Type | Meaning |
|-------|------|---------|
| `executor` | string | Backend: `local`, `worker`, or `bvbrc`. `container` is not a routing value. |
| `worker_group` | string | Target worker group (e.g. `esmfold`, `gpu`). |
| `labels` | list of `key=value` | Worker labels the tasks require (all of them; ≤ 6, `[a-z0-9][a-z0-9._-]{0,62}` key and value, `host` and `gowe*` keys reserved). Tool or CommandLineTool step only (the step's list replaces the tool's); refused on workflows, sub-workflow / ExpressionTool steps, services and with an executor other than `worker`/`container`. The step runs on the worker executor, skips the preflight and waits QUEUED for a worker with the labels (never failed as stuck). |
| `bvbrc_app_id` | string | BV-BRC application id; implies `executor: bvbrc`. |
| `docker_image` | string | Container image override. Takes priority over `DockerRequirement.dockerPull`. Feeds both Docker and Apptainer (§8.3). |
| `gpu` | boolean | Request GPU passthrough. |
| `gpu_memory` | integer (MiB) or string (`24GiB`, `512MiB`) | GPU memory a `gowe:Service` tool declares per GPU; implies one GPU when no count is stated. Valid only on a service tool (400 otherwise). Placement by memory needs a `--gpu-share` worker and a server of the same release. |
| `inject_bvbrc_token` | boolean | Request that the caller's BV-BRC token (`BVBRC_TOKEN`/`KB_AUTH_TOKEN`) be injected into the tool's environment. Honoured **only** when declared in the **tool document's `hints`** (a step cannot request it; under `requirements` it is a registration error), **and** an administrator has blessed that exact tool content (§13.5, `docs/security/tool-blessing.md`), **and** the task runs on the worker executor. |

### 5.2 `gowe:ResourceData`

Declares large reference datasets a Tool depends on. Accepted in `hints` or `requirements`.
Rationale: [ADR-0008](docs/adr/0008-dataset-affinity-and-staging-modes.md).

```yaml
gowe:ResourceData:
  datasets:
    - id: alphafold        # MUST match a worker-advertised dataset id
      path: /local_databases/alphafold
      size: 2TB            # informational
      mode: prestage       # prestage | cache (default: cache)
      source: shock://...  # optional; reserved for on-demand caching
```

| `mode` | Scheduler behavior |
|--------|--------------------|
| `prestage` | Task MUST be dispatched only to a worker advertising this dataset id; it waits otherwise. |
| `cache` | Task SHOULD prefer such a worker but MAY run elsewhere. |

A dataset entry without an `id` MUST be ignored. An unknown/empty `mode` MUST default to
`cache`.

### 5.3 `DockerRequirement` (standard CWL, extended resolution)

`DockerRequirement.dockerPull` is honored when present. GoWe resolves the image value by
pattern:

| Value | Resolution |
|-------|------------|
| ends with `.sif` (relative) | local Apptainer image, resolved against `--image-dir` |
| absolute `.sif` path | used as-is |
| `shock://<host>/node/<uuid>` | a Shock node, pinned by `gowe:Image` (below) |
| anything else | pulled as `docker://<value>` |

If both `gowe:Execution.docker_image` and `DockerRequirement.dockerPull` are set, the
former wins.

No image reference may contain `://`, start with `-` or contain white space or control
characters (`runtimearg.Image`, at registration and before launch), except a Shock
`dockerPull`: exactly `shock://<host>/node/<uuid>` (lower-case scheme, host required and
normalised, lower-case UUID, nothing else), with the tool's `gowe:Image: {sha256,
size_bytes}` (strict keys, `size_bytes` 1 to 2^53; read from the tool document only). It
must be the tool's only image (no other `dockerPull`, no `dockerImageId`, no
`gowe:Execution.docker_image`) and cannot request token injection. Registration refuses any
violation (400) in every CommandLineTool of the document, sub-workflows at any depth
included, and refuses `gowe:Image` or a Shock `dockerPull` on a workflow, a step or an
ExpressionTool at any depth; submission refuses a job `cwl:requirements` entry of class
`gowe:Image` (400, REST and UI). The scheduler re-derives `RuntimeHints.Image` from the final
merged tool at dispatch and fails the step on any inconsistency (the backstop). Such a task runs only on the `worker`
executor and is checked out only by a worker that registered `artifact_fetch: true` with the
image's host in `shock_hosts` (§8.3). No released worker registers that capability yet: the
task waits `QUEUED`. See [docs/cwl-hints.md](docs/cwl-hints.md#goweimage--container-image-stored-in-shock).

A tool MAY also declare up to 8 fetch datasets: `gowe:ResourceData` entries with `mode:
fetch` (strict keys `id, mode, source, sha256, size_bytes, format, path, image_src`;
`source` a Shock reference by the rules above, `format` exactly `squashfs`, `path` strictly
below a reserved root, `/models` for now). The tool's Shock image and all its fetch datasets
MUST name one Shock host, the tool MUST have a container, and the same placement rules as for
`gowe:Image` apply (tool document only). At registration (create and replace) a near-miss key
spelling holding a fetch entry and an entry with a fetch-only key and another `mode` are also
refused; a stored workflow is not re-checked for them at submission.
Submission refuses a job `gowe:ResourceData` with a fetch entry, or for a workflow whose
tools have one (400); a service identity's service with a fetch dataset follows the storage
credential rule below. The
scheduler re-derives the entries from the final merged tool, requires them equal to the
registered tool's, appends them to `RuntimeHints.RequiredDatasets` and sets
`RuntimeHints.ArtifactHost` and `NeedsSquashFS`; such a task is pinned to the `worker`
executor like a Shock image and checked out only by a worker that also reports `squashfs` in
`artifact_formats` (§8.3), which mounts each read-only at its `path`. See
[docs/cwl-hints.md](docs/cwl-hints.md#fetch-datasets-mode-fetch).

---

## 6. Execution model (normative)

Execution is a three-level hierarchy; each level has its own state machine and illegal
transitions MUST be rejected (`pkg/model`). Rationale: [ADR-0003](docs/adr/0003-three-level-state-hierarchy.md).

```
Submission                       one run of a workflow
  └── StepInstance               one per step
        └── Task                 concrete work unit; scatter ⇒ N (one per combination)
```

### 6.1 Submission states

`PENDING → RUNNING → COMPLETED | FAILED | CANCELLED`

| State | Meaning |
|-------|---------|
| PENDING | Accepted; StepInstances/Tasks being created. |
| RUNNING | At least one StepInstance is active. |
| COMPLETED | All StepInstances terminal and none failed. |
| FAILED | A StepInstance failed with no retries remaining. |
| CANCELLED | Cancelled by the user. |

### 6.2 StepInstance states

`WAITING → READY → DISPATCHED → RUNNING → COMPLETED | FAILED | SKIPPED`

| State | Meaning |
|-------|---------|
| WAITING | Upstream dependencies not yet satisfied. |
| READY | All inputs available; eligible for dispatch. |
| DISPATCHED | Tasks created and submitted to executors. |
| RUNNING | At least one Task running. |
| COMPLETED / FAILED | All Tasks terminal, success/failure aggregated. |
| SKIPPED | `when` evaluated false, **or** the StepInstance was non-terminal when its Submission was cancelled. |

### 6.3 Task states

`PENDING → SCHEDULED → QUEUED → RUNNING → SUCCESS | FAILED | SKIPPED`,
with `FAILED → RETRYING → QUEUED` while retries remain.

| State | Meaning |
|-------|---------|
| PENDING | Created; awaiting input resolution. |
| SCHEDULED | Inputs resolved; scheduler decided it runs. |
| QUEUED | Handed to an executor / awaiting worker checkout. |
| RUNNING | Executing. |
| SUCCESS / FAILED | Terminal outcome. |
| RETRYING | Failed but eligible for retry; re-enters QUEUED. |
| SKIPPED | Conditional skip (`when` false), **or** cancellation of a non-terminal Task when its Submission is cancelled. |

> Worker-bound tasks MAY transition directly `PENDING → QUEUED`, bypassing `SCHEDULED`, so
> they are immediately available for checkout. Sub-workflow proxy tasks (§7.4) are created
> directly in `RUNNING` and never pass through `QUEUED`.

### 6.4 State propagation

State MUST propagate upward only: Task terminality drives StepInstance advancement (§7 phase
4), and StepInstance terminality drives Submission finalization (§7 phase 5).

---

## 7. Scheduler semantics (normative)

The scheduler runs a periodic **tick** (default ~2 s). Each tick MUST execute the following
phases in order; a phase that errors MUST NOT silently skip later ticks. Reference:
`internal/scheduler/loop.go`.

| Phase | Action |
|-------|--------|
| 1 | Advance `WAITING → READY` StepInstances whose dependencies are all met. |
| 1.5 | (Server mode) Pre-stage workspace inputs for PENDING submissions. |
| 2 | Dispatch `READY` StepInstances: resolve inputs, create Tasks, submit to executors. |
| 2.5 | Re-submit `RETRYING` tasks. |
| 3 | Poll `QUEUED`/`RUNNING` tasks on async executors for status; advance sub-workflow proxy tasks from their child submission's state (§7.4). |
| 3.5 | Detect stuck `QUEUED` worker tasks (progress-based) and recover them. |
| 4 | Advance `DISPATCHED`/`RUNNING` StepInstances when all their Tasks are terminal. |
| 5 | Finalize submissions whose StepInstances are all terminal. |
| 5.5 | (Server mode) Post-stage outputs to the workspace for completed submissions. |
| 6 | Transition newly `FAILED` tasks to `RETRYING` while attempts remain. |

### 7.1 Dependency resolution

A StepInstance MUST NOT advance out of `WAITING` until every input source it references
(workflow inputs or upstream step outputs) is available. Resolution operates at the
StepInstance level.

### 7.2 Scatter

A scatter Step over a CommandLineTool or sub-workflow expands into exactly **one**
StepInstance owning **N Tasks** — one per scatter combination according to its
`scatterMethod` — each Task carrying its combination's `ScatterIndex`. At dispatch the
StepInstance records `ScatterCount`, and — while Tasks remain in flight —
`ScatterMethod` and (for `nested_crossproduct`) `ScatterDims`. Scatter over an
ExpressionTool is executed inline by the scheduler and produces no Task rows: the
StepInstance completes at dispatch, and the when-skip rule below does not apply to it.
Reference: `dispatchScatterStep` and `advanceSteps` in `internal/scheduler/loop.go`.

- The StepInstance MUST NOT complete until every distinct `ScatterIndex` in
  `[0, ScatterCount)` has a terminal Task. Merged outputs MUST be sized by `ScatterCount`,
  never by task-row count, so duplicate task rows for an index neither hang nor oversize
  the result.
- Outputs MUST be merged in `ScatterIndex` order (re-nested per `ScatterDims` for
  `nested_crossproduct`), regardless of completion order.
- A combination whose `when` evaluates false yields a terminal `SUCCESS` Task with null
  outputs, keeping the index set complete.
- An empty scatter (N = 0) MUST complete the StepInstance immediately with empty merged
  outputs; it MUST NOT be left `DISPATCHED` with zero Tasks.
- A `SKIPPED` Task in the set — which arises only from cancellation — MUST make the
  StepInstance `SKIPPED`, never `COMPLETED`: completing over it would emit an output array
  with null holes under a cancelled Submission.

### 7.3 Retry

On Task `FAILED`, the scheduler MUST transition it to `RETRYING` and re-queue it if and only
if retry attempts remain per the task's retry policy; otherwise the failure propagates to the
StepInstance and Submission.

Re-queueing MUST claim the task with a compare-and-set `RETRYING → SCHEDULED` so that a
concurrent cancellation (`SKIPPED`) is never overwritten; a failed claim leaves the task
alone. A `SCHEDULED` task observed at the start of the retry phase is a stranded claim from
a crash mid-resubmit and MUST be swept back to `RETRYING` before claiming.

### 7.4 Sub-workflow steps (proxy tasks and child submissions)

A Step whose `run` is a `Workflow` MUST NOT be executed inline on the scheduler goroutine.
Reference: `dispatchSubWorkflowStep`, `dispatchScatterSubWorkflow`, and
`pollSubworkflowTask` in `internal/scheduler/loop.go`; rationale:
[ADR-0011](docs/adr/0011-scatter-subworkflow-proxy-tasks.md).

**Proxy tasks.** Dispatch creates one **proxy Task** per scatter combination (a non-scatter
sub-workflow is the N = 1 case, `ScatterIndex` −1). A proxy MUST have:

- `ExecutorType: subworkflow` — a scheduler-internal type, never a registered backend
  (§8.1);
- state `RUNNING` from creation — never `QUEUED`, so worker checkout, the stuck detector,
  and requeue/reconcile (which all filter on `executor_type = 'worker'`) never see it;
- `MaxRetries: 0` — a `FAILED` proxy MUST NOT re-enter the retry cycle (§7.3), which would
  erase the child's error;
- `Job` holding the fully-resolved child inputs for its combination.

**Child submissions.** Each proxy pairs 1:1 with a **child Submission**
(`ParentTaskID` = proxy task id) built from the sub-workflow graph. Children are ordinary
Submissions: the same tick machinery schedules their steps and tasks, workers pull their
work, and nesting recurses naturally. A child MUST NOT inherit the parent's
`OutputDestination` (the parent stages the gathered outputs after fan-in); it inherits the
parent's routing/debug labels with `parent_task` overwritten per nesting level.

**Durability.** All proxy Tasks and the StepInstance's `READY → DISPATCHED` transition MUST
be persisted in a single transaction; child submissions are created afterwards,
idempotently per proxy. A crash before the transaction leaves the step `READY` for a clean
re-dispatch with no duplicates; a crash after it leaves `RUNNING` proxies whose missing
children the poll phase MUST repair by recreating them from the proxy's persisted `Job` —
never by re-running scatter combination, `valueFrom`, or `when` JavaScript. A restarted
server therefore re-attaches to in-flight children rather than re-executing them.

**Advancement and fan-in.** Phase 3 advances each `RUNNING` proxy from its child's state:
child `COMPLETED` ⇒ proxy `SUCCESS` carrying the child's outputs; child `FAILED` **or
`CANCELLED`** ⇒ proxy `FAILED` with the child's error in `Stderr`. A cancelled child MUST
surface as a `FAILED` proxy, not `SKIPPED`: fan-in counts only `FAILED` as failure, and a
`SKIPPED` proxy would let the parent complete with a null hole in the gathered array. The
StepInstance then fans in through the ordinary `ScatterIndex` merge (§7.2). All proxy
and Submission terminalizations on these paths MUST be guarded compare-and-set writes so
a concurrent cancellation is never overwritten; StepInstance writes rely on the single
scheduler goroutine, with cancel-side step writes touching only non-terminal rows and
the reconciliation skip re-reading state before writing.

**Cancellation.** Two cooperating mechanisms:

1. *Synchronous handler fan-out.* The cancel endpoint walks the submission's subworkflow
   proxies and cancels every non-terminal descendant child (any nesting depth) at
   cancel-accept time, reporting the count as `children_cancelled`, so workers see the kill
   on their next heartbeat even if the scheduler is slow or stopped. A proxy is retired
   `SKIPPED` only once all of its children are verifiably terminal; a childless proxy
   (mid-dispatch) MUST be left `RUNNING` so the scheduler's reconciliation stays armed for
   a child created after the walk.
2. *Per-tick scheduler reconciliation (backstop).* A `RUNNING` proxy whose own Submission
   or StepInstance is terminal MUST cancel its child (if any), retire itself `SKIPPED`, and
   conditionally `SKIP` its step. `CancelNonTerminalTasks` MUST exclude subworkflow proxies
   so this path stays reachable; nested sub-workflows therefore cascade one nesting level
   per tick with no explicit recursion.

Under either path, a `SKIPPED` proxy in a step's task set yields a `SKIPPED` StepInstance
(§7.2), never a `COMPLETED` one.

**Deletion.** `DELETE /submissions/{id}` MUST be refused with `409 Conflict` while any
descendant child submission is active: deleting the rows would delete the proxies — the
scheduler's only handle for cascading a cancel to the children. Cancel first, let the
cascade finish, then delete.

**Failure.** Child-submission creation failure (e.g. a refused plaintext token, §13.5) is
not retryable: the proxy goes `FAILED` with the reason in `Stderr` and the step fails
outright.

---

## 8. Executor model (normative)

### 8.1 Interface

Every backend MUST implement `Submit`, `Status`, `Cancel`, and `Logs`
(`internal/executor/executor.go`) and register in the registry
(`internal/executor/registry.go`). Rationale: [ADR-0005](docs/adr/0005-pluggable-executor-registry.md).

| Backend | Kind | Runs a Task by… |
|---------|------|-----------------|
| `local` | sync | direct host process (`os/exec`). |
| `docker` | sync | Docker container. |
| `apptainer` | sync | Apptainer/Singularity container (`.sif`, `--nv`, binds). |
| `worker` | async | queuing for a remote pull-worker (§9). |
| `bvbrc` | async | BV-BRC JSON-RPC `start_app` + `query_tasks` polling ([ADR-0007](docs/adr/0007-generic-bvbrc-executor-over-operators.md)). |

`subworkflow` is **not** a backend: it is a scheduler-internal `ExecutorType` marking
sub-workflow proxy tasks (§7.4). It MUST NOT be registered in the executor registry, and
the scheduler MUST NOT consult the registry for tasks carrying it.

### 8.2 Selection order (first match wins)

The scheduler MUST select a Task's backend in this order:

1. Server `--force-executor`, if set — forces every Task to this backend, ignoring all hints
   and `--default-executor`. Intended for testing only.
2. Server `--default-executor`, if set — overrides all hints.
3. `gowe:Execution.executor` (`worker` | `bvbrc` | `local`).
4. `gowe:Execution.bvbrc_app_id` present ⇒ `bvbrc`.
5. `DockerRequirement` or `gowe:Execution.docker_image` present ⇒ `worker` when workers are
   online, else `local`.
6. Default ⇒ `local`.

A server host executor (`model.IsServerHostExecutor`: every type except `worker`, `bvbrc`
and `subworkflow`, unknown names included) MUST be used only by a server admin, or by the
anonymous user for the types `--anonymous-executors` lists: anyone else is refused at
submission (`403`), the scheduler fails the step at dispatch before any task exists
(ExpressionTools and sub-workflow proxies excepted), and a failed task is not re-queued. A
personal server with a signed-in user needs that user among the admins.

### 8.3 Container image resolution

Both `docker` and `apptainer` backends consume a single image string (from
`gowe:Execution.docker_image` or `DockerRequirement.dockerPull`), resolved per §5.3. The
field name `docker_image` is historical; it governs whichever container runtime executes the
task.

A Shock image (§5.3) is never given to a runtime as a reference: a step with one is pinned to
the `worker` executor (a forced or hinted other executor fails the step before any task
exists; the dispatch preflight does not apply, the task waits `QUEUED`), and `CheckoutTask`
offers its task only to a worker with `workers.artifact_fetch = 1` whose `workers.shock_hosts`
list the image's normalised host (both nullable; `NULL` = not reported = cannot fetch). Stuck
detection and the services list's wait reasons apply the same rule. `cwl-runner` refuses
such a tool.

A task with a fetch dataset (`RuntimeHints.NeedsSquashFS`) follows the same pin, and
`CheckoutTask` offers it only to a worker with `artifact_fetch = 1`, `RuntimeHints.ArtifactHost`
in `shock_hosts` and `squashfs` among its effective formats: `workers.artifact_formats`
(nullable JSON list, validated at registration, not echoed; `NULL` with `artifact_fetch = 1`
means `[sif]`). A worker whose effective formats lack `sif` gets no Shock image. Fetch datasets
count as Shock locations of a non-service task exactly like the image; `cwl-runner` and the
server's container executors refuse such a tool.

The image counts as a Shock location of its task wherever the scheduler decides that a task
touches Shock (staging token and its 1-hour lifetime rule, storage credential of a service
identity's task, whose `storage_host` MUST be the image's host). A worker registers
`artifact_fetch: true` and its normalised `--shock-host` list only with the Apptainer runtime,
an `--artifact-cache-dir` that passed its start-up checks (location outside every path a tool
can reach, `flock(2)` enforced) and at least one `--shock-host`. Before launch the worker
MUST re-derive the image from the task's tool and find it equal to `RuntimeHints.Image`,
MUST read the node with the task's own Shock credential through a handler bound to the image
host on every use (cache hits included: 200, expected size, expected sha256 or recorded MD5;
401/403/404 and an unreachable Shock fail the task), MUST verify size and sha256 of a
download before placing it in the cache, and MUST give the runtime only the cached file's
path. A task it cannot serve FAILS before launch. No other image path (an absolute or
`--image-dir` path, or a link's target, in the cache) and no job input, mount or output in
the cache or containing it is accepted. A worker with another runtime keeps its cache but
does not register `artifact_fetch`.

Fetch datasets use the same cache, stored like an image (`<sha256>/image.sif`); a worker
registering `artifact_fetch: true` also registers `artifact_formats: [sif, squashfs]`, never
the formats without it. Before anything is staged the worker MUST re-derive the fetch
datasets from the task's tool and find them equal (as a set) to the fetch entries of
`RuntimeHints.RequiredDatasets` (a tool with fetch entries the hints lack FAILS: an older
server routed it), and MUST take the image and the datasets in ascending sha256 order: every
node read and checked first, the sum of the task's artifacts (cached or not) refused above
`--artifact-cache-size`, then each used (authorised again), every use released on any failure, each artifact
with its own 2-hour deadline. A storage credential MUST be sent only to its `storage_host`
(an artifact on another host is refused before any request). A dataset's cached file MUST start with the SquashFS magic and
is mounted by Apptainer only (`--mount ...,image-src=<image_src>,ro`, source in the cache);
a `path` equal to, above or below another mount of the container FAILS the task before
launch. A service's state file lists the datasets' files (`artifact_paths`), each pinned
while its process lives.

A `gowe:Service` of a service identity fetches its Shock artifacts (a Shock image, fetch
datasets; e.g. a local `.sif` with weights in Shock) with the submission's storage
credential, its only use for one: a service workflow with a `storage_token` MUST be refused
(400) unless its tool has at least one Shock artifact and every one is on `storage_host`, a
service identity's service workflow with a Shock artifact and no `storage_token` MUST be
refused (400), and one with a `shock://` input or output destination MUST be refused (400)
with or without one; the scheduler attaches the credential to the service task only under
the same conditions and fails the step otherwise, and the store and the worker refuse any
other service task carrying one. The store MUST remove it from the task row and clear the
submission's storage token and host in the transaction of the service's checkout (the
checkout answer is its only copy), and the worker MUST drop it right after the whole artifact
step, before any stage-in. See [docs/security/authentication.md](docs/security/authentication.md#the-service-artifact-credential).

---

## 9. Worker protocol (normative)

Workers **pull**; the server MUST NOT push work. Rationale: [ADR-0004](docs/adr/0004-pull-based-worker-model.md).
Workers authenticate with the `X-Worker-Key` header.

### 9.1 Lifecycle

1. **Register** — `POST /api/v1/workers` advertising capabilities: container runtime
   (`docker`/`apptainer`/`none`), worker group, GPU, and available dataset ids.
2. **Poll** — `GET /api/v1/workers/{id}/work` (default ~5 s). Returns the next matching Task,
   or HTTP 204 if none.
3. **Execute** — via `internal/toolexec`: stage inputs, launch the container/process, apply
   mounts, GPU, and injected secrets.
4. **Report** — `PUT /api/v1/workers/{id}/tasks/{tid}/status` for progress, then
   `PUT …/tasks/{tid}/complete` with the result.
5. **Heartbeat** — `PUT /api/v1/workers/{id}/heartbeat` periodically.
6. **Deregister** — `DELETE /api/v1/workers/{id}`.

### 9.2 Checkout matching

The server MUST claim a Task atomically (`store.CheckoutTask`) such that at most one worker
receives it. A Task is eligible for a worker only if:

- the worker's container runtime satisfies the Task's requirement; **and**
- the worker's group matches the Task's `worker_group` (step-level overrides the
  submission-level `--group` fallback); **and**
- dataset affinity is satisfied: every `prestage` dataset id is advertised by the worker;
  `cache` dataset matches are preferred but not required; **and**
- the Task's required worker labels (`runtime_hints.labels`, canonical: sorted, comma-joined;
  `""` for none) are one of `model.AcceptedSets(route, exclusive)` of the worker: a subset of
  its route labels that contains all its exclusive labels. A worker without labels takes only
  Tasks without labels; an exclusive worker never a Task without labels; a service-mode worker
  has no labels.

Among the eligible Tasks a batch worker MUST be offered them in **queue order** (#419): the
priority of the Task's top-level submission (`submissions.priority`, -100..100, default 0,
higher first), then the Task's own priority (higher first), then the creation time of the
top-level submission (older first), then the Task's creation time (older first). A
sub-workflow child submission takes the place and the priority of its top-level ancestor, so
every task of one user-visible submission shares one position. The keys are stored on the
task row at insert (`tasks.submission_priority`, `tasks.root_created_at`; the root on
`submissions.root_submission_id`), never computed by walking the parent chain at checkout.
Within the first eligible tasks in that order a GPU worker prefers GPU tasks, and among tasks
of the same queue rank (equal on every key but the task's own age) the best `cache` dataset
match wins; otherwise the first in queue order is taken. The hold rule's "behind the waiting
task" uses the same order. A service-mode worker keeps the order by task priority, then task
age. Only a server admin MAY change a submission's priority, and only on a top-level
submission (`PUT /api/v1/admin/submissions/{id}/priority`); the change applies to its tasks
not yet handed out (and its sub-workflow submissions), never interrupts running tasks, and is
logged with the actor, the old and the new value.

### 9.3 Liveness and recovery

The scheduler MUST treat a worker as dead after missed heartbeats and MUST return its
in-flight and stuck `QUEUED` tasks for re-dispatch (§7 phase 3.5). Secrets injected into a
task MUST NOT be transmitted to the server.

---

## 10. Inputs & storage (normative)

This section consolidates how a run's **inputs** are supplied and how **File/Directory data**
is moved in and out across the supported storage backends. Rationale:
[ADR-0008](docs/adr/0008-dataset-affinity-and-staging-modes.md). Operational detail lives in
[`docs/Execution-Modes.md`](docs/Execution-Modes.md) and [`docs/tools/worker.md`](docs/tools/worker.md).

### 10.1 Job inputs

A **Submission** is a workflow plus a set of concrete input values (the *job*). Inputs are
supplied at submit time, not configured as a backend:

- **CLI** — `gowe submit <workflow> --inputs <file>`, where the file is a YAML/JSON job
  document. Relative `File`/`Directory` paths MUST be resolved against the job file's own
  directory before submission (`internal/cli/submit.go`, `bundle.ResolveFilePaths`).
- **API** — `POST /api/v1/submissions` with the input values in the request body.

Each `File`/`Directory` input carries a `location`; its URI scheme selects the storage
backend in §10.2. A location with no scheme (or `file://`) is a local/shared-filesystem path.

### 10.2 Storage backends

Staging is a pluggable backend (`pkg/staging`) selected by the `location` URI scheme via the
`Stager` interface (`pkg/staging/staging.go`, `ParseLocation`); `composite.go` dispatches by
scheme. Each backend handles both stage-in (inputs) and stage-out (outputs).

| Scheme | Backend file | Behavior | Status |
|--------|--------------|----------|--------|
| `local` / *(none)* | `file.go` | in place, no copy (`cwl-runner` default) | supported |
| `file://` | `shared.go` | copy to a shared filesystem path (distributed workers) | supported |
| `http(s)://` | *(http stager)* | HTTP PUT/POST upload, custom headers/auth/retry | defined |
| `shock://` | `shock.go` | Shock data service (`shock://host/node/{id}`) | defined |
| `ws://` | `workspace.go` | BV-BRC Workspace service (default for BV-BRC runs) | supported |
| `s3://` | `s3.go` | S3-compatible object storage | planned |

Backends marked *defined*/*planned* are implemented to varying degrees but not fully covered
by the conformance suite; see the test matrix in [`docs/Execution-Modes.md`](docs/Execution-Modes.md).
Staging supports **copy**, **symlink**, and **reference** modes.

> **`ws://` (BV-BRC Workspace)** is **supported**: implemented end to end (submission, output
> mapping, the stager, and server-side pre/post-staging) and verified against a live BV-BRC
> service by a hybrid round-trip (`ws://` input → local/worker step → `ws://` output, including a
> wildcard-glob output and a recursive `Directory` stage-in) — see the gated
> `-tags=integration` tests in `internal/executor/bvbrc_integration_test.go` and `pkg/bvbrc`.
> That verification is not CI-gated (it needs a live service and a real user token, which CI
> does not have), so promotion to *supported* rests on this round-trip having been run and
> attached as evidence rather than on a green CI matrix cell — see
> [`docs/BVBRC-Workspace-Deep-Dive.md`](docs/BVBRC-Workspace-Deep-Dive.md) for the full
> submission/result round-trip and what closed the previously-open gaps (streamed, size-verified
> upload; wildcard-glob output resolution; recursive `Directory` stage-in). Server-side staging
> requires `--workspace-staging server --workspace-url <url>` (§10.3); without it, `ws://`
> locations pass through to worker-side stagers unchanged. One edge remains optional and
> out of scope here: submit-time schema validation against `query_app_description` (#154 gap 4).

### 10.3 Server-side staging and upload proxy

When the server stages on behalf of a run (`cmd/server`):

- `--workspace-staging server` with `--workspace-url <url>` — pre-stage `ws://` inputs and
  post-stage outputs to a BV-BRC Workspace on the server (§7 phases 1.5 / 5.5). Empty =
  passthrough to workers.
- `--upload-backend shock|s3|local` selects the file-upload proxy backend, configured by:
  - Shock — `--upload-shock-host`, `--upload-shock-http`, `--upload-shock-token-file` (the argv form
    `--upload-shock-token` is deprecated: start-up WARN, refused from the next release).
  - S3 — `--upload-s3-endpoint`, `--upload-s3-region`, `--upload-s3-bucket`, `--upload-s3-prefix`,
    `--upload-s3-access-key`, `--upload-s3-secret-key-file` (argv `--upload-s3-secret-key` deprecated likewise),
    `--upload-s3-path-style`, `--upload-s3-disable-ssl`.
  - Local — `--upload-local-dir`; `--upload-download-dirs` allow-lists download roots.

### 10.4 Worker-side stage-in

Workers resolve and stage a task's inputs before execution using their configured stagers
(`internal/worker/stager_config.go`, `stagein.go`), then stage outputs back to the run's
target scheme. `--extra-bind` injects arbitrary host paths into containers for plumbing and
MUST NOT influence scheduling (only `gowe:ResourceData` does).

### 10.5 Reference data (large read-only inputs)

Large, pre-positioned datasets (databases, model weights) are **not** carried as `File`
inputs. They are declared with the `gowe:ResourceData` hint (§5.2) and matched to workers by
affinity (§9.2): `prestage` requires a worker advertising the dataset, `cache` prefers one.
Workers advertise datasets via `--pre-stage-dir` or `--dataset id=path`.

### 10.6 Workspace upload protocol

Every file GoWe writes to a BV-BRC Workspace — scheduler post-staging, the CLI's
`--workspace-upload`, the web UI's workspace upload, the `_gowe_outputs.json` manifest, and
admin re-delivery — MUST go through the Workspace service's own Shock-backed upload protocol
(`pkg/bvbrc.Client.WorkspaceUploadReader`). File bytes MUST NOT be placed in the inline
`Content` field of `Workspace.create`: it is a JSON string, and JSON encoding replaces every
byte that is not valid UTF-8 with U+FFFD, silently corrupting binary data (issue #172). The
only exception is a **zero-byte** payload, which MAY be stored as an empty inline text object.

An upload of `size` bytes proceeds as follows; each step MUST succeed before the next:

1. **Create** — `Workspace.create` the destination path with `createUploadNodes` and
   `overwrite` set and no inline content. The service allocates a Shock node and returns its
   URL in `ObjectMeta` slot 11 (`shockurl`; the object's directory is slot 2 and its name
   slot 0 — parsers MUST tolerate the 12-slot tuple the service emits). Overwrite is
   destructive-first: the previous object is gone once this call has started. The reply's
   `ObjectID` is recorded. An empty or malformed node URL is a hard error, never a fallback
   to inline content.
2. **Upload** — `PUT` the bytes to that URL as multipart form field `upload` with a
   non-empty filename, under an `Authorization: OAuth <token>` header, with an exact
   `Content-Length` (never chunked transfer encoding). A node's file is immutable, so a
   failed PUT MUST NOT be retried against the same node; a retry starts again at step 1 with
   a fresh reader. The PUT SHOULD be bounded by a progress watchdog (default 5 min without a
   byte read or a reply) rather than a total timeout.
3. **Verify the Shock reply** — the envelope MUST report no error and a success status, the
   stored `data.file.size` MUST equal `size`, and when the reply carries an md5 checksum it
   MUST equal the md5 of the bytes sent.
4. **Refresh metadata** — `Workspace.update_auto_meta` on the object. The returned
   `ObjectMeta` MUST carry the `ObjectID` recorded in step 1 (a different ID means a
   concurrent writer replaced the object; the upload MUST fail without deleting anything)
   and MUST echo `size` as the object size. The refreshed metadata is the result.

On any failure after step 1 the implementation MUST attempt to delete the placeholder object
it created, guarded by `ObjectID` so that an object written concurrently by another writer
(e.g. a scatter sibling sharing a path) is never deleted. A placeholder whose create reply
carried no ID is left in place and the error reported.

Callers own retries: the stager retries the whole sequence per attempt with a fresh reader,
while transient JSON-RPC failures inside steps 1 and 4 are retried at the RPC level so a good
PUT is not thrown away.

---

## 11. Persistence (normative)

State MUST be persisted either to SQLite (the default) via `modernc.org/sqlite` (pure Go, no
CGO), in WAL mode with foreign keys enforced, or to PostgreSQL 16 or newer (UTF8 encoding, C
collation) via pgx v5 (pure Go). On both backends the store MUST use `max_open_conns = 1`
(single writer). Rationale: [ADR-0006](docs/adr/0006-sqlite-single-writer-persistence.md),
[ADR-0014](docs/adr/0014-postgresql-second-store-backend.md). Core tables: `workflows`
(deduped by content hash), `submissions`, `step_instances`, `tasks`, `workers`, plus `users`,
`sessions`, and label vocabulary. Schema migrations MUST be idempotent
(`addColumnIfNotExists`; `internal/store/migrations.go`). Task checkout MUST be a single
atomic statement backed by the `(state, executor_type)` index.

---

## 12. HTTP API (normative surface)

All endpoints live under `/api/v1`. Responses use the envelope
`{ status, request_id, timestamp, data }`. Auth: user endpoints via the API auth
middleware; worker endpoints via `X-Worker-Key`; admin endpoints require the admin role.

| Group | Representative endpoints |
|-------|--------------------------|
| Health | `GET /health` |
| Workflows | `GET/POST /workflows`, `GET/PUT/DELETE /workflows/{id}`, `GET …/inputs`, `GET …/outputs`, `POST …/validate` |
| Submissions | `GET/POST /submissions` (list excludes child submissions unless `include_children=true`), `GET /submissions/{id}`, `GET …/timing[?include_children=true]` (timing-only projection: queue/run per task, step wall/fan-in, critical path, plus the dispatch/checkout-wait/stage-in/stage-out per-task breakdown and submission-level prestage/poststage windows — never Tool/Job/stdout), `DELETE /submissions/{id}`, `PUT …/cancel`, `PUT …/retry`, `GET …/tasks`, `GET …/tasks/{tid}/logs` |
| Workers | `POST /workers`, `GET /workers`, `GET /workers/{id}/work`, `PUT /workers/{id}/heartbeat`, `PUT …/tasks/{tid}/status`, `PUT …/tasks/{tid}/complete`, `DELETE /workers/{id}` |
| Services | `GET /services[?all=true&label=k:v&limit=N]` — long-running `gowe:Service` tasks with their endpoint, GPUs, charges, worker and a scrubbed reason (≤ 300 characters); admins see all, other signed-in callers those of their own submissions and of the worker groups they manage, anonymous `401` |
| BV-BRC proxy | `GET /apps`, `GET /apps/{id}`, `GET /apps/{id}/cwl-tool`, `GET /workspace`, file up/download |
| Streaming | `GET /sse/submissions/{id}` (server-sent events) |
| Admin | `GET /admin/tasks/active`, `PUT /admin/tasks/{tid}/priority`, `PUT /admin/submissions/{id}/priority` (§9.2), `POST /admin/submissions/{id}/verify-outputs`, `POST /admin/submissions/{id}/redeliver[?dry_run=true]` (§10.6, §13.5), worker-key, user/role and label management |
| Metrics | `GET /metrics` (Prometheus text format) — **NOT** part of `/api/v1` and **NOT** served by the main listener: it runs on its own `http.Server` bound to `--metrics-addr` (default `""` = disabled), with no auth middleware and no request logging. Task queue/run/staging duration histograms, submission wall-time histograms, per-tick scheduler phase histograms, retry/failure/skip counters, and task/submission/worker/queue-depth gauges. The `workflow`/`step` labels are user-authored and cardinality-capped (default 200 distinct values, overflow → `_other`); `--metrics-workflow-label=false` drops the workflow label to `_all` entirely. |

The full route table is defined in `internal/server/`.

---

## 13. Security (normative)

GoWe separates credentials into four planes and holds them together with one invariant:
**execution secrets MUST NOT travel back to the server** (§13.2). Identity is delegated to
external providers — GoWe stores no user passwords. Rationale for the auth model:
[ADR-0009](docs/adr/0009-delegated-identity-and-optional-worker-keys.md).

### 13.1 Credential planes

| Plane | Boundary | Carrier | Rule |
|-------|----------|---------|------|
| **User / API token** | client → server | `Authorization` (BV-BRC) or `X-MG-RAST-Token` (MG-RAST) header | Verified per request (§13.3). |
| **Worker key** | worker → server | `X-Worker-Key` header | Authenticates and scopes a worker to groups (§13.3). |
| **Worker secrets** | worker-local | `--secret`, `--secret-file` | Injected into the container env on the worker only; MUST NOT reach the server (§13.5). |
| **Delegated BV-BRC token** | server → container | task `RuntimeHints` → `BVBRC_TOKEN`/`KB_AUTH_TOKEN` env | The submitter's own token, injected into a tool environment only when the tool requests it AND an administrator blessed its exact content (worker executor, pinned image); otherwise only a need-based staging credential; redacted from captured logs (§13.5). |

### 13.2 Trust boundary invariant

- Credentials MUST NOT appear in workflow or tool definitions — they are inert data (§3).
- Worker secrets and any token injected into a task's container environment MUST NOT be
  transmitted to, logged by, or persisted by the server. The worker→server return path
  carries task status and results only.
- A worker MUST treat injected secrets as process-local: held in memory, written only into
  the container environment at execution time, never echoed to the server or to logs.

### 13.3 Authentication schemes

| Scheme | Presented as | The server verifies | Applies to |
|--------|--------------|---------------------|------------|
| User token | `Authorization: Bearer <token>` or `X-MG-RAST-Token` | Provider-issued pipe-delimited token: non-empty username and unexpired `expiry` | User/API endpoints |
| Anonymous | *(no token)* + server `--allow-anonymous` | Nothing; request runs as the anonymous user | User/API endpoints, if enabled |
| Worker key | `X-Worker-Key` | Key is present, enabled, and unexpired; yields allowed groups | Worker endpoints |

- When a token is presented, the server MUST reject it if the username is empty or the token
  is expired (`401`).
- On first valid use of a provider token, the server MUST look up or create the corresponding
  user account keyed by `(username, provider)`.
- When no user keys/tokens apply and anonymous access is disabled, protected endpoints MUST
  return `401`.
- Worker keys come in two forms, and the server MUST accept either: **per-worker keys** minted
  and revoked through the admin API (§13.4), and **static keys** configured from a file or the
  `GOWE_WORKER_KEYS` env var. Each key maps to a set of allowed groups; an empty set means any
  group.
- A worker key MUST be rejected (`401`) if it is disabled/revoked or past its `expires_at`.
  Per-worker keys are independently issuable and revocable, so revoking one MUST NOT affect any
  other key.
- **Key-to-worker binding.** A worker is bound to the key that registered it (`workers.key_id`,
  the key's stable id). Every `/workers/{id}/*` route (heartbeat, work checkout, task status,
  task complete, deregister) MUST return `403` unless the calling key's id equals the worker's
  `key_id`; `GET /workers` with a worker key MUST return only the workers bound to that key.
  Workers that predate the binding (`key_id = ''`) are adopted by the first caller whose key
  may join the worker's group (compare-and-set, logged at INFO); a key that may not join the
  group MUST be refused. Checkout MUST additionally re-check that the key may still join the
  worker's group, so narrowing a key's groups stops task delivery. Binding is per *key*: workers
  sharing one key (e.g. a static fleet key) share one identity and can still act on each
  other's worker ids until the shared key is replaced by per-group keys. When no keys are
  configured (open access) no binding is enforced. A key's id is its configured `id`, else a
  hash prefix of the secret, so static keys SHOULD set `id`; changing a key's id (rotating an
  id-less key's secret, or adding an `id`) orphans its workers until they re-register. Static
  key ids MUST be unique and MUST NOT be `none`.
- Worker-key enforcement is **optional**: if no keys are configured at all — neither static nor
  per-worker — worker endpoints are open. Operators SHOULD configure keys in any multi-tenant
  or networked deployment. If a store error prevents determining whether keys exist, the server
  MUST fail closed (enforce authentication).

### 13.4 Authorization and roles

- Roles are `user`, `admin`, and `anonymous` (`pkg/model`).
- Admin membership is resolved from (highest priority first) the stored user role, the
  `--admins` flag, the `GOWE_ADMINS` env var, and the config file. A user matching admin
  config MUST be promoted on authentication.
- `/api/v1/admin/*` endpoints MUST require the `admin` role (`403` otherwise).
- Anonymous submissions MUST be restricted to the executors allowed by
  `--anonymous-executors` (default `local,docker,worker`).
- A user MAY read and cancel a submission when they are its owner or an admin; a `nil`/anonymous
  principal is treated as authorized for those non-destructive operations under `--allow-anonymous`.
  Permanently **deleting** a submission (`DELETE /submissions/{id}`, cascading to its tasks and step
  instances) is irreversible and therefore MUST require an authenticated, non-anonymous owner or
  admin — a shared anonymous identity MUST NOT delete submissions.

### 13.5 Secrets and token handling

- Worker secrets are loaded from `--secret`/`--secret-file` into worker memory. Secret
  **names** MAY be logged; secret **values** MUST NOT be logged.
- The `X-Worker-Key` MUST NOT be logged in the clear; only a hash of it MAY be logged.
- Per-worker keys MUST be stored hashed at rest: the server persists only the SHA-256 hash of
  each key, never the raw secret. The raw key is returned to the operator exactly once at
  issuance and is not retrievable thereafter. A non-secret key prefix and a stable key ID MAY
  be stored and logged for attribution. Static keys MAY likewise be provided pre-hashed
  (`sha256:<hex>`) so the raw secret need not reside in config.
- The submitter's BV-BRC token reaches a tool's environment (`BVBRC_TOKEN` and its alias
  `KB_AUTH_TOKEN`, or the names in the blessing) **only** when the tool itself requests it
  (`gowe:Execution.inject_bvbrc_token` under the tool document's `hints`) **and** an
  administrator has blessed that exact tool content (post-merge tool digest + pinned image
  digests, `gowe admin bless`), **and** the task runs on the worker executor in a worker group
  the blessing allows. The scheduler (`internal/scheduler/credentials.go`, `attachCredentials`)
  is the only component that sets `RuntimeHints.InjectBVBRCToken`, always together with the
  blessing id (`TokenBlessingID`), the allowed env names and the allowed image digests; the
  store refuses to persist a live task with the flag and no blessing id. A denial fails the task
  before dispatch with a message naming the tool and its hash. Submissions are checked up front
  (`400 TOOL_NOT_BLESSED`; `400 TOKEN_TOOL_OVERRIDE_REFUSED` for job `cwl:requirements` or
  step-level image settings on a token-requesting step). Retries re-run the whole policy.
  Otherwise the token is **never** placed in a tool environment. The server option
  `--token-blessing=dev` (default `enforce`) additionally grants the token to an *unblessed*
  requesting tool, pinning the image digest server-side from `--dev-image-dir`; it is announced
  loudly (WARN on every grant, `token_blessing: "dev"` in `/api/v1/health` for authenticated callers, a UI banner, a
  warning on the submission response) and relaxes nothing else.
- Staging credential. Separately from injection, a worker task carries the submitter's token as
  an HTTP credential **only so the worker can stage data**, and only when needed, in both
  workspace-staging modes:

  | Task | Credential on the task row |
  |---|---|
  | BV-BRC executor | yes (used as a request header, unchanged) |
  | worker executor, blessed grant | yes (also injected into the tool env) |
  | worker executor with `ws://` or `shock://` inputs, or a submission `output_destination` | yes, staging only |
  | worker executor in a `--token-inject-groups` group (deprecated) | yes, staging only |
  | anything else (including local/docker executors and plain worker tasks) | no |

  Who uploads what: the worker uploads its own outputs to the `output_destination` when it
  holds the credential (passthrough and server-staging mode alike). In server-staging mode the
  server pre-stages `ws://` inputs before dispatch and its post-stage uploads only the remaining
  `file://` outputs (server-side executor steps, or a worker with nothing to upload) and writes
  `_gowe_outputs.json`; no file is uploaded twice.
- A token injected into a task's environment MUST NOT leak back to the server (§13.2). Because
  the worker captures tool stdout/stderr for log reporting, it MUST redact every injected secret
  value from the captured buffers before transmitting them; a tool that echoes its environment
  therefore cannot expose the credential in stored logs.
- Response bodies MUST NOT expose stored tokens: submission token fields are serialized with
  `json:"-"`.
- Web UI workspace operations (browse, list, upload) MUST run under the session's own
  provider token; the server's service-account token MUST NOT be used to read or write a
  user's Workspace data, and a session without a token MUST be refused (`401` / redirect to
  login) rather than served under another identity.
- Admin output verification and re-delivery (§12) MUST act with the submission's stored
  token only — never the administrator's own token — and MUST refuse (`409`) when that token
  is missing or expired; the token is never logged or returned.
- Provider tokens MUST be encrypted at rest. A server-held key (`GOWE_TOKEN_KEY`, or
  `--token-key-file`) enables AES-256-GCM envelope encryption of the submitter's token in
  `submissions.user_token` and of any bearer credential embedded in `tasks.runtime_hints`.
  Ciphertext is decrypted only in memory on the delegated-execution path and MUST NOT be
  logged. When no key is configured the server MUST fail closed — refusing to persist a
  delegated token — unless the operator explicitly opts into legacy plaintext with
  `--allow-plaintext-tokens`. Rows written before a key was configured are read transparently
  and re-encrypted on startup.

### 13.6 Transport security

- Worker→server transport MAY be TLS; workers support a custom CA (`--ca-cert`) and, for
  testing only, `--insecure` to skip verification. `--insecure` MUST NOT be used in
  production.
- The server MAY terminate TLS itself: when both `--tls-cert` and `--tls-key` are supplied it
  serves HTTPS natively; the two flags MUST be supplied together or startup fails. When they
  are omitted the server serves plain HTTP and SHOULD run behind an external TLS-terminating
  proxy.
- Production deployments MUST encrypt client and worker transport by one of these two modes
  (native TLS or a TLS-terminating proxy). Provider tokens and session cookies MUST NOT
  traverse an unencrypted network.
- Session cookies MUST carry the `Secure` attribute whenever the connection is HTTPS. The
  server sets it automatically under native TLS. Behind a TLS-terminating proxy, `--behind-proxy`
  forces `Secure` unconditionally (the public leg is HTTPS even though the server sees plain
  HTTP) and emits `Strict-Transport-Security`; `--secure-cookies` forces `Secure` on its own for
  bespoke deployments. `--behind-proxy` MUST be enabled only when the server is genuinely
  fronted by a trusted TLS terminator, since it marks every cookie `Secure` regardless of the
  observed request scheme.
- The server always bounds request-header reads; under native TLS it additionally pins a
  minimum protocol version of TLS 1.2. A missing or unreadable certificate/key MUST fail
  startup rather than silently falling back to plain HTTP.

### 13.7 Known limitations (informative)

These are current-state gaps, not normative requirements. They are documented so operators
can compensate and so the project can track hardening. Each SHOULD be addressed before a
security-sensitive production deployment:

- **Static worker keys remain plaintext in config.** The recommended path — per-worker keys
  minted via the admin API (§13.3–§13.4) — gives each worker an individually revocable identity
  and is **hashed at rest** (§13.5), so a leaked worker's key can be rotated without disrupting
  the fleet. The legacy static key set (`--worker-keys` / `GOWE_WORKER_KEYS`) is retained for
  bootstrap and dev; entries stored as raw secrets sit plaintext in config (use `sha256:` hash
  entries, or prefer per-worker keys, to avoid this).
- **Anonymous mode widens exposure.** If `--allow-anonymous` is enabled, always scope it with
  `--anonymous-executors`.

> **Resolved (was a limitation):** Server TLS is now enforceable. The server can terminate
> HTTPS natively (`--tls-cert`/`--tls-key`) or run behind a terminator, and session cookies
> are marked `Secure` when the connection is HTTPS (see §13.6). Operators MUST still choose one
> of the two transport-security modes for production; the capability exists but is not
> automatic on a plain-HTTP listener.

> **Resolved (was a limitation):** Shared worker keys now have a revocable alternative.
> Per-worker keys minted via the admin API carry an individual identity, are hashed at rest,
> and can be revoked without disrupting the rest of the fleet (see §13.3–§13.5). The legacy
> static key set is retained only for bootstrap/dev.

---

## 14. Entry points

| Binary | Role |
|--------|------|
| `gowe` (`cmd/cli`) | User CLI: submit and inspect workflows via the API. |
| `gowe-server` (`cmd/server`) | Control plane: HTTP API + scheduler + store. |
| `gowe-worker` (`cmd/worker`) | Remote pull-worker daemon. |
| `cwl-runner` (`cmd/cwl-runner`) | Standalone, serverless CWL runner (conformance/local). |

---

## 15. Versioning of this specification

This specification is versioned independently of the software. A change that alters required
behavior MUST bump the version line at the top and SHOULD be accompanied by a new or updated
ADR. The specification describes the intended contract; divergence in code is a defect to
reconcile against this document or a prompt to amend it.
