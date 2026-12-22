# GoWe CWL Hints Reference

GoWe extends CWL with custom hints for executor routing, container selection, and reference data management. These are CWL-compliant extensions — other engines safely ignore them.

## Where to Place GoWe Hints

All GoWe-specific extensions should go in **`hints`**, not `requirements`. In CWL:

- **`requirements`** — the engine MUST support this or reject the document
- **`hints`** — the engine SHOULD support this but MAY ignore it

Using `hints` ensures your CWL workflows remain portable: cwltool, Toil, and other engines will skip unknown hints rather than failing.

> **Parser behavior**: GoWe accepts `DockerRequirement`, `gowe:ResourceData` and `gowe:Service` from either `hints` or `requirements`. `gowe:Execution` is only recognized in `hints`. The parser also accepts legacy `goweHint` for backward compatibility, but new CWL files should use `gowe:Execution`.

---

## `gowe:Execution` — Executor Routing

Controls which execution backend GoWe uses for a tool.

```yaml
$namespaces:
  gowe: https://github.com/wilke/GoWe#

hints:
  gowe:Execution:
    executor: worker          # Execution backend
    bvbrc_app_id: GenomeAssembly2  # BV-BRC application ID
    docker_image: "myimage:latest" # Override container image
```

### Fields

| Field | Type | Description |
|-------|------|-------------|
| `executor` | string | Execution backend: `local`, `worker`, `bvbrc` |
| `worker_group` | string | Target worker group for task routing (e.g., `gpu`, `esmfold`) |
| `labels` | list of `key=value` | Worker labels the tool's tasks require (all of them); see [Worker labels](#worker-labels) |
| `bvbrc_app_id` | string | BV-BRC application ID (implies `executor: bvbrc`) |
| `docker_image` | string | Container image override (takes priority over `DockerRequirement.dockerPull`) |
| `gpu` | boolean | `true`: the tool needs one GPU (a `--gpu` worker) |
| `gpu_count` | integer >= 1 | Number of GPUs the tool needs; wins over `gpu`. Anything else (0, a string, an expression) fails registration (400) |
| `gpu_memory` | integer (MiB) or string | GPU memory a **service** declares for each of its GPUs: `24576`, `"24576"`, `"512MiB"`, `"24GiB"` (a space before the unit is allowed; units are case-sensitive; no `GB`, no decimals, 0, negatives or more than 1 TiB: 400). Sets `gpu_count` to 1 when no GPU count is stated. Only valid on a `gowe:Service` tool (see [GPU memory for services](#gpu-memory-for-services)) |
| `gpu_placement` | string | Where the server puts a service's GPU shares: `pack` (default: a device that already holds shares first) or `spread` (a device with no hold first, then the fewest shares, then the most free memory). Any other value: 400. Only valid together with `gpu_memory` (see [GPU memory for services](#gpu-memory-for-services)) |

### GPUs

A tool asks for GPUs with `gowe:Execution` (`gpu: true` = 1 GPU, `gpu_count: n` = n GPUs) or with cwltool's
`CUDARequirement`, in `hints` or `requirements`:

```yaml
$namespaces:
  cwltool: http://commonwl.org/cwltool#

requirements:
  cwltool:CUDARequirement:
    cudaDeviceCountMin: 2     # GPU count; 1 when absent
    cudaVersionMin: "11.4"    # accepted, ignored
```

- `CUDARequirement` is recognized as `cwltool:CUDARequirement`, as the full URI
  `http://commonwl.org/cwltool#CUDARequirement`, and under any prefix the document's `$namespaces` maps to
  `http://commonwl.org/cwltool#`. A declaration under `requirements` wins over one under `hints`.
- The count is `cudaDeviceCountMin`, 1 when absent. It must be an integer >= 1: a CWL expression or 0 fails
  registration. `cudaDeviceCountMax`, `cudaVersionMin` and `cudaComputeCapability` are accepted and ignored (no CUDA
  version or compute capability matching).
- With both a `gowe:Execution` GPU field and `CUDARequirement`, the larger count applies.
- A workflow step can set the count too (`gowe:Execution` under the step's `hints`, `CUDARequirement` under its
  `hints` or `requirements`); the larger of the step and tool counts is used. Only `CUDARequirement` is read from a step's
  `requirements`. Workflow-level declarations are not read.
- The scheduler routes the task to a `--gpu` worker that can give it that many GPUs (the server counts GPUs per worker,
  see the server's capacity accounting). On a worker running several tasks at once the task gets exactly that many
  devices; at `--concurrency 1` it gets the worker's whole GPU configuration.
- `runtime.cudaDeviceCount` is not provided to expressions.
- `cwl-runner` accepts these declarations but does not act on them (no GPU passthrough there).

#### GPU memory for services

A `gowe:Service` tool may declare how much memory it needs on each of its GPUs with `gowe:Execution.gpu_memory`
(see the field table above), so that several services can share one GPU:

```yaml
hints:
  gowe:Execution:
    worker_group: llm
    gpu_memory: 24GiB          # per GPU; gpu_count defaults to 1
  gowe:Service:
    port_input: port
    gpu_memory_fraction_input: gpu_fraction   # optional, see the gowe:Service table
```

- `gpu_memory` is accepted only where `gowe:Service` is: on a `CommandLineTool` run by a top-level step, or on that
  step. On a tool without `gowe:Service`, on the workflow, an `ExpressionTool`, a tool no top-level step runs, or
  anywhere inside a sub-workflow it fails registration (400). A bad value fails registration (400) too.
- A step's `gpu_memory` replaces the tool's, also a lower one (unlike `gpu_count`, where the larger wins).
- `gpu_placement: spread` makes the server prefer, among the devices the share fits on, one with no GoWe hold at all
  (no share and no whole-GPU service), then the one with the fewest shares, then the one with the most free memory,
  then inventory order (also for each of the devices of a service with `gpu_count` above 1). "Empty" is GoWe's
  accounting, not a physically idle GPU: a device used by a process GoWe did not start counts as empty when the share
  fits by the usual rule (declared shares, reserve and the fresh usage report). Use it for copies of a GPU-bound
  service that should not share a device while another is empty. It is a preference only: it never makes a service wait and never uses a device
  the default `pack` would not. It is valid wherever `gpu_memory` is and only with it (else 400); a step's value
  replaces the tool's.
- Include the CUDA context in `gpu_memory`: every process adds its own context on the device, about 0.6 GiB more
  than it allocates (measured: a probe declaring 8192 MiB used 8756 MiB on a 143771 MiB card, the fraction being taken
  over the device's total). Declare about 0.6 GiB more than the model needs, more for frameworks with larger contexts.
  The server's 1 GiB reserve per device covers the overhead of only about two services.
- Placing services on a GPU by declared memory needs a `--gpu-share` worker (see
  [Sharing a GPU between services](tools/worker.md#sharing-a-gpu-between-services)) and a server of the same release.
  `gpu_memory` implies `gpu_count` 1 (more with `gpu_count`). The server hands a service with `gpu_memory` only to a
  worker whose registration it accepted as sharing GPUs (`gpu_share`, see [Server behaviour](#server-behaviour)); while
  the service's group has no such worker it waits QUEUED.
- A `--gpu-share` worker checks right before the launch that the declared memory is free on every assigned device
  (one `nvidia-smi` reading); when it is not, or when the memory cannot be read, the service is reported FAILED
  without being started, naming each device with its free, total and used memory.
- GoWe does not limit what a service actually allocates on its GPUs: the service must keep to its declared memory
  itself. `gpu_memory_fraction_input` names a `float` (or `double`) input of the tool that a `--gpu-share` worker sets
  to the declared memory divided by the device's total memory (with several devices of different size, divided by the
  largest total; rounded down to 4 decimals), for example for vLLM's `--gpu-memory-utilization`:

  ```yaml
  class: CommandLineTool
  baseCommand: [vllm, serve, /models/llama-3-8b]
  inputs:
    port:
      type: int
      inputBinding: {prefix: --port}
    gpu_fraction:
      type: float
      default: 0.9            # replaced by the worker
      inputBinding: {prefix: --gpu-memory-utilization}
  outputs: []
  requirements:
    DockerRequirement:
      dockerPull: vllm.sif
  hints:
    gowe:Execution:
      worker_group: llm
      gpu_memory: 24GiB       # on a 96 GiB device the worker passes 0.25
    gowe:Service:
      port_input: port
      gpu_memory_fraction_input: gpu_fraction
      health: {path: /health, ready_path: /v1/models}
  ```

  A service with `gpu_memory` always runs on a `--gpu-share` worker, so the input is always set; its default is
  only what a reader of the tool sees. When the fraction cannot be expressed above 0 (a `gpu_memory` too small for
  4 decimals of the device total, or an unknown device total), the worker reports the service FAILED before it starts
  instead of leaving the default in place.
- Re-registering the same text of a service workflow that an older server stored (it ignored `gpu_memory`, or
  `gpu_placement: spread`) creates a new row instead of returning the old one, because the old row has no GPU memory
  (or no spread). `gpu_placement: pack` is the default, so a row without the key still matches it.

### Executor Selection

GoWe selects the executor for each task in this order:

1. Server-wide `--default-executor` — if set, overrides all hints
2. `gowe:Execution.executor` — if set to `worker` or `bvbrc`, route there directly (`container` is ignored as a routing value — it describes *how* to run, not *where*)
3. `gowe:Execution.bvbrc_app_id` — implies `bvbrc` executor
4. `DockerRequirement` or `gowe:Execution.docker_image` — auto-promotes to `worker` when workers are online, otherwise runs locally
5. Default — `local` executor (runs as OS process)

### Examples

**Route to a distributed worker:**

```yaml
$namespaces:
  gowe: https://github.com/wilke/GoWe#

hints:
  gowe:Execution:
    executor: worker
  DockerRequirement:
    dockerPull: "boltz.sif"
```

**Submit to BV-BRC:**

```yaml
$namespaces:
  gowe: https://github.com/wilke/GoWe#

hints:
  gowe:Execution:
    executor: bvbrc
    bvbrc_app_id: GenomeAssembly2
```

**Route to a specific worker group:**

```yaml
$namespaces:
  gowe: https://github.com/wilke/GoWe#

hints:
  gowe:Execution:
    worker_group: esmfold
  DockerRequirement:
    dockerPull: "esmfold.sif"
```

Only workers started with `--group esmfold` will pick up this task. Workers in the `default` group will skip it. This can also be combined with `gowe:ResourceData` for dataset affinity.

The `--group` CLI flag on `gowe submit` sets a submission-level fallback: step-level `worker_group` hints take priority over the submission-level group.

### Worker labels

`gowe:Execution.labels` names **worker labels** a tool's tasks require. A task goes only to a worker of its
group that was started with every one of them (`gowe-worker --label key=value` or `--exclusive-label key=value`).
These are worker labels, not the labels of a submission (`gowe submit --label`), which never route a task.

```yaml
hints:
  gowe:Execution:
    worker_group: qdrant
    labels: [role=qdrant-loader]
```

- **Grammar.** Each label is `key=value`; key and value each match `^[a-z0-9][a-z0-9._-]{0,62}$` (lower case).
  The key `host` and every key starting with `gowe` are reserved. At most 6 labels, unique keys. Anything else
  fails registration (400), and so does an empty list (`labels: []`: omit the key instead).
- **Placement.** On a CommandLineTool's hints, or on the hints of a step that runs a CommandLineTool; the step's
  list replaces the tool's as a whole (as `worker_group`). Refused (400) on a Workflow, on a step that runs a
  sub-workflow or an ExpressionTool, on a `gowe:Service` tool or its step, and together with an `executor` other
  than `worker` / `container`.
- **Routing.** A step with labels always runs on the worker executor (a server `--force-executor` other than
  `worker` fails the step) and skips the dispatch preflight. Its task **waits QUEUED, with no fallback**, until
  a worker with the labels takes it; the stuck-task detector only warns about it, even with
  `--stuck-task-action=fail`. The active tasks list (`GET /api/v1/tasks/active`, UI `/tasks`) shows a wait
  reason, e.g. `no online worker in group "qdrant" has label(s) role=qdrant-loader`.
- **Workers.** A worker with `--label` also takes tasks without labels, and gives the tasks of its labels **no
  priority** over the others. A worker with `--exclusive-label` takes only tasks that require every exclusive
  label (and never a task without labels); it is no capacity for the group's other tasks.
- **Upgrade.** A workflow registered before the server knew `labels` keeps its old routing data: its labelled
  steps fail with "register the workflow again". Register the same text again after the upgrade (no `force`
  needed): registration skips the deduplication against a stored row whose step labels differ from the new
  parse and stores a new workflow with the labels. Then submit against the new workflow: by name (the newest
  row of a name is used) or by its new id; submissions against the old id keep failing. A sub-workflow's child
  row stored by an older server is replaced the same way at the next submission.

**Override container image:**

```yaml
$namespaces:
  gowe: https://github.com/wilke/GoWe#

hints:
  gowe:Execution:
    docker_image: "custom-image:v2"
  DockerRequirement:
    dockerPull: "default-image:v1"  # ignored — gowe:Execution.docker_image wins
```

---

## `gowe:Execution.secret_env` / `inject_secrets` — Submission-time Secrets

Opts a step into seeing some or all of the submitter's [submission-time secrets](../security/authentication.md#8-submission-time-secrets-260) (`secrets: {NAME: value}` on `POST /api/v1/submissions`). A step with neither field sees no submission secrets at all — this is what makes it safe for unrelated steps (or unrelated submissions sharing a worker group) to run side by side.

```yaml
$namespaces:
  gowe: https://github.com/wilke/GoWe#

hints:
  gowe:Execution:
    secret_env: [HF_TOKEN, COLLECTION_STORE_DSN]   # this task's container env gets exactly these
```

```yaml
hints:
  gowe:Execution:
    inject_secrets: true   # this task's container env gets every submission secret
```

| Field | Type | Description |
|-------|------|--------------|
| `secret_env` | `[string]` | Names of submission secrets to inject as env vars into this task's container. A name absent from the submission's secrets fails the task **pre-dispatch**, naming the missing secret in the error — the task is never dispatched without it. |
| `inject_secrets` | `bool` | Injects every submission secret as an env var. A no-op (not an error) when the submission carries none. |

Both fields are additive with `gowe:ResourceData`/dataset hints and independent of `executor`/`worker_group` — but as of this release, only tasks actually dispatched to a **worker** reliably receive delivered secrets (the server-side local/docker executors do not yet deliver `secret_env`/`inject_secrets` — see the "Known limitations" note in the security doc linked above). Route a step that needs secrets to a worker explicitly if you're not already relying on `DockerRequirement` auto-promotion:

```yaml
hints:
  gowe:Execution:
    executor: worker
    secret_env: [REGISTRY_DSN]
```

### `cwltool:Secrets` — declaring a workflow input as secret

The (unstandardized, but widely adopted) `cwltool:Secrets` extension marks specific **workflow inputs** as secret. Declare it once, at the top-level `Workflow` document, naming the input IDs:

```yaml
$namespaces:
  cwltool: http://commonwl.org/cwltool#

class: Workflow
hints:
  "cwltool:Secrets":
    secrets: [registry_dsn]
inputs:
  registry_dsn: string   # submitted as an ordinary string input: "hunter2..."
outputs: [...]
steps:
  fetch:
    in:
      dsn: registry_dsn        # direct sourcing — re-injected automatically
    out: [...]
```

At submission, GoWe strips `registry_dsn`'s real value out of `inputs`/`submitted_inputs` (replacing it with the literal `<secret>` placeholder) and stores it under the derived key `INPUT_REGISTRY_DSN`. A step that sources the declared input **directly** (`in: dsn: registry_dsn`, no intermediate step output, no `valueFrom`) has the real value re-injected into its in-memory job before the tool runs — so `$(inputs.dsn)` in an argument or an `InitialWorkDirRequirement` file interpolation sees the real value, while the persisted record never does. Sourcing through a step output, `valueFrom`, or a nested sub-workflow's own `cwltool:Secrets` declaration is not (yet) re-injected — keep the declared input on a directly-consuming step for now.

`cwltool:Secrets` inputs are also validated: a declared input supplied as a non-string value is rejected with **400** at submission time.

---

## `DockerRequirement` — Container Image (CWL Standard)

This is a standard CWL hint, not GoWe-specific. Documented here because GoWe extends its behavior for Apptainer/SIF support.

```yaml
hints:
  DockerRequirement:
    dockerPull: "boltz.sif"
```

### Image Resolution

GoWe resolves `dockerPull` values as follows:

| Value | Behavior | Example |
|-------|----------|---------|
| Ends with `.sif` | Local SIF file, resolved from `--image-dir` | `boltz.sif` → `/scout/containers/boltz.sif` |
| Absolute `.sif` path | Used as-is | `/scout/containers/boltz.sif` |
| Registry name | Pulled via `docker://` or `apptainer pull` | `dxkb/boltz:latest` |
| `shock://<host>/node/<uuid>` | Image stored as a Shock node, see [`gowe:Image`](#goweimage--container-image-stored-in-shock) | `shock://shock.example.org/node/0f6c8c1e-…` |

Every image reference (`dockerPull`, `dockerImageId`, `gowe:Execution.docker_image`) must not start with `-`, must not contain white space or control characters, and must not contain `://` (GoWe adds the transport itself; write `dxkb/boltz:latest`, not `docker://dxkb/boltz:latest`), and a relative `.sif` name must not leave the image directory (`..`). The one exception is a Shock image reference in `dockerPull`, checked by its own strict rules (next section). Registration refuses such a reference (400), and the worker checks again before launch. On the worker a relative `.sif` name needs `--image-dir`; otherwise the task fails before launch. `--image-dir` confines only relative `.sif` names, by their text: symlinks inside it are followed wherever they point, and an absolute `.sif` path is accepted as before.

### Interaction with `gowe:Execution.docker_image`

If both are set, `gowe:Execution.docker_image` takes priority:

```yaml
$namespaces:
  gowe: https://github.com/wilke/GoWe#

hints:
  gowe:Execution:
    docker_image: "override.sif"     # ← used
  DockerRequirement:
    dockerPull: "default.sif"        # ← ignored
```

---

## `gowe:Image` — Container Image Stored in Shock

A tool's image may be a file stored as a Shock node. The tool names the node in `DockerRequirement.dockerPull` and pins its content with `gowe:Image`:

```yaml
$namespaces:
  gowe: https://github.com/wilke/GoWe#

requirements:
  DockerRequirement:
    dockerPull: "shock://shock.example.org/node/0f6c8c1e-2d0a-4f3b-9c55-1a2b3c4d5e6f"
hints:
  gowe:Image:
    sha256: 4c3f1d5e6a7b8c9d0e1f2a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f
    size_bytes: 5094096896      # optional
```

**Workers.** Only a worker started with `--artifact-cache-dir`, the Apptainer runtime and the image's host on `--shock-host` runs such a tool (it registers `artifact_fetch: true`); with none online the task waits `QUEUED` (the services list shows `no online service-mode worker of group … can fetch a container image from Shock host "…"` for a service). The worker reads the node with the task's own Shock credential (the submitter's token, or a service identity's storage credential; never anonymously) on every use, a cache hit included, downloads it once into its artifact cache, checks size and sha256, and runs the cached file; a task it cannot serve fails before launch. See `docs/tools/worker.md` (Artifact Cache).

**Reference** (`dockerPull`): exactly `shock://<host>/node/<uuid>`: the scheme in lower case, the host required (`host` or `host:port`, ASCII names or `[IPv6]`; compared in lower case, `:443` dropped), the node id a lower-case UUID, and nothing else (no query, fragment, user info, escapes or further path). The host is part of the reference so it names the same node on every worker. An IP-literal or loopback host is accepted, but it means the Shock server on whichever host the worker runs: use one only for a worker on the same host.

**`gowe:Image`** (literal key, under `hints` or `requirements`, not both):

| Field | Required | Value |
|-------|----------|-------|
| `sha256` | yes | the image file's SHA-256, 64 lower-case hex digits |
| `size_bytes` | no | the file's size, an integer from 1 to 2^53 |

Any other key is an error.

**Registration** refuses (400, invalid container image):
- a Shock `dockerPull` without `gowe:Image`, `gowe:Image` without a Shock `dockerPull`, a malformed reference or `gowe:Image` value;
- a Shock reference in `dockerImageId` or `gowe:Execution.docker_image`;
- a second image next to a Shock image: another `dockerPull` (hints vs requirements), a `dockerImageId`, or `gowe:Execution.docker_image`;
- `gowe:Image`, or a `DockerRequirement` whose `dockerPull` is a Shock reference, anywhere but in a `CommandLineTool`'s own document: on a workflow (requirements or hints), on a step, or on an ExpressionTool, at any depth;
- `gowe:Execution.inject_bvbrc_token` together with a Shock image (no token blessing for Shock images yet).

These rules apply to every `CommandLineTool` of the document, also one run only inside a (nested) sub-workflow.

**Submission** refuses (400) a job whose `cwl:requirements` list holds an entry of class `gowe:Image` (REST and web UI): the pin belongs to the registered tool. A job's `DockerRequirement` is still merged as before (see Dispatch).

`gowe:Image` is part of the tool's content hash (tool blessings): changing the checksum changes the hash.

**Dispatch.** The scheduler reads the image from the final tool, after workflow, step and job (`cwl:requirements`) requirements are merged into it, by the same rules; any inconsistency (e.g. a job `DockerRequirement` replacing the Shock image of a tool with `gowe:Image`) fails the step before a task exists. This check stays the backstop for every path into the merged tool. Such a step runs only on the `worker` executor (like a `gowe:Service` step): a server `--force-executor` other than `worker`, or a `gowe:Execution.executor` other than `worker` / `container`, fails the step. The dispatch preflight does not defer or fail it: the task waits `QUEUED`.

**Checkout.** The task (`RuntimeHints.Image`: host, node id, sha256, size) goes only to a worker that registered `artifact_fetch: true` and lists the image's host in `shock_hosts`; a worker that reported neither never gets it. The image counts as a Shock location of the task: the scheduler attaches the submitter's token (1-hour lifetime rule) or, for a service identity's task, the storage credential, whose `storage_host` must be the image's host. A `gowe:Service` of a service identity gets the storage credential only for this and its fetch datasets: its submission's `storage_token` is accepted only when the tool's Shock image (and every fetch dataset) is on `storage_host`, a Shock image without a `storage_token` and a `shock://` input or output destination are refused (`400`), the credential leaves the task row and the submission at the service's checkout, and the worker drops it right after the artifact step, before the stage-in (see `docs/security/authentication.md`, The service artifact credential). `cwl-runner` refuses such a tool with a clear message.

---

## `gowe:ResourceData` — Reference Data Requirements

Declares large datasets (model weights, sequence databases) that must be available on the worker. The scheduler uses this for affinity-based task routing.

Requires the `gowe` namespace declaration:

```yaml
$namespaces:
  gowe: https://github.com/wilke/GoWe#

hints:
  gowe:ResourceData:
    datasets:
      - id: boltz
        path: /local_databases/boltz
        size: 50GB
        mode: cache
```

### Dataset Fields

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `id` | string | Yes | Dataset identifier — must match a worker's dataset ID |
| `path` | string | No | Expected mount path inside the container |
| `size` | string | No | Approximate size (informational, e.g. `50GB`, `2TB`) |
| `mode` | string | No | Scheduling mode: `prestage`, `cache` (default) or `fetch` (see [Fetch Datasets](#fetch-datasets-mode-fetch)) |
| `source` | string | No | Not used for `prestage`/`cache`; the Shock node of a `fetch` dataset |

### Scheduling Modes

| Mode | Behavior | Use Case |
|------|----------|----------|
| `prestage` | Scheduler **requires** a worker with this dataset. Task waits if no matching worker is available. | Large databases that can't be transferred (AlphaFold ~2TB) |
| `cache` | Scheduler **prefers** workers with this dataset but dispatches elsewhere if none available. | Model weights that could theoretically be pulled on-demand |

### Fetch Datasets (`mode: fetch`)

A dataset may instead be a SquashFS file stored as a Shock node, which the worker fetches and mounts read-only into the container:

```yaml
requirements:
  DockerRequirement:
    dockerPull: vllm.sif
hints:
  gowe:ResourceData:
    datasets:
      - id: genslm-6b
        mode: fetch
        source: "shock://shock.example.org/node/0f6c8c1e-2d0a-4f3b-9c55-1a2b3c4d5e6f"
        sha256: a528d939…            # 64 lower-case hex digits
        size_bytes: 25500000000
        format: squashfs
        path: /models/hub/models--org--name
        image_src: /models--org--name
```

> **Workers.** Only a worker of this release or later with `--artifact-cache-dir`, the Apptainer runtime and the Shock host on `--shock-host` runs such a tool (it registers `artifact_formats: [sif, squashfs]` with `artifact_fetch: true`); with none online the task waits `QUEUED` (the services list shows `… can fetch squashfs data from Shock host "…"` for a service). The worker fetches each dataset into its artifact cache with the task's Shock credential, like a Shock image, checks that the file starts with the SquashFS magic, and mounts it read-only at `path` (Apptainer `--mount type=bind,source=<cached file>,destination=<path>,image-src=<image_src>,ro`). See `docs/tools/worker.md` (Artifact Cache). Until a later release, a service identity's service with a fetch dataset is refused (here at submission, and by the worker when it carries a storage credential).

**Entry** (strict keys; any other key, or `size`, is an error):

| Field | Required | Value |
|-------|----------|-------|
| `id` | yes | 1 to 64 characters of `[A-Za-z0-9._-]`, unique among the tool's datasets |
| `mode` | yes | `fetch` (any letter case, spaces trimmed) |
| `source` | yes | exactly `shock://<host>/node/<uuid>`, by the rules of a [Shock image reference](#goweimage--container-image-stored-in-shock) |
| `sha256` | yes | the file's SHA-256, 64 lower-case hex digits |
| `size_bytes` | yes | the file's size, an integer from 1 to 2^53 |
| `format` | yes | `squashfs` (the only format so far) |
| `path` | yes | the container directory the image is mounted at (rule below) |
| `image_src` | no | the directory of the image mounted at `path`, default `/` |

**`path`** must be absolute and clean (no trailing `/`, `.` or `..`), at most 1024 bytes, every component 1 to 255 characters of `[A-Za-z0-9._-]`, and lie strictly below a reserved root: `/models` for now (e.g. `/models/hub/...`). `image_src` follows the same character rule (`/` allowed). The worker also fails the task before launch when a `path` is equal to, above or below one of its own mounts of the container (the home `/var/spool/cwl`, the output directory, `/tmp`, an input mount, an `InitialWorkDirRequirement` absolute path, an `--extra-bind`/`--dataset`/`--pre-stage-dir` mount, another fetch dataset), naming both; that is a correctness check, not a security boundary.

**`image_src`.** `image_src: /` mounts the image's root at `path`. For a Hugging Face cache image with one folder `models--org--name` at its root, mount that folder at the cache path it has in the hub: `path: /models/hub/models--org--name` with `image_src: /models--org--name` (several models then compose under one `/models/hub`); with `image_src: /` at that `path` the tree would appear one level too deep.

**Registration** refuses (400, invalid gowe:ResourceData):
- any violation of the rules above; more than 8 fetch datasets in one tool; two with the same `sha256`, or whose `path`s are equal or nested; a `sha256` equal to the tool's `gowe:Image`;
- fetch entries under both `hints` and `requirements`;
- a tool whose Shock image and fetch datasets name more than one Shock host: one tool, one host;
- a tool without a container (`DockerRequirement.dockerPull`), or with `gowe:Execution.inject_bvbrc_token`;
- a fetch entry anywhere but in a `CommandLineTool`'s own document (on a workflow, a step or an ExpressionTool, at any depth), and a near-miss spelling of the key (`gowe:resourcedata`, the full URI, another prefix of the GoWe namespace) holding one;
- an entry with a fetch-only key (`sha256`, `size_bytes`, `format`, `image_src`) and another `mode` (a misspelt `mode: fecth` would otherwise make it a cache dataset).

The near-miss key and the fetch-only-key rules apply only when a document is registered or replaced: a workflow already stored with such an entry still submits.

**Submission** refuses (400, REST and web UI) a job `cwl:requirements` entry of class `gowe:ResourceData` that holds a fetch entry, or that comes with a workflow whose tools have one. A service identity's service workflow (`gowe:Service`) with a fetch dataset needs a `storage_token` whose `storage_host` is the host of every Shock artifact of the tool (the datasets, and the image when it is a Shock node; a local `.sif` with weights in Shock is the common case), else 400; the credential serves only the artifact step (see `docs/security/authentication.md`, The service artifact credential).

**Dispatch.** The scheduler reads the fetch datasets from the final merged tool and requires them equal to those of the tool as registered (a workflow, step or job requirement may not add, change or remove one); any inconsistency fails the step before a task exists. The step runs only on the `worker` executor (as with a Shock image), the preflight does not apply, and token injection is denied. A user's task gets the submitter's token for the fetch (at least 1 h left); a service identity's task (batch or service) gets its storage credential only when every Shock artifact is on `storage_host`.

**Checkout.** The task (`required_datasets` entry with `mode: fetch`, `artifact_host`, `needs_squashfs`) goes only to a worker that registered `artifact_fetch: true`, the host in `shock_hosts` and `squashfs` in `artifact_formats` (a worker that reported no formats fetches container images only). `cwl-runner` and the server's own container executors refuse such a tool. Do not downgrade the server while such tasks are queued: an older server hands them to any worker.

### Worker Side

Workers declare available datasets via:

- **`--pre-stage-dir /local_databases`** — auto-scans subdirectories (dirname = dataset ID)
- **`--dataset boltz_weights=/local_databases/boltz`** — explicit alias

The scheduler matches `gowe:ResourceData` dataset IDs against worker-reported datasets.

### Passing Reference Data to a Tool

Pass reference data either as a `string` path or as a `File`/`Directory` whose path lies below the dataset path (e.g. `{"class": "File", "path": "/local_databases/genomes/ref.fa"}`). The worker uses it in place: it is never copied, and the server neither reads it nor copies it. A `secondaryFiles` pattern (e.g. `.fai`) or a `loadListing` on such an input is resolved on the worker, from its own file system, when the step runs there; a missing required companion fails the task. This holds for a step input that passes the workflow input on unchanged (one source, no `valueFrom`, `pickValue` or `linkMerge`), and for a sub-workflow only for patterns of the input itself (not of record fields); otherwise the companions are not resolved. The server does not compute checksums of reference data. The hint's `path` only describes the dataset: it grants the server no access. Steps the server evaluates itself (an `ExpressionTool`, `when`, `valueFrom`) see reference data only below the server's `--reference-dirs` (see [server](tools/server.md)); without it they do not see the companions, contents or listings of such files, and an expression that needs them fails the step. Servers and workers should be upgraded together: an older worker does not resolve the companions the server left to it.

### Full Example

```yaml
cwlVersion: v1.2
class: CommandLineTool

$namespaces:
  gowe: https://github.com/wilke/GoWe#

hints:
  DockerRequirement:
    dockerPull: "boltz.sif"
  gowe:Execution:
    executor: worker
  gowe:ResourceData:
    datasets:
      - id: boltz
        path: /local_databases/boltz
        size: 50GB
        mode: cache
      - id: alphafold
        path: /local_databases/alphafold
        size: 2TB
        mode: prestage

baseCommand: [boltz, predict]

inputs:
  input_yaml:
    type: File
    inputBinding:
      position: 1

outputs:
  result:
    type: File
    outputBinding:
      glob: "*.cif"
```

This tool:
1. Runs in the `boltz.sif` container on a distributed worker
2. **Requires** a worker with the `alphafold` dataset (prestage)
3. **Prefers** a worker with the `boltz` dataset (cache) but can run without it

---

## `gowe:Service` — Long-running Service (Experimental)

**Experimental.** A submitted service workflow's task waits in the queue until a service-mode worker of its group
(`gowe-worker --service-mode`, see [Service Mode](tools/worker.md#service-mode-1)) takes it; that worker runs the
tool as a long-lived server (for example a model server on a GPU worker), checks its health and reports its status
until it is stopped. Services are not kept across a worker restart in this version: a worker shutdown stops them
(those still running when the 630 s shutdown wait expires are SIGKILLed before the worker deregisters), and after a
worker crash the next start of a service-mode worker on the same work directory stops what a dead worker left running,
from the state files in `<workdir>/.gowe-services` (never those of another host, another boot or a worker process
that still runs; the tasks stay RUNNING on the server until force-released). See [Server behaviour](#server-behaviour)
below.

Marks a `CommandLineTool` as a service: the worker chooses a port, passes it in the tool's `port_input` input and
checks the service's health over HTTP, on `127.0.0.1` (the service must listen on **all interfaces**, `0.0.0.0`, so
clients reach it on the advertised host; for `https` the certificate is not verified, as the check only talks to the
loopback address). A check counts only when every socket listening on that port, on any address, belongs to the
service's own processes (the launched process or a descendant). A second listener on the port by anyone makes the
service not ready (or unhealthy once ready): a visible local denial of service rather than a silent hijack. A service
with such a listener is never reported ready, and ends FAILED (`another process holds port <n>`) when that is seen in
3 consecutive checks before it was ever ready. When the worker cannot read the process information it needs (`/proc`)
the check fails (`cannot verify the listener of port <n>: ...`) without counting towards those 3; confirm on each host
that a first service becomes ready under its Apptainer set-up.

On the worker, a service differs from an ordinary tool run:

- it always uses the host network, whatever `NetworkAccess` says (the container is never started with
  `--net --network none`): it can reach services on the host's loopback interface and the network;
- there is no time limit: `ToolTimeLimit` is ignored, and a service runs until it is stopped, fails its health start
  timeout or exits;
- a task with secret inputs (`cwltool:Secrets`) is refused (FAILED before anything runs): their values can reach the
  command line. Pass secrets through `gowe:Execution.secret_env`, which sets environment variables only;
- it must run in a container (`DockerRequirement`) under Apptainer; outputs are not collected, and the process's
  stdout and stderr go to the files `gowe-service.stdout.log` / `gowe-service.stderr.log` (mode 0600) in its task
  directory (mode 0700, as are its `_tmp`, `_staging` and `_output` siblings), which the worker always keeps; the
  stderr tail reported when it ends is read from the file the worker created, whatever the service does to the name;
- the task's staging credentials (the submitter's token, its secrets) are dropped by the worker once the inputs are
  staged, not kept for the service's life;
- with a GPU worker it gets exactly the GPUs the server charged for it, also on a worker with `--concurrency 1`; a
  service that asks for none gets no GPU access.

```yaml
$namespaces:
  gowe: https://github.com/wilke/GoWe#

hints:
  gowe:Service:
    port_input: port
    scheme: http
    health:
      path: /health
      ready_path: /v1/models
      ready_contains: my-model
      start_timeout: 600      # seconds
      interval: 10
      failure_threshold: 3
    stop_grace: 30            # seconds
    weights_checksum: sha256:...
```

| Field | Type | Default | Range / rule |
|-------|------|---------|--------------|
| `port_input` | string | — (required) | Id of an input of the tool whose type is exactly `int` (not `int?`, `long` or a union); the worker sets it to the chosen port |
| `scheme` | string | `http` | `http` or `https` |
| `health.path` | string | `/health` | Starts with `/` but not `//`; printable ASCII only (0x21-0x7e: no spaces, control or non-ASCII characters); no `#`; at most 256 bytes |
| `health.ready_path` | string | none | Optional second GET; same rules as `health.path` |
| `health.ready_contains` | string | none | The `ready_path` response body must contain it; any text without control characters; at most 256 bytes; requires `ready_path` |
| `health.start_timeout` | integer (seconds) | 600 | 1..3600 |
| `health.interval` | integer (seconds) | 10 | 1..300 |
| `health.failure_threshold` | integer | 3 | 1..100 |
| `stop_grace` | integer (seconds) | 30 | 1..600 |
| `weights_checksum` | string | none | Recorded only; printable ASCII only (0x21-0x7e); at most 256 bytes |
| `gpu_memory_fraction_input` | string | none | Id of an input of the tool whose type is exactly `float` or `double`; different from `port_input`; printable ASCII only; requires `gowe:Execution.gpu_memory`. A `--gpu-share` worker sets it to the declared memory divided by the device's total memory (the largest total among several devices), rounded down to 4 decimals, when the service shares its GPUs; otherwise it is left as submitted (see [GPU memory for services](#gpu-memory-for-services)) |

Lengths are counted in bytes (UTF-8), not characters.

- Only the literal key `gowe:Service` is recognized (unlike `gowe:Execution`, no full-URI or other-prefix spelling). A
  key that looks meant as it — equal to it ignoring case, ending in `#Service`, or `<prefix>:Service` where
  `$namespaces` maps `<prefix>` to `https://github.com/wilke/GoWe#` — fails registration (400), naming the key, instead
  of being ignored. This applies on tools, steps, the workflow and inside sub-workflows.
- The hint is read from `hints` or `requirements` of the tool, or from the `hints` or `requirements` of the step that
  runs it; declaring it in both `hints` and `requirements` of the same tool or step is an error. A step's hint
  replaces the tool's as a whole (like the other step-level routing fields). The tool's own hint is still validated
  in full (keys, values, `port_input`) even when the step replaces it.
- A **step's** `hints`/`requirements` are read in map form only (`hints: {gowe:Service: {...}}`). The list form
  (`hints: [{class: gowe:Service, ...}]`) is dropped on a workflow step, as it is today for every hint there
  (`DockerRequirement`, `gowe:Execution`, ...); a tool's and the workflow's `hints` accept both forms.
- A key that is given must have a value: an empty string for `port_input`, `scheme`, `health.path` or
  `health.ready_path` fails registration (400); omit the key to use the default.
- An unknown key (also inside `health`), a value of the wrong type, a value out of range, or a `port_input` that is not
  an `int` input of the tool fails registration (400). Integers are written as integers, as for `gpu_count`; a CWL
  expression is not accepted.
- The hint is accepted only on a `CommandLineTool` run by a step of the top-level workflow (or on that step): not on the
  workflow, an `ExpressionTool`, a tool no top-level step runs, or anywhere inside a sub-workflow (on the
  sub-workflow, one of its steps, or any tool it holds, at any depth). The scheduler enforces this too: a sub-workflow
  that turns out to contain a service (for example in a workflow registered before this check) fails its step with
  `a service (gowe:Service) cannot run inside a sub-workflow`, and a task of a sub-workflow never carries the hint.
- A top-level step must reach the tool by `run: "#<id>"` (inline or packed `$graph`) for the hint to count; an external
  `run: tool.cwl` reference on the server is refused for a service tool. Register packed documents (`gowe register`
  packs them).

### Registration rule

A workflow that contains a service tool may be registered (`POST /api/v1/workflows`) or replaced (`PUT
/api/v1/workflows/{id}`) only when all of these hold:

1. the workflow has exactly one step, and that step does not scatter;
2. the step runs in a container (`DockerRequirement.dockerPull` or `gowe:Execution.docker_image`);
3. the step's `gowe:Execution.executor`, if set, is `worker` or `container` (a service always runs on the worker
   executor; `local`, `bvbrc` or any other value is refused);
4. the step names a worker group other than `default` (`gowe:Execution.worker_group`);
5. `port_input` names an `int` input of the tool;
6. `gpu_memory_fraction_input`, when given, names a `float` or `double` input of the tool and the step also states
   `gowe:Execution.gpu_memory`;
7. the caller is a server admin or a manager of that worker group.

1-6 are refused with 400, 7 with 403; an anonymous caller and a service identity (service token) are always refused.
The worker group must also be a valid group name (letters, digits, `.`, `_`, `-`, starting with a letter or digit;
else 400); names are case-sensitive, so `Default` is a group of its own, not `default`.

A change to an existing service workflow — `PUT` (new CWL or metadata only), `PATCH /api/v1/workflows/{id}/labels`,
`DELETE /api/v1/workflows/{id}`, and delete in the web UI — is refused with 403 unless the caller is a server admin or
a manager of that workflow's worker group (in addition to the usual ownership check of each route).

Registering content that is already stored returns the existing row (`deduplicated: true`) only when that row is
itself a valid service workflow; a row with the same text parsed without the service (by an older server) is not
reused, and a new row is stored.

### Server behaviour

A task created from a service step is a service task (`is_service`). The server never starts it a second time:

- **Always the worker executor.** A service step runs only on the worker executor, whatever the server's
  `--default-executor` and whether any worker is online. A server started with `--force-executor` other than `worker`,
  or a stored workflow whose step has an executor hint other than `worker` / `container`, fails the step at dispatch
  (no task is created); the store refuses a service task with any other executor. The worker-group access check
  applies as for every worker task.
- **One task per step.** If a service step is found READY while it already owns a task that is not finished (the step
  update after the task was created did not land), the scheduler adopts that task instead of creating a second one.
  The dispatch's own write of the submit outcome never puts a task a worker has already checked out back in the queue
  (compare-and-set on the state it wrote; this holds for every worker task).
- **Only for a live submission.** A service task is stored only while its submission exists and is not finished
  (COMPLETED, FAILED, CANCELLED), checked in the same transaction as the insert; a delete or cancel that lands while
  the scheduler is creating it leaves no task. A service task is handed out only while its submission exists and is
  not finished.
- **Queue and checkout.** It is offered only to a service-mode worker of its group, and a service-mode worker is offered
  only service tasks. It waits in the queue until such a worker takes it; it is never failed for lack of a capable
  worker (dispatch preflight, stuck-task detection), and a service-mode worker never counts as capacity for ordinary
  tasks. The checkout hold rule (`--checkout-hold-after`) is never applied to a service-mode worker: its running
  services do not finish, so a held service would wait forever.
- **Service-mode workers.** Service mode requires worker authentication: with it off (no static key, no database key
  ever created) a registration with `service_mode: true` is refused with 403 (`service mode requires worker
  authentication (register with a worker key that names the group)`). With it on, a worker registers with
  `service_mode: true` only with a worker key whose group list explicitly names the worker's group; a key with an
  empty group list (any group) is refused with 403, and such a key cannot adopt a keyless service-mode worker record
  either (403). `service_mode: true` also needs a valid `host_id` (an absent one, which the server groups by hostname,
  does not count): else 400 (`a service-mode worker must report a host id`).
- **GPUs.** A service-mode worker without a GPU inventory (GPU capacity unknown) is offered no task that needs a GPU.
  GPU charges follow the worker row: besides its own RUNNING tasks, a worker with an inventory and a host id has
  subtracted the GPUs charged to RUNNING services of other worker rows (online or offline) of the same `host_id` whose
  inventory shares at least one GPU UUID with its own; workers of the same host with disjoint inventories do not affect
  each other. Limit: a restarted worker registers under a new id, so its lost services stay charged to the old row
  (and are protected through this overlap rule) until they are force-released (see below); the protection is by
  inventory, not by the devices a service was actually given.
- **Shared GPUs (`gpu_share`).** A service-mode worker may register with `gpu_share: true` (`--gpu-share`). The
  server stores it only for a service-mode worker with `gpu_enabled`, a host id and a GPU inventory whose every
  device reports its total memory and has a UUID no other device has; otherwise it stores false, logs one WARN
  naming the reason and registers the worker anyway. The registration answer echoes `gpu_share` when it was
  accepted, and a resume rewrites it. A service with `gpu_memory` is handed out only to such a worker; on any other
  worker it is not offered (it waits QUEUED, never failed). Only a `gowe-worker --service-mode --gpu --gpu-share`
  sends `gpu_share`; while the service's group has no such worker, a service with `gpu_memory` waits QUEUED.

  On a `gpu_share` worker the server accounts per GPU device instead of by count, and records the devices it gives a
  GPU service in the task's `gpu_assignment` (a list of `{uuid, mem_mb}`; `mem_mb` omitted means the whole device);
  `charged_gpus` stays the number of devices. A device is held whole by a service without `gpu_memory`, or holds
  shares: a service with `gpu_memory` fits a device when the declared memory of the shares already on it, plus its
  own, plus a reserve of 1024 MiB per device, is at most the device's total memory. Shares go to a device that
  already holds a share first (so empty devices stay free for whole-GPU services), then to the tightest fit, then in
  inventory order (with `gpu_placement: spread`: a device without a GoWe hold first, whatever processes outside GoWe use on it
  as long as the share fits, then the fewest shares, then the most
  free memory, then inventory order); whole devices are the first free ones in inventory order. With `gpu_count` above 1 the service
  gets that many distinct devices with `gpu_memory` on each. A device whose fresh usage report (the worker's
  heartbeat, at most 2 minutes old) shows less free memory than the declared amount plus the 1024 MiB reserve is
  skipped for shares, so a device held by a process GoWe did not start does not get the same service again and
  again. The two bounds are combined as the smaller one, never added, so this is optimistic: device-level usage
  cannot tell a declared share that has not loaded yet from memory of a process GoWe did not start, and while a
  placed share is still loading such foreign memory is hidden behind it, so a further share can still be placed on a
  device that will not hold it. The worker's check of the free memory right before the launch is the guard for that
  case. A service-mode worker's heartbeat with `"gpu_share": false` clears a stored `gpu_share` (never sets it).
  The server counts the
  RUNNING services of this worker and of every other worker row of the same host, online or offline (and those with a
  `gpu_assignment` whose worker row was removed): by their
  `gpu_assignment` when they have one; otherwise (started before the upgrade, or by a worker without `gpu_share`) as
  holding whole the devices their worker last reported for them, or, without such a report, every device of their
  worker's inventory. So a worker restarted with `--gpu-share` while kept services run shares nothing until those
  services have reported once. Other workers keep the count rule above and see each share as one whole GPU.
- **Never retried, requeued or re-run.** `max_retries` is 0, the scheduler never marks a FAILED service for retry
  (whatever its `max_retries`) and its retry phase refuses one before archiving or clearing anything. No requeue path
  (worker removal, reaper, worker heartbeat reconcile, submission retry reset) puts a service back in the queue. A
  submission retry (`PUT /api/v1/submissions/{id}/retry`) of a submission that has a service task, or of a service
  workflow, is refused with 409, and the web UI's resume and recompute skip a service task, both with
  `a service task is not re-run; submit the service again`.
- **Completion.** A worker reports a service's end with an explicit state, `FAILED` or `SKIPPED`: a model server
  that exits has failed, so `SUCCESS` (and an omitted state) is refused with 400 (`a service does not complete; report
  FAILED, or SKIPPED after a cancel`). `SKIPPED` stands only when the submission is cancelled (or the task has a stop
  request); otherwise it is stored as `FAILED` (stderr gets `service stopped by its worker without a cancel`), so the
  submission fails. For every worker task, `/complete` accepts only `SUCCESS`, `FAILED`, `SKIPPED` or no state (decided
  from the exit code); any other state is 400.
- **No image change at submission.** A submission of a service workflow whose inputs contain the key
  `cwl:requirements` is refused with 400 (`cwl:requirements is not accepted for a service workflow`); the scheduler
  never merges job requirements into a service's tool either.
- **Worker removal.** A worker that still holds a RUNNING service task cannot be removed (worker deregistration, admin,
  group-manager and web UI removal: 409 `worker still holds N running service(s); cancel their submissions, or
  force-release them if the worker is gone`; the UI's purge of offline workers skips it).
- **Silent worker.** When the worker of a RUNNING service goes silent, the reaper marks the worker offline as usual but
  the service stays RUNNING, keeps its charged cores, memory and GPUs, and is marked lost (`service_lost_at`); the mark
  is cleared when the worker heartbeats again.
- **Status.** A service-mode worker may send, in every heartbeat, a `services` list (ignored, with a DEBUG log, from a
  worker not in service mode) with one entry per service it runs: `task_id` (at most 128 bytes of printable ASCII
  without spaces), `state` (`starting`, `ready`, `unhealthy` or `stopping`), `host`, `port`, `scheme` (`http` or
  `https`), `gpus` (`index`, `uuid`), `image_sha256`, `pid`, `ready_at` and `detail` (at most 512 bytes; control
  characters, Unicode format characters and line or paragraph separators become spaces). A list of more than 64
  entries, or a `services` value that is not a list, is ignored as a whole with a WARN; the rest of the heartbeat
  (reconcile, `cancel_tasks`, usage) is processed as usual and answered 200. An entry that fails validation is skipped
  with a WARN; the heartbeat still succeeds. The server stores an entry only for a RUNNING service task checked out by
  that worker (after the heartbeat's reconcile, so a service it has just ended is not written), stamps `updated_at`
  with its own time, and keeps the first `ready_at`. `ready_at` is taken only from an entry in state `ready` (in any
  other state a reported `ready_at` is dropped); it is the reported value, or the server's time when the entry has
  none or one earlier than the task's start. The task JSON (task and submission endpoints, SSE, web UI,
  `gowe status`) shows it as `service_status`; its `state` is shown as `lost` while the task is RUNNING and its worker
  is silent (`service_lost_at`), `stopping` while the task is RUNNING with a stop request, and `stopped` once the task
  has ended (the last status is kept, as the last known endpoint). A status can be stale: it is what the worker last
  reported, at `updated_at`; check that time before trusting it (the web UI and `gowe status` add
  `(last reported <time>)` when a reported state is more than 2 minutes old). `host` and `port` are as reported by the
  worker, which can name any host: the server checks their form only (no lookup, no connection, no check that the host
  is the worker's own).
- **Missing from the heartbeat (two strikes).** Only a heartbeat that carries `running_tasks` (an empty list included)
  is looked at for services; a heartbeat without the field (an older worker, an empty body) leaves them alone. A
  RUNNING service older than the grace period that such a heartbeat omits is marked missing (`service_missing_at`); a
  heartbeat that lists it again clears the mark; one that omits it once the mark is older than the grace period marks
  it FAILED (`service is no longer running on its worker (not in the worker's heartbeat)`), which fails its step and
  submission; a service with a stop request (see Cancel) is marked SKIPPED instead (`service stopped after a cancel
  (no longer in the worker's heartbeat)`): it stopped as asked. A worker must therefore send `running_tasks: []` when
  it runs nothing.
- **Stopping an ended service.** The heartbeat answer's `cancel_tasks` lists every task the worker reported running
  whose submission is cancelled and, for services, every one that is already finished in the database, has a stop
  request or (RUNNING) has lost its submission record, so the worker stops a service the server has ended or asked to
  stop. Independently of what the worker lists (also when `running_tasks` is absent), it lists every RUNNING service
  attributed to that worker that has a stop request or whose submission has ended in any state (cancelled, failed or
  completed) or is gone: a running service under a submission that has ended, however it ended, is told to stop.
  Ordinary tasks follow the list only (there only a cancelled submission counts).
- **Cancel = stop requested.** Cancelling a submission makes it CANCELLED and skips its steps at once, and its tasks
  that are not running as before; a QUEUED service is SKIPPED at once. A RUNNING service is not: it stays RUNNING, its
  cores, memory and GPUs stay charged to its worker, and it gets a stop request (`service_stop_requested_at`, set
  once; a second cancel changes nothing). Every heartbeat of its worker gets it in `cancel_tasks`, listed or not,
  until its worker reports the end on `/complete` (`SKIPPED`, or `FAILED`, stored as sent) or the two-strike rule above ends it
  SKIPPED; only then are its charges freed. The scheduler leaves the cancelled submission alone meanwhile (no new
  task, no re-dispatch, the submission stays CANCELLED). The cancel answer counts such services in
  `services_stopping` (not in `tasks_already_completed`), and `gowe cancel` prints `Services stopping: N (their GPUs
  stay charged until the worker confirms)`.
- **Delete refused while running.** Deleting a submission (`DELETE /api/v1/submissions/{id}`, and delete in the web
  UI) while any task of it, or of a descendant child submission, is a RUNNING service is refused with 409 (`submission
  has a running service; cancel it and wait until it has stopped, or force-release it`) and changes nothing. The
  store refuses the delete too, for a service checked out after that check; the delete has then already cancelled
  the submission's steps and tasks, so it completes the cancel (the submission becomes CANCELLED, its service gets a
  stop request, descendants are cancelled) and answers 409 `submission has a running service, so it was not deleted:
  it was cancelled and its service is stopping; delete it once the service has stopped`; if the submission had
  already ended otherwise (so the cancel did not apply), the 409 names its real state instead (`submission has a
  running service that is being stopped; the submission is COMPLETED; delete it again once the service has
  stopped`). Cancel first, wait until
  the worker has reported the service stopped, then delete.
- **Force release.** `POST /api/v1/submissions/{id}/tasks/{tid}/force-release` (`gowe admin force-release-service
  <submission-id> <task-id>`) ends a RUNNING service whose worker cannot confirm that it stopped, or has not: its
  worker went silent (`service_lost_at`), its worker record is gone, or its stop request is older than 15 minutes
  (the worker online). Only a server admin or a manager of the task's worker group may do it (not the submission
  owner by that alone); anyone else (a service identity, an anonymous caller, a user who manages no group) is
  refused with 403 before anything is looked up, and a manager of another group gets the same 403 (`only a server
  admin or a manager of the service's worker group may force-release it`). A manager who is not a server admin gets
  that same 403 for an unknown submission or task, or a task of another submission, so nothing can be probed; for a
  server admin these are 404, except that a server admin may release a task whose submission record is gone (the
  task's `submission_id` must be the one in the URL). A task that is not a service, not RUNNING, or whose worker is
  online with a younger or no stop request is refused with 409 (`the service's worker is online; cancel the
  submission, then wait 15 minutes or until the worker is marked lost`). The task becomes FAILED (SKIPPED when a stop
  was requested), its stderr gets `force-released by <user>: the worker did not confirm that the service stopped; its
  process and GPUs may still be in use` (followed by `; the worker will be told to stop it on its next heartbeat`
  when its worker record exists and is not lost), its secrets are removed, the server logs one WARN, the task
  metrics record it (a FAILED one with reason `force_release`), and its charges are freed. The answer holds only
  `id`, `state`, `external_id`, `completed_at` and `worker_notified` (when the worker is told to stop it, if it still
  reports the task: `on its
  next heartbeat`, `on its next heartbeat, if it comes back` for a lost worker, `never: its worker record no longer
  exists`). It is a bookkeeping act only: **the process may still run and hold the GPUs** on the worker's host, so
  check the host first. A worker that still lists the task is told to stop it on its heartbeat.

---

## Data Flow

```
CWL hints
  ↓ parser/extractStepHints()
model.StepHints (BVBRCAppID, ExecutorType, DockerImage, WorkerGroup, RequiredDatasets, RequiresGPU, GPUs)
  ↓ scheduler/createTaskFromStep()
model.Task.RuntimeHints
  ↓ store/CheckoutTask()
Worker matching: runtime, group, datasets (prestage=require, cache=prefer), GPU count
  ↓ worker execution
Container launched with bind mounts from --pre-stage-dir / --extra-bind
```

## Portability

| Hint | Other CWL engines | Portability |
|------|-------------------|-------------|
| `DockerRequirement` | Fully supported | Standard CWL |
| `gowe:Execution` | Safely ignored (namespaced) | GoWe-specific |
| `gowe:ResourceData` | Safely ignored (namespaced) | GoWe-specific |
| `gowe:Service` | Safely ignored (namespaced) | GoWe-specific, experimental |
| `cwltool:CUDARequirement` | Supported by cwltool | cwltool extension |

To maximize portability, always place GoWe extensions in `hints` and use `$namespaces` for `gowe:` prefixed hints (both `gowe:Execution` and `gowe:ResourceData`).
