# GoWe Worker

The GoWe worker is a remote execution agent that polls the GoWe server for tasks and executes them locally. This enables distributed workflow execution across multiple machines.

## Installation

```bash
# From source (with version tracking)
COMMIT=$(git rev-parse HEAD)
go build -ldflags "-X main.Version=$COMMIT" -o gowe-worker ./cmd/worker

# Or via Makefile (automatically embeds git commit hash)
make build

# Or install globally
go install github.com/me/gowe/cmd/worker@latest
```

The worker reports its build version (git commit hash) during registration. This is visible in the workers UI and API, useful for verifying all workers run the same binary.

## Usage

```bash
gowe-worker [flags]
```

### Flags

#### Connection & Identity

| Flag | Default | Description |
|------|---------|-------------|
| `--server` | `http://localhost:8080` | GoWe server URL |
| `--name` | hostname | Worker name for identification |
| `--group` | `default` | Worker group for targeted scheduling |
| `--worker-key-file` | `""` | File holding the authentication key sent as `X-Worker-Key` (regular file, mode 0600 or stricter, and not under `--workdir`/`--image-dir`/`--pre-stage-dir`/`--extra-bind`/`--dataset`/`--input-root` paths, which tools can read) — a per-worker key issued by an admin, or a shared static key. Key file only: `--worker-key` (argv) and `GOWE_WORKER_KEY` (environment) are refused because both are readable by same-uid host processes (`/proc/<pid>/cmdline`, `/proc/<pid>/environ`), and tools without DockerRequirement run on the host on a worker with `--allow-host-tools` |
| `--worker-key` | `""` | **Refused (any use, even with an empty value).** A key on argv is readable in `/proc/<pid>/cmdline`; the worker exits with an error pointing at `--worker-key-file` |
| `--inherit-host-env` | `false` | Degraded: tools run directly on the host (`--runtime none`) inherit the worker's full environment instead of an allow-list. WARN at start; registered as label `inherit_host_env=true` |
| `--apptainer-no-containall` | `false` | Degraded: run Apptainer without `--containall` (`--cleanenv` is kept). WARN at start; registered as label `apptainer_containall=false` |
| `--label` | none | Worker label `key=value` (repeatable; at most 6 with `--exclusive-label`, unique keys; grammar in [cwl-hints.md](../cwl-hints.md#worker-labels)). The worker takes tasks whose `gowe:Execution.labels` it carries, and still takes tasks without labels; its label tasks get no priority over other tasks. Needs worker authentication and a key whose groups name `--group`; not with `--service-mode` (start-up error). See [Worker labels](#worker-labels) |
| `--exclusive-label` | none | Exclusive worker label `key=value` (repeatable; implies `--label`): the worker takes only tasks that require every exclusive label. It refuses to start when the server's registration answer does not echo `exclusive_labels` (a server that does not know labels). See [Worker labels](#worker-labels) |
| `--allow-host-tools` | `false` | Degraded: run tools without a container (no `DockerRequirement`; legacy `_base_command` tasks on the bare runtime) directly on the host as the worker's user, which can read the worker key file, `--secret`/`--secret-file` values and other tasks' directories. Use only for trusted single-tenant groups. Without it such a task is reported FAILED before anything is staged or run, and the server (which gets `host_tools` at registration) offers the worker only tasks that name a container image, so tasks without one wait for a worker that has the flag. Required when the worker has no container runtime (`--runtime none`, or no declared runtime installed): it refuses to start otherwise. WARN at start; registered as label `host_tools=true`. See [Container runtime](#container-runtime) |
| `--runtime` | `none` | Container runtime(s), comma-separated: docker, apptainer, none. Without docker or apptainer installed, `--allow-host-tools` is required |
| `--workdir` | `$TMPDIR/gowe-worker` | Local working directory for task execution |
| `--stage-out` | `local` | Output staging mode (local, file://, http://, https://). Whatever the destination, an output is staged out only when its real path is inside the task's own directories (task dir, `_tmp`, `_staging`, `_output`) or inside an input of the job; otherwise the task fails (permanent) before anything is staged out, naming the output. A Directory output copied as a tree must not hold a symbolic link leaving them either. See [CWL-Specs](../CWL-Specs.md#322-commandoutputbinding) for the same rule at output collection and for `stdin`/`stdout`/`stderr` |
| `--poll` | `5s` | Poll interval for checking new tasks |
| `--expression-timeout` | `30s` | Wall-clock time limit for one CWL JavaScript expression evaluation (`expressionLib` included); an evaluation over it fails the task, like any expression error. `0` = no limit. See [CWL-Specs §3.9.7](../CWL-Specs.md#397-evaluation-limits) |
| `--stage-mode` | `copy` | File staging mode (`copy`, `symlink`, `reference`) |
| `--keep-task-dirs` | `false` | Retain task working directories after successful completion (failed tasks are always kept) |
| `--kept-task-dir-ttl` | `0` | Remove kept task directories (failed, cancelled, `--debug`, `--keep-task-dirs`, `.attempt-N`) whose `<dir>.kept` marker is older than this, at start-up and hourly. `0` never removes them; otherwise at least `1h` (e.g. `720h`). See [Removing kept directories](#removing-kept-directories) |
| `--report-retry-window` | `10m` | How long the worker keeps trying to report a task's result while the server is away; at least `30s`. See "Reporting results while the server is away" under [Concurrency](#concurrency) |
| `--docker-host-path-map` | `""` | Path mapping for DinD (env: `DOCKER_HOST_PATH_MAP`) |
| `--docker-volume` | `""` | Named Docker volume shared with tool containers (env: `DOCKER_VOLUME`) |
| `--input-path-map` | `""` | Input path mapping (env: `INPUT_PATH_MAP`) |

#### Container Images

| Flag | Default | Description |
|------|---------|-------------|
| `--image-dir` | `""` | Base directory for resolving relative `.sif` image paths in `DockerRequirement` |

When `--image-dir` is set and `DockerRequirement.dockerPull` ends with `.sif`, relative paths are resolved against this directory. Absolute `.sif` paths are used as-is. Non-`.sif` names are prefixed with `docker://` for registry pull.

Before launch the worker refuses (task FAILED) an image reference that starts with `-` or contains white space or a control character, a relative `.sif` name without `--image-dir`, and a relative `.sif` name that leaves the image directory by its own text (`..`). `--image-dir` confines only relative `.sif` names, and only lexically: symlinks inside the image directory are followed wherever they point (e.g. `x.sif` → `../ragstack/x.sif` or an absolute target), since the directory is the operator's. An absolute `.sif` path from a workflow is accepted as before.
Every local image (one the artifact cache did not supply; batch, token-image and service paths alike) is resolved once before launch, its symlinks followed: it must exist and be a regular file (else the task fails naming the path and `--image-dir`), neither its path nor its real path may lie in the artifact cache or in a directory a task can write (`--workdir`, a `file://` `--stage-out`, `--shared-stage-out-dir`, `--extra-bind`, `--dataset`, `--pre-stage-dir`), and Apptainer gets the real path, the same one a blessed image's digest is taken on. Such a directory reached under another host path (a bind-mount alias) is caught too: every directory on the image's real path is compared by device and inode with the cache and the task-writable directories as they were at start-up. A local image must be a regular `.sif` file; an Apptainer sandbox directory is not a supported image form.
At start-up an Apptainer worker logs one WARN when `--image-dir` itself lies in a task-writable directory or the artifact cache, or else one WARN listing (up to 10 names and a count) the top-level `*.sif` entries of `--image-dir` whose real path does; tasks naming them will be refused. These warnings never stop the start.

#### GPU Configuration

| Flag | Default | Description |
|------|---------|-------------|
| `--gpu` | `false` | Enable GPU support (passes `--nv` to Apptainer, `--gpus` to Docker). With `--concurrency` above 1, each task gets its own devices (see [GPU-enabled workers](#gpu-enabled-workers)) |
| `--gpu-id` | `""` | GPUs this worker owns: indices or UUIDs (e.g., "0", "1", "0,1", "GPU-...") - empty means all |

#### Resource Limits

| Flag | Default | Description |
|------|---------|-------------|
| `--max-mem` | `0` | Maximum memory in MiB for containers (0 = auto-detect from system) |
| `--max-cpus` | `0` | Maximum CPUs for containers (0 = auto-detect from system) |

#### Concurrency

| Flag | Default | Description |
|------|---------|-------------|
| `--concurrency` | `1` | Maximum number of tasks run at once. Must be at least 1 and not above the worker's effective CPUs |
| `--default-task-cores` | `0` | Cores charged to and given to a task that requests none, when `--concurrency` > 1 (0 = effective CPUs / concurrency, at least 1) |
| `--default-task-ram` | `0` | Memory in MiB charged to and given to a task that requests none, when `--concurrency` > 1 (0 = effective memory / concurrency) |

`--concurrency 1` (the default) is the behaviour of earlier releases: one task at a time, the next checkout only after the previous task has reported, and a tool without a `ResourceRequirement` gets the worker's whole `--max-cpus` / `--max-mem` budget.

With `--concurrency N` (N > 1) the worker checks out tasks while it has a free slot and runs them side by side; the server hands out a task only if its charge fits what is still free on the worker and its host. The **effective capacity** is `--max-cpus` / `--max-mem` (or the auto-detected values) bounded by the host's physical totals where known. A task that requests no cores / no RAM is charged a **default share**: `max(1, CPUs / N)` cores and `memory / N` MiB, or `--default-task-cores` / `--default-task-ram` when set. The share is sent at registration (`default_task_cores`, `default_task_ram_mb`); each checked-out task carries what the server charged for it (`charged_cores`, `charged_ram_mb`), and the worker gives the tool exactly that instead of the whole budget. A tool's own request is used as before. Charging is the same for legacy `_base_command` tasks and for tools run with `--runtime none`, but their limits are not enforced (as at concurrency 1); Docker applies `--cpus` / `--memory`, Apptainer only where `--apptainer-cgroups` allows it.

Startup errors: `--concurrency` below 1; `--concurrency` above the effective CPUs; `--default-task-cores` / `--default-task-ram` above the effective capacity; `--gpu` together with `--concurrency` above 1 when the GPU inventory is empty ("per-task GPU assignment needs the GPU inventory (nvidia-smi)"; see [GPU-enabled workers](#gpu-enabled-workers)). The share flags are ignored, with a WARN, at `--concurrency 1`.

**Older server.** A server that does not echo `default_task_cores` in the registration response cannot account for several tasks: the worker logs a WARN and runs with concurrency 1 and the whole budget per task. Likewise, if a checked-out task arrives without `charged_cores` (a server rolled back under a running worker), the worker logs a WARN once and runs one task at a time for the rest of the process; tasks already running continue. On a multi-task `--gpu` worker, a task without `charged_gpus` (a server that does not count GPUs) has the same effect; tasks still get only their own devices from then on.

**Reporting results while the server is away.** A result that cannot be delivered (no connection, or HTTP 5xx, 429 or 408) is sent again until `--report-retry-window` (default 10 min) has passed since the first attempt, with a delay that grows from 0.5 s to 10 s. Any other 4xx answer is final. Until then the task keeps its slot (and a service its GPUs and port) and stays in the heartbeats, so the server does not requeue it when it is back. The worker logs a WARN at the first failure, then at most one a minute, and one line when the report succeeds or the worker gives up. After giving up, the task directory is kept, the next heartbeats no longer list the task, and the server runs it again (a service is marked FAILED). A `409` on a later attempt also ends the report: the server has already stored the result and only its answer was lost, or it gave the task to another worker; the task directory is kept in both cases.

**Shutdown** (SIGINT/SIGTERM). The worker stops polling and cancels the running tasks: their tools get SIGTERM on the process group, then SIGKILL after 10 s. It waits up to 60 s for the task goroutines (logging a WARN with the ids of tasks still running when that expires), then deregisters; the server requeues the worker's RUNNING tasks. A task interrupted while staging in, running or staging out is not reported and is requeued; a task that had already finished and staged all its outputs is still reported, but a shutdown ends a longer retry of a report: at most 3 more attempts within 30 s, whatever is left of `--report-retry-window`. A result not delivered by then is lost and the task runs again. A task cancelled by the server in any of those phases is reported SKIPPED. A second signal ends the worker immediately.

**Draining.** The worker has no drain mode of its own; the server pauses it. A server admin runs `gowe admin queue pause --worker <id> --wait` (or `--group <group>`): the worker gets no new task, its running tasks go on, and the command returns when none is left. Then stop the worker. To stop all workers of a group, pause the group: only then are the group's waiting steps and tasks not failed for missing workers. A batch worker's own pause ends when it stops, because it registers as a new worker; a group pause stays until `gowe admin queue resume --group <group>`. See [Queue pause](server.md#queue-pause).

#### Host Identity

| Flag | Default | Description |
|------|---------|-------------|
| `--host-id` | `""` | Host identity reported at registration, used verbatim (1-64 chars of `[A-Za-z0-9._-]`). Empty = first 16 hex chars of the sha256 of `/etc/machine-id`, falling back to the boot id, then the hostname (the raw machine-id is never sent) |

At registration the worker also reports the host's physical CPU and memory totals (even when `--max-cpus` / `--max-mem` cap it lower), its task slots, whether the cpu / memory cgroup controllers are usable, and, with `--gpu`, the GPU inventory from `nvidia-smi` (filtered by `--gpu-id`). The server uses the capacity figures when it hands out tasks (see [Concurrency](#concurrency) and the server's capacity accounting); the number of GPUs in the inventory is the worker's GPU capacity there.

#### Service Mode

| Flag | Default | Description |
|------|---------|-------------|
| `--service-mode` | `false` | Run long-lived services (`gowe:Service` tasks) only, at most `--concurrency` (≤ 64) at once. Linux only. See [Service Mode](#service-mode-1) |
| `--service-port-range` | `20000-20999` | Ports given to services, `LO-HI` within 1024-65535, at least `--concurrency` ports; keep the ranges of workers on one host disjoint. Only with `--service-mode` |
| `--advertise-host` | hostname | Host name or address reported as the services' `host` (checked with the server's host rule). Only with `--service-mode` |
| `--keep-services` | `false` | A shutdown leaves running services running and the next start of the worker on the same `--workdir` takes them up again. Only with `--service-mode`; needs a server of GoWe 0.35.0 or later. See [Keeping services across a restart](#keeping-services-across-a-restart) |
| `--gpu-share` | `false` | Services that declare `gowe:Execution.gpu_memory` may share a GPU; the server places them by declared memory and names each service's devices and shares. Only with `--service-mode` and `--gpu`; every GPU of the inventory must report its total memory. See [Sharing a GPU between services](#sharing-a-gpu-between-services) |

#### Reference Data Pre-staging

| Flag | Default | Description |
|------|---------|-------------|
| `--pre-stage-dir` | `""` | Directory with pre-staged datasets (auto-scanned, bind-mounted into containers) |
| `--extra-bind` | `""` | Extra bind mount path (repeatable, also comma-separated) |
| `--dataset` | `""` | Dataset alias `id=path` (repeatable, also comma-separated) |

All three flags support repeated invocation and comma-separated values:

```bash
# Repeated invocation
gowe-worker --extra-bind /scratch --extra-bind /opt/licenses
gowe-worker --dataset boltz=/data/boltz --dataset chai=/data/chai

# Comma-separated
gowe-worker --extra-bind /scratch,/opt/licenses
gowe-worker --dataset boltz=/data/boltz,chai=/data/chai
```

#### Local Input Roots

| Flag | Default | Description |
|------|---------|-------------|
| `--input-root` | none | Directory local job inputs may come from (repeatable, also comma-separated; each must be an existing directory) |

A job may name a local `File` or `Directory` by path (`path`, or a `file://` / scheme-less `location`). The worker uses such an input in place: it is bind-mounted into the tool container, copied or linked during stage-in, and read for `loadContents`. With at least one `--input-root`, every local path of the job and of the tool's input defaults (records, arrays, `secondaryFiles` and `listing` entries included, an entry counting as a `File`/`Directory` whatever its `class`; a tool default's relative path taken below the tool's directory) must lie, with symlinks resolved, below one of the worker's input roots: the `--input-root` directories, `--workdir` (task directories and their staging directories), a `file://` `--stage-out` directory, `--shared-stage-out-dir`, `--pre-stage-dir`, every `--dataset` path and every `--extra-bind` path. `--image-dir` is not one. The check runs before stage-in, again after the worker resolves `secondaryFiles`, and on the merged inputs (job and tool defaults) before `loadContents` or `InitialWorkDirRequirement` read or copy anything, and every input mount (its resolved host path) is checked again before the container starts; a refused input fails the task with an error naming the input, the path and `--input-root`. A local path or location in the job itself must be absolute (the server always sends absolute ones); a relative one fails the task. Every source an `InitialWorkDirRequirement` entry is copied, linked or mounted from (a job input, an expression result, a literal entry, a listing item, their `secondaryFiles`) must pass the same rule, and copying a `Directory` for such an entry follows a symlink in it to a file outside the directory only when that file lies below a root. Remote inputs (`http(s)://`, `s3://`, `ws://`, `shock://`) are staged into the task's own directory and are not affected.

Without any `--input-root` local inputs are not confined (as before this flag existed) and the worker logs a WARN at start-up. Set it on every worker whose submitters should not reach arbitrary host paths, and list the directories real jobs use: when the server and the workers share a file system, the server's upload directory (CLI uploads arrive as absolute paths below it) and, with `--stage-out local`, the work directories of the other workers whose outputs later steps read. The worker key file must not lie below an `--input-root`.

```bash
gowe-worker --input-root /shared/gowe/uploads --input-root /shared/gowe/workers
```

The worker's own work directory (`--workdir`) is always one of its input roots, so the kept task directories of other
tasks on the same worker (failed and cancelled tasks, `--keep-task-dirs`, `gowe submit --debug`, `<task id>.attempt-N`)
lie inside the allow-list: a later job on that worker may name files in them as inputs, and a task may then emit them as
outputs. Set `--kept-task-dir-ttl` so they do not stay indefinitely, and give each trust group dedicated workers (their
own group and work directory) rather than sharing a worker between submitters who must not read each other's files.

#### Output confinement

On a worker every collected output (glob match, `cwl.output.json` entry, `outputEval` result, `secondaryFiles`,
`Directory` listing entries at any depth) and the tool's `stdin` must resolve inside the task's own directories or to an
input of the job; an output that resolves elsewhere, does not resolve (a dangling link), or is a FIFO, socket or device
fails the task. The checks run after the tool has exited. A process the tool left running could still change a link
in the task directory after its check (residual risk). Containers end with the tool: Docker and Apptainer with
`--containall` (its own PID namespace) take every process of the tool with them. A tool run on the host
(`--allow-host-tools`) or under `--apptainer-no-containall` may leave processes behind; run such workers only for
trusted single-tenant groups.

#### Secret Environment Variables

| Flag | Default | Description |
|------|---------|-------------|
| `--secret` | `""` | Secret env var `NAME=value` injected into containers (repeatable, never sent to server) |
| `--secret-file` | `""` | File with secret env vars (`NAME=value` per line, `#` comments) |

Secrets are injected into every container the worker runs. They are never sent to the server, stored in task data, or exposed in the API/UI/logs. Only secret names are logged at startup.

**Worker secrets are shared with every submitter who may use the worker's group.** Every tool the worker runs, whoever submitted it, gets every `--secret` value in its environment; there is no per-tool or per-user scoping. Log redaction masks the values in reported logs, but a tool can still write them to its output files, send them over the network, or use them. Give a worker only secrets that every user allowed to target its group (see the worker group access policy) may hold, and put workers that need a secret for a few trusted tools in a group of their own, restricted to those users.

```bash
# Inline secrets (repeatable)
gowe-worker --secret HF_TOKEN=hf_abc123 --secret API_KEY=xyz

# From a file (CLI flags override file entries with same name)
gowe-worker --secret-file /path/to/secrets.env
```

File format:
```
# HuggingFace authentication
HF_TOKEN=hf_abc123
HUGGING_FACE_HUB_TOKEN=hf_abc123
```

#### TLS Configuration

| Flag | Default | Description |
|------|---------|-------------|
| `--ca-cert` | (system) | Path to CA certificate PEM file for internal PKI |
| `--insecure` | `false` | Skip TLS verification (testing only) |

#### HTTP Stager

| Flag | Default | Description |
|------|---------|-------------|
| `--http-timeout` | `5m` | HTTP request timeout |
| `--http-retries` | `3` | Number of retry attempts |
| `--http-retry-delay` | `1s` | Initial retry delay (exponential backoff) |
| `--http-credentials` | | Path to credentials JSON file. A request carrying one of these credentials does not follow a redirect to another scheme, host or port (see [Stage-in network rule](#stage-in-network-rule)) |
| `--http-upload-url` | | URL template for StageOut uploads |
| `--http-upload-method` | `PUT` | HTTP method for uploads (PUT or POST) |
| `--staging-token-http-hosts` | (none) | Hosts that may receive the submitter's staging token over http(s): `host` or `host:port`, matched exactly and case-insensitively against the URL's host, with the scheme's default port filled in on both sides (`data.example.org` = `data.example.org:443` for https, = `:80` for http; no wildcards; `example.org` does not match `example.org:8443`). ASCII names only (`[A-Za-z0-9.-]`, a non-ASCII name in its `xn--` form) or a bracketed IPv6 address; port 1-65535 without leading zeros; anything else is a start-up error. Repeatable, also comma-separated. Sent only over `https` with TLS verification on (never with `--insecure`, which is refused together with a non-loopback entry), or `http` to a loopback IP address (`127.0.0.0/8`, `[::1]`; not `localhost`; a WARN at start-up for each such entry). Default: the token is never sent over http(s). See [Per-Task Credentials](#per-task-credentials) |
| `--stage-in-deny-private` | `false` | Also refuse http(s) staging connections to loopback (`127.0.0.0/8`, `::1`), private (RFC 1918, `fc00::/7`) and unspecified addresses. Link-local and cloud metadata addresses are always refused. See [Stage-in network rule](#stage-in-network-rule) |

#### Stage-in network rule

The http(s) stager checks every connection it makes (submitted `http://` /
`https://` inputs, every redirect hop, and `--http-upload-url` uploads) on
the **resolved** IP address, right before connecting, so a name that
resolves to a refused address and a redirect to one are refused alike:

- Always refused: link-local addresses (`169.254.0.0/16`, `fe80::/10`, also
  IPv4-mapped) and cloud metadata addresses (`100.100.100.200`,
  `fd00:ec2::254`; `169.254.169.254` is link-local).
- With `--stage-in-deny-private`, also: loopback (`127.0.0.0/8`, `::1`),
  private (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `fc00::/7`) and
  unspecified (`0.0.0.0`, `::`) addresses.
- Exempt: hosts the operator named, matched on the host and port being
  dialled: `--staging-token-http-hosts` and `--shock-host` entries (an entry
  without a port covers ports 80 and 443), the host of `--http-upload-url`,
  and `--http-credentials` entries (`host:port`, `host` on any port, or
  `*.domain`). Such a host may resolve to any address.

A refused connection fails the staging at once (no retry) with `address
refused by the worker's stage-in network rule (<reason> <address>)`; the
error does not carry the URL's path or query. Nothing is sent to a refused
address. Shock (`shock://`) and Workspace (`ws://`) staging use their own
clients and are not affected.

A request that carries a credential, the task's staging token or a
`--http-credentials` entry, does not follow a redirect to another scheme,
host or port (`redirect to another scheme, host or port refused: the request
carries a credential (to https://other.example)`), and is not retried.

#### Logging

| Flag | Default | Description |
|------|---------|-------------|
| `--log-level` | `info` | Log level: debug, info, warn, error |
| `--log-format` | `text` | Log format: text, json |
| `--debug` | `false` | Shorthand for `--log-level=debug` |

#### S3 Staging

| Flag | Default | Description |
|------|---------|-------------|
| `--s3-endpoint` | `""` | S3-compatible endpoint (e.g., `minio.example.com:9000`) |
| `--s3-region` | `us-east-1` | S3 region |
| `--s3-access-key` | `""` | S3 access key (env: `AWS_ACCESS_KEY_ID`) |
| `--s3-secret-key` | `""` | S3 secret key (env: `AWS_SECRET_ACCESS_KEY`) |
| `--s3-bucket` | `""` | Default S3 bucket for stage-out |
| `--s3-path-style` | `false` | Use path-style addressing (required for MinIO) |
| `--s3-disable-ssl` | `false` | Disable SSL (local development only) |

**Example: MinIO setup**

```bash
gowe-worker \
  --server http://gowe-server:8080 \
  --stage-out s3://my-bucket/outputs \
  --s3-endpoint minio.example.com:9000 \
  --s3-access-key minioadmin \
  --s3-secret-key minioadmin \
  --s3-path-style \
  --s3-disable-ssl
```

#### Shock Staging

| Flag | Default | Description |
|------|---------|-------------|
| `--shock-host` | (none) | Shock hosts the worker may stage through: `host` or `host:port`, same form and matching as `--staging-token-http-hosts` (exact, case-insensitive, default port implied); repeatable, also comma-separated; the first is the default host for `shock://<node id>`. Without it the worker has no Shock staging |
| `--shock-token` | | **Refused** (any use), and so is `SHOCK_TOKEN` in the environment, `--env`/`--env-file` and `--secret`/`--secret-file`: a worker holds no Shock credential of its own |
| `--shock-use-http` | `false` | Use HTTP instead of HTTPS; start-up error unless every `--shock-host` is a loopback IP address (`127.0.0.0/8`, `[::1]`; not `localhost`), and a WARN at start-up for each such entry (any local process, a tool included, that binds the port receives users' tokens) |
| `--artifact-cache-dir` | (none) | Cache for container images stored as Shock nodes (`gowe:Image`) and SquashFS datasets fetched from Shock (`gowe:ResourceData` `mode: fetch`). With the Apptainer runtime and at least one `--shock-host` the worker registers `artifact_fetch: true`, `artifact_formats: [sif, squashfs]` and the normalised `--shock-host` list and runs such tools; without it, it does not (another runtime keeps the cache but advertises nothing, INFO). Refused with `--apptainer-no-containall`. Location rules: see [Artifact Cache](#artifact-cache-container-images-from-shock) |
| `--artifact-cache-size` | `0` | Size limit of the cached entries, e.g. `200GiB` (`B`, `KiB`, `MiB`, `GiB`, `TiB`; `0` = no limit, start-up WARN) |
| `--artifact-cache-min-free` | `0` | Free space to keep on the cache's file system, e.g. `50GiB` (`0` = none) |
| `--artifact-cache-max-age` | `0` | Remove entries unused for longer (`0` = never; else at least `1h`) |

Shock staging uses **only the credential that comes with the task** (the
submitter's token, attached by the scheduler when the task has a `shock://`
input or destination), sent as `Authorization: OAuth <token>` and only to
the hosts on `--shock-host`. A task of a GoWe service identity (which has no
provider token) can carry instead the service's own Shock secret, its
*storage credential* (`RuntimeHints.StagerOverrides.StorageCredential`,
submitted with the job as `storage_token`), bound to one Shock host
(`StorageCredentialHost`, the submission's `storage_host`): when present, the
Shock handler uses it (else the submitter's token) and sends no request at
all to any other host, also one on `--shock-host`; a task whose storage
credential has no host or a host not on `--shock-host`, or whose Shock
destination or any Shock input names another host, is FAILED before
anything runs. The http(s) and `ws://` stagers never
get it, a tool never gets it (no injection, whatever the blessing), it is in
every redaction mask the token is in (reported stdout/stderr, error messages,
outputs, stage-out log lines) and dropped when the task ends; a
`gowe:Service` task carrying one is FAILED before it starts unless it only
fetches the service's Shock artifacts (Shock container image, fetch
datasets), all on its host (see Service Mode: dropped right after the
artifact step, before the stage-in). There is no
anonymous Shock traffic: a task with a `shock://` input or destination but
neither credential is FAILED before anything runs. Every request is checked before it is sent (also node reads, deletes
and redirects; a redirect to another scheme, host or port is refused). The
worker's `--ca-cert` applies; with `--insecure` the token is never sent over
https (such a request fails), and the worker refuses to start with
`--insecure` and a `--shock-host` that is not a loopback IP address, or a
loopback one without `--shock-use-http`.

- **Inputs**: a `shock://host/node/<uuid>` (or `shock://<uuid>`) File is
  downloaded into a fresh directory below the task's `_staging` directory
  (never the tool's working directory), under its CWL `basename` (else the
  node id); a `shock://` secondaryFile of such a File goes into the same
  directory. The download is bounded by the node's reported size (more bytes
  stop it, fewer fail it) and goes through an exclusive temporary file. A
  task with a `shock://` input or destination that this worker cannot serve
  (no `--shock-host`, host not listed) is FAILED before anything runs. For
  every scheme, a basename that names a path inside a staged Directory (its
  own and its listing's) must be a plain file name, or the task fails.
  Stage-in is confined to the task's directories for every scheme: any
  remote File (`http(s)://`, `s3://`, `ws://`, `shock://`) goes into a fresh
  directory below `_staging`, its remote secondaryFiles beside it; a remote
  secondaryFile (or rebuilt secondary Directory) of a local File is staged
  below `_staging` too and linked with the File into one fresh directory
  there, never written next to the File's own path. The name a remote File
  is staged under (the last segment of its location, or its Shock basename)
  and a file literal's basename must be plain file names, or the task fails;
  so must every non-empty `basename` of a File or Directory anywhere in the
  job (checked before anything is staged). A Directory rebuilt from its
  listing goes into a fresh directory of its own below `_staging`; two
  entries of one listing may not share a name (the task fails).
- **Outputs**: uploaded only when the submission's `output_destination` is
  `shock://<host>` (host on `--shock-host`); `--stage-out shock://` is
  refused at start-up, and so is an `--http-credentials` entry for a Shock
  host. Only files whose real path (symbolic links resolved) is inside the
  task's own directories (task dir, `_tmp`, `_staging`, `_output`) are
  uploaded. Each file gets a node (attributes `submission_id`, `task_id`,
  `step_id`, `relpath`, `gowe_role` = `output`/`intermediate`; intermediate
  outputs expire after the server's `--shock-intermediate-expiration`), then
  the file is streamed into it; size and sha256 (or md5) are verified, a
  failed upload deletes the node. A `Directory` output keeps a listing (its
  files are uploaded, it loses its local path; an empty Directory keeps an
  empty listing); one without a listing gets a deep listing built by the
  worker. Every refusal (a file or Directory outside the task's directories,
  a link out of them, two outputs claiming one destination) is found before
  the first upload and fails the task (permanent). If an upload fails the
  task is FAILED (retryable) and the nodes the attempt already uploaded are
  deleted (best effort). Legacy `_base_command` tasks cannot use a
  `shock://` destination.
- Transfers have no total time limit: a request that makes no progress for
  5 minutes fails; 5xx, 408, 429 (and 503 with `Retry-After`) and network
  errors are retried, other 4xx are not (a 4xx on a retried upload first
  checks whether the earlier attempt stored the file: same size and
  checksum = done).
- **Known limits**: a step run by the local executor, or an ExpressionTool,
  does not upload to Shock (its outputs stay local paths; the submission's
  output state is `skipped`). A workflow's default `shock://` locations are
  fetched with the runner's token: run only workflows you trust and list only
  Shock hosts you trust (as with `ws://`). A lost reply to a node creation can
  leave an empty orphan node. A storage credential has no expiry and is sent
  to its one storage host only, so the service's secret should be valid for
  that Shock host only; the operator of a worker group sees the
  storage credentials of the tasks it runs, like users' tokens. An output is intermediate (it expires) only
  when every step consuming it is pinned to the worker executor (its
  `gowe:Execution` hint says `executor: worker`, or the server forces or
  defaults to the worker executor); a step that is merely auto-promoted
  (DockerRequirement) or names only a `worker_group` does not count: the
  outputs it consumes stay final and never expire. Also:
  - Under a `shock://` destination an output that is (a link to) a file
    outside the task's own directories fails the task. Typical case: an
    input from shared storage that the tool exposes again as an output
    (index-in-place, an `outputEval` pass-through of a local input).
  - An input that came from Shock and is passed through as an output is
    uploaded again, as a new node.
  - If the final report to the server fails and the task is re-queued, the
    nodes uploaded by that attempt remain.
  - A `Directory` output is one node per file (three requests each); there is
    no cap on the number of files.

#### Workspace Staging (BV-BRC)

| Flag | Default | Description |
|------|---------|-------------|
| `--workspace-stager` | `false` | Enable `ws://` workspace staging for BV-BRC files |
| `--workspace-url` | `""` | BV-BRC Workspace service URL (default: production) |

When enabled, the worker can stage files in/out of BV-BRC workspaces using `ws://` URIs. Authentication tokens are passed per-task from the submission's user token.

```bash
# Worker with workspace staging
gowe-worker --server http://localhost:8080 --runtime apptainer \
  --workspace-stager --image-dir /scout/containers/

# Worker with workspace stage-out
gowe-worker --server http://localhost:8080 --runtime apptainer \
  --workspace-stager --stage-out ws:// --image-dir /scout/containers/
```

#### Shared Filesystem Staging

| Flag | Default | Description |
|------|---------|-------------|
| `--shared-fs` | `false` | Enable shared filesystem stager |
| `--shared-path-map` | `""` | Path mapping: `host1=local1:host2=local2` |
| `--shared-stage-out-dir` | `""` | Shared filesystem stage-out directory |

Files uploaded to a server with `--upload-backend local` live in the server's upload directory, which the server keeps
private to its own Unix account (mode 0700, and a 0700 folder per upload). A worker that reads such uploads as
`file://` inputs from a shared file system must run under the server's Unix account (same uid); under another account
the stage-in of an upload fails with a permission error.

## Examples

### Basic worker

```bash
# Connect to local server with default settings
gowe-worker

# Connect to remote server
gowe-worker --server https://gowe.example.com:8080
```

### Named worker

```bash
# Give the worker a descriptive name
gowe-worker --name "compute-node-01"

# Useful for identifying workers in logs and monitoring
gowe-worker --name "gpu-worker-a100"
```

### Worker groups and authentication

Workers can be organized into groups for targeted task scheduling:

```bash
# Join a specific worker group with authentication
gowe-worker \
  --server http://gowe-server:8080 \
  --name "gpu-node-01" \
  --group "gpu-workers" \
  --worker-key-file /etc/gowe/worker.key   # mode 0600

# Join the default group
gowe-worker \
  --server http://gowe-server:8080 \
  --worker-key-file /etc/gowe/worker.key
```

The server validates worker keys against its configuration (see server.md). Tasks can target specific groups, and workers only receive tasks matching their group.

### Worker labels

A worker may carry labels that tasks can require (`gowe:Execution.labels`, see
[cwl-hints.md](../cwl-hints.md#worker-labels)):

```bash
# The one loader of group qdrant: takes only tasks that require role=qdrant-loader
gowe-worker --group qdrant --worker-key-file /etc/gowe/qdrant.key \
  --exclusive-label role=qdrant-loader

# A labelled worker that also takes the group's other tasks
gowe-worker --group gpu --worker-key-file /etc/gowe/gpu.key --label gpu.model=a100
```

- The labels are sent at registration (`route_labels`, `exclusive_labels`) and checked by the server: invalid
  labels are a 400, and labels need worker authentication with a key whose groups explicitly name the
  worker's group (403 otherwise; a key with an empty group list may not claim labels). A worker removed by an
  admin sends them again when it is restarted and registers anew.
- The server echoes both lists. Without the echo (a server that does not know labels) an exclusive worker
  refuses to start (non-zero exit); a worker with plain labels logs one WARN and runs as an unlabelled worker.
- An exclusive worker also reports a task FAILED, before staging, when the task does not require all its
  exclusive labels (defence in depth).
- To scale a labelled role, start another worker with the same label. A task that requires labels waits for
  such a worker with no fallback.
- Upgrade the server before starting labelled workers, and **never downgrade the server while exclusive
  workers run**: an older server ignores the labels and would hand them every task of their group.
- `gowe worker-groups workers <group>` shows the labels (LABELS column, exclusive ones marked `*`).

### Worker keys

A worker authenticates by sending its key in the `X-Worker-Key` header (via `--worker-key-file`; argv and environment forms are refused). GoWe supports two kinds of keys, and validates against both:

| Kind | Source | Lifecycle | At-rest storage |
|------|--------|-----------|-----------------|
| **Per-worker key** (recommended) | Minted by an admin through the API and handed to one worker | Individually issued, disabled, expired, and revoked without touching other workers | Only the SHA-256 **hash** is stored; the raw secret is shown once at issuance |
| **Static key** | `--worker-keys` JSON file or `GOWE_WORKER_KEYS` env on the server | Edited by changing the config and restarting | Plaintext in config, unless stored as a `sha256:<hex>` hash entry |

Per-worker keys are the hardened path: because each worker holds a distinct, individually-revocable secret, a single compromised worker can be rotated out (`DELETE`) without disrupting the fleet.

**Issuing a key (admin):**

```bash
# Mint a key scoped to the "esmfold" group. The raw key is returned ONCE.
curl -s -X POST http://gowe-server:8080/api/v1/admin/worker-keys \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"label":"gpu-node-01","groups":["esmfold"],"description":"A100 box","expires_at":"2026-12-31T00:00:00Z"}'
# => {"data":{"key":"gwk_XXXXXXXX...","worker_key":{"id":"wk_...","key_prefix":"gwk_XXXXXX",...}}}
```

Hand the returned `key` to exactly one worker:

```bash
# write the key to a 0600 file (never pass it on argv or in GOWE_WORKER_KEY: the worker refuses both)
install -m 600 /dev/null /etc/gowe/worker.key && printf '%s' "gwk_XXXXXXXX..." > /etc/gowe/worker.key
gowe-worker --server http://gowe-server:8080 --group esmfold --worker-key-file /etc/gowe/worker.key
```

**Managing keys (admin):**

```bash
# List keys (hashes and raw secrets are never returned)
curl -H "Authorization: Bearer $ADMIN_TOKEN" http://gowe-server:8080/api/v1/admin/worker-keys

# Temporarily disable a key (reversible)
curl -X PATCH -H "Authorization: Bearer $ADMIN_TOKEN" -H "Content-Type: application/json" \
  -d '{"disabled":true}' http://gowe-server:8080/api/v1/admin/worker-keys/wk_...

# Permanently revoke a leaked key (irreversible)
curl -X DELETE -H "Authorization: Bearer $ADMIN_TOKEN" \
  http://gowe-server:8080/api/v1/admin/worker-keys/wk_...
```

If a worker's key is revoked or expires, its next poll/heartbeat is rejected with `401`; the server's reaper eventually marks it offline and requeues its in-flight tasks. Revoking a key does not stop a task already running on the worker.

**Offline workers and retiring a worker:** a worker that sends no heartbeat for 30 s is marked offline and stays in the worker list (so operators see which worker stopped) until it is removed; a heartbeat brings it back online. To retire a worker: stop it on its host (or revoke its key), wait until it is offline, then remove it with `gowe worker-groups remove-worker <group> <worker-id>` (group managers and server admins) or `gowe admin remove-worker <worker-id>`. The server removes only a worker that is offline and has sent no heartbeat for 3 x the worker timeout (90 s). A worker process that is still running when it is removed (it had not reached the server for 90 s) does **not** register again by itself: its heartbeats, polls and task reports are answered `404` from then on, and it must be restarted. A removed worker that is started again with a valid key registers again as a new worker. The server records the address each registration and heartbeat came from (`peer_addr`, shown to admins and group managers, and in the server's `worker registered` log line; a heartbeat over a unix-socket listener keeps the stored address); behind a reverse proxy it is the proxy's address. See [server.md, Offline workers and removing them](server.md#offline-workers-and-removing-them).

**Open access for dev:** if no keys are configured at all (no static config **and** no minted keys), worker endpoints are open. This is convenient for local/dev but production deployments SHOULD configure keys (see `SPECIFICATION.md` §13.3).

### GPU-enabled workers

Enable GPU support for containerized workloads:

```bash
# Single GPU worker (uses all available GPUs)
gowe-worker \
  --server http://gowe-server:8080 \
  --runtime apptainer \
  --gpu

# Worker bound to specific GPU (for multi-GPU machines)
gowe-worker \
  --server http://gowe-server:8080 \
  --runtime apptainer \
  --gpu \
  --gpu-id 0 \
  --name "gpu-worker-0" \
  --group "gpu-0"
```

For Apptainer, `--gpu` passes the `--nv` flag for NVIDIA GPU passthrough.
For Docker, `--gpu` passes `--gpus all` or `--gpus "device=N"` (for a list,
`--gpus "device=0,1"`: the double quotes are part of the argument, since
Docker parses the value as CSV). With `--gpu-id`, tools that run on the host
or under Apptainer get `CUDA_VISIBLE_DEVICES=<ids>` and
`CUDA_DEVICE_ORDER=PCI_BUS_ID`, so an index means the same device to CUDA as
to `nvidia-smi`; Docker renumbers the devices it passes in, so no
`CUDA_VISIBLE_DEVICES` is set there.

At `--concurrency 1` every task gets the worker's whole GPU configuration
(all GPUs, or the `--gpu-id` list), whether it asked for a GPU or not.

#### Several tasks at once on a GPU worker

With `--gpu` and `--concurrency N` (N > 1), each task gets exactly its own
devices:

- The worker needs the GPU inventory (`nvidia-smi`, filtered by `--gpu-id`)
  and refuses to start without it.
- The server charges each task its GPU count (`gpu_count`, `CUDARequirement`,
  or 1 for `gpu: true`; see the CWL hints) against the worker's inventory and
  hands out a task only when its GPUs are free (`charged_gpus`, see the
  server's capacity accounting). Exception: on a service-mode worker whose
  registration the server accepted as `gpu_share` (`--gpu-share`, with the
  worker change of the same release) the server accounts per device and
  names the devices, whole or as a share of the declared `gpu_memory`, in
  the task's `gpu_assignment` (see "Shared GPUs" in the `gowe:Service`
  server behaviour of the CWL hints). The server's placement uses declared
  memory and, when fresh, the reported usage minus a 1024 MiB reserve; it
  cannot tell a share still loading from memory of a process GoWe did not
  start, so it can still over-place a device in that case, and the
  worker's free-memory check before the launch is the guard. Only a worker started
  with `--gpu-share` reports `gpu_share`; while the group has none, a
  service with `gpu_memory` waits QUEUED.
- The worker assigns the task that many devices of its inventory, in
  inventory order, identified by UUID (by index only if the inventory has no
  UUID), and logs `GPU devices assigned` with the task id. Docker gets
  `--gpus "device=<uuids>"`; host tools and Apptainer get
  `CUDA_VISIBLE_DEVICES=<uuids>` and `CUDA_DEVICE_ORDER=PCI_BUS_ID`.
- A task that needs no GPU runs without GPU access: no `--gpus`, no `--nv`,
  and `CUDA_VISIBLE_DEVICES=` (empty).
- If a device is still held by a task whose process outlived its charge on
  the server, the new task waits for it (WARN once), at most 60 s, then fails.
- Devices are released when the task's goroutine ends, on every path.

**Isolation.** Only Docker isolates: it passes in only the assigned device
nodes. Apptainer `--nv` exposes every device node of the host, so
`CUDA_VISIBLE_DEVICES` is advisory there (a tool that ignores it, or resets
it, can open any GPU); the same holds for tools run on the host.

**Worker groups.** A multi-task GPU worker in the `default` group also takes
CPU-only tasks, which then occupy slots (and CPU/RAM) that GPU tasks could
use. Run GPU workers in a dedicated group (`--group gpu`) and route GPU tools
there with `gowe:Execution.worker_group`.

**Several workers on one host** must own disjoint GPUs (`--gpu-id`): each
worker hands out its own inventory and does not know the other's. The server
logs a WARN when a GPU worker registers with GPU UUIDs that another online
worker on the same host also reports.

### Multi-GPU deployment (8 GPUs example)

For a machine with 8 GPUs, start 8 workers each bound to one GPU:

```bash
#!/bin/bash
# start-gpu-workers.sh - Start 8 workers, one per GPU

SERVER="http://localhost:8080"
WORKDIR="/scratch/gowe"

for GPU_ID in {0..7}; do
  gowe-worker \
    --server "$SERVER" \
    --runtime apptainer \
    --gpu \
    --gpu-id "$GPU_ID" \
    --name "gpu-worker-$GPU_ID" \
    --group "gpu-$GPU_ID" \
    --workdir "$WORKDIR/worker-$GPU_ID" \
    --poll 2s \
    --log-format json \
    > /var/log/gowe/worker-$GPU_ID.log 2>&1 &

  echo "Started worker gpu-worker-$GPU_ID on GPU $GPU_ID (PID $!)"
done

echo "All workers started. Check status with: curl $SERVER/api/v1/workers | jq"
```

**Key considerations for multi-GPU setups:**

1. **Separate work directories** - Each worker needs its own `--workdir` to avoid conflicts; `--kept-task-dir-ttl` removes nothing while another worker process uses the same work directory (see [Removing kept directories](#removing-kept-directories))
2. **GPU isolation** - Use `--gpu-id` to bind each worker to exactly one GPU
3. **Worker groups** - Use distinct groups (gpu-0, gpu-1, ...) for targeted scheduling
4. **Memory** - Ensure sufficient RAM per worker (protein folding needs 16-32GB per GPU)
5. **Logging** - Direct logs to separate files for easier debugging

**Alternative: Round-robin scheduling**

If all GPUs are equivalent and you don't need targeted scheduling, use a single worker group:

```bash
for GPU_ID in {0..7}; do
  gowe-worker \
    --server "$SERVER" \
    --runtime apptainer \
    --gpu \
    --gpu-id "$GPU_ID" \
    --name "gpu-worker-$GPU_ID" \
    --group "gpu-workers" \  # Same group for all
    --workdir "$WORKDIR/worker-$GPU_ID" &
done
```

Tasks targeting the "gpu-workers" group will be distributed across all 8 workers.

### Container runtime

Workers advertise their runtime capabilities to the scheduler. The scheduler only
dispatches tasks to workers that can execute them: tasks with `DockerRequirement`
are only sent to workers with a container runtime (`docker` or `apptainer`).

A worker can advertise multiple runtimes as a comma-separated list. A task
without `DockerRequirement` (a bare or host tool) would run directly on the
worker host as the worker's user; a worker runs one only when started with
`--allow-host-tools`. The worker reports this at registration (`host_tools`),
and the server offers a worker without it only tasks that name a container
image (a `DockerRequirement` `dockerPull` or `gowe:Execution.docker_image`);
the others wait for a worker that has the flag. A worker of an older release
reports nothing and is offered both kinds, as before. A task that reaches a
worker without the flag anyway (an older server, or a tool with
`gowe:Execution.docker_image` but no `DockerRequirement`, which the worker
runs on the host) is reported FAILED before anything is staged or run.
`none` next to a container runtime changes nothing: `none,apptainer` behaves
like `apptainer`.

| `--runtime` value | Container tasks | Bare tasks |
|---|---|---|
| `none` | Skipped | Only with `--allow-host-tools` (required to start) |
| `docker` | Yes (Docker) | Only with `--allow-host-tools` |
| `apptainer` | Yes (Apptainer) | Only with `--allow-host-tools` |
| `none,apptainer` | Yes (Apptainer) | Only with `--allow-host-tools` |

```bash
# Use Docker for containerized tasks
gowe-worker --runtime docker

# Use Apptainer for HPC environments
gowe-worker --runtime apptainer

# Apptainer with local SIF images
gowe-worker --runtime apptainer --image-dir /scout/containers/

# No containers - only bare execution (DockerRequirement tasks are skipped)
gowe-worker --runtime none --allow-host-tools

# Apptainer, and also tools without a container on the host
gowe-worker --runtime none,apptainer --allow-host-tools
```

### Custom work directory

```bash
# Use a specific directory for task execution
gowe-worker --workdir /scratch/gowe

# Use fast local storage
gowe-worker --workdir /nvme/gowe-work
```

### Polling configuration

```bash
# Poll every 10 seconds (reduce server load)
gowe-worker --poll 10s

# Poll every second (faster response, higher load)
gowe-worker --poll 1s
```

### Production configuration

```bash
# Full production setup
gowe-worker \
  --server https://gowe.example.com:8080 \
  --name "worker-$(hostname)" \
  --runtime docker \
  --workdir /var/lib/gowe/work \
  --poll 5s \
  --log-format json \
  --log-level info
```

### HTTP staging with custom CA

```bash
# Internal infrastructure with private CA
gowe-worker \
  --server https://internal-gowe:8080 \
  --ca-cert /etc/pki/internal-ca.pem \
  --http-credentials /etc/gowe/creds.json \
  --http-upload-url "https://minio.internal:9000/outputs/{taskID}/{filename}" \
  --runtime docker
```

## Architecture

### Registration

When the worker starts, it registers with the server:

1. Sends registration request with name, hostname, group, and capabilities
2. Server validates worker key against allowed groups
3. Receives a worker ID from the server
4. Begins polling for tasks

If `--worker-key` is provided, the worker sends it in the `X-Worker-Key` header. The server validates it against per-worker keys (hashed at rest) and static keys; see [Worker keys](#worker-keys).

### Task Lifecycle

```
┌─────────┐     ┌─────────┐     ┌─────────┐
│ Server  │────>│ Worker  │────>│ Runtime │
│ (poll)  │<────│ (claim) │<────│ (exec)  │
└─────────┘     └─────────┘     └─────────┘
     │               │               │
     │   1. Poll     │               │
     │<──────────────│               │
     │               │               │
     │   2. Task     │               │
     │──────────────>│               │
     │               │   3. Execute  │
     │               │──────────────>│
     │               │               │
     │               │   4. Result   │
     │               │<──────────────│
     │   5. Report   │               │
     │<──────────────│               │
     └───────────────┴───────────────┘
```

### Per-Task Credentials

Tasks include the submitting user's token in `RuntimeHints.StagerOverrides.HTTPCredential`. This enables:

- Downloading inputs from authenticated data services (BV-BRC Workspace, MG-RAST, etc.)
- Uploading outputs using the user's identity
- Running external jobs under the user's account

The worker uses this token for `ws://` (BV-BRC Workspace) staging, for
`shock://` staging only towards the hosts on `--shock-host` (see
[Shock Staging](#shock-staging); a service identity's storage credential,
`StagerOverrides.StorageCredential`, takes its place there, towards its one
storage host only, and is used for nothing else), and for `http://`/`https://` staging
**only towards the hosts listed in `--staging-token-http-hosts`**:

- The token is added to a request only when the request's host (`host` or
  `host:port` as written in the URL) is on the list, compared exactly and
  case-insensitively, and the request uses `https` (or `http` to a loopback
  IP address). With the default empty list it is never sent over http(s).
- The scheme's default port is filled in on both sides: the entry
  `data.example.org` matches `https://data.example.org:443/...`, and the
  entry `data.example.org:443` matches `https://data.example.org/...`
  (likewise `host` and `host:80` for `http`). Other ports must match exactly.
- Host names are ASCII only: an entry must be `[A-Za-z0-9.-]` (no empty
  label, no leading or trailing `.` or `-`; give a non-ASCII name in its
  `xn--` form) or a bracketed IPv6 address, optionally with `:port`
  (1-65535, no leading zeros); anything else stops the worker at start-up.
  A URL whose host has non-ASCII characters or a `%` escape never gets the
  token.
- With `--insecure` (TLS verification off) the token is never sent over
  `https`. The worker refuses to start with `--insecure` and a
  `--staging-token-http-hosts` entry that is not a loopback IP address.
- Loopback means an IP literal: `127.0.0.0/8`, `[::1]` (or IPv4-mapped
  `[::ffff:127.x.y.z]`). `localhost` is a name (its address depends on the
  resolver), so it gets the token over `https` only. Plain http to a loopback
  port has no server authentication: any local process that binds the port
  receives the token. Do not list a loopback port on a worker that runs tools
  on the host (`--runtime none`, or tools without `DockerRequirement`); the
  worker logs a WARN at start-up for each loopback entry.
- Otherwise the request goes out without the token, using the per-host
  credentials from `--http-credentials` if any, as for a task without a
  token. The worker then logs a WARN `staging token not sent (not in
  --staging-token-http-hosts)` (or `(plain http to a host that is not a
  loopback IP address)`, `(https with TLS verification off: --insecure)`)
  with the host only, once per host in each of the task's stage-in and
  stage-out.
- A server that needs the token then usually answers 401 or 403. The
  staging error then reads, for example, `HTTP 401; staging token not sent to
  data.example.org (not in --staging-token-http-hosts)` (host only): add the
  host to the flag if it should get the token.
- A request carrying the token does not follow a redirect to another scheme,
  host or port: the request fails with `redirect to another scheme, host or
  port refused ... (to https://other.example)` (scheme and host only, never
  the target's path or query), and is not retried. The same holds for a
  request carrying a `--http-credentials` credential. Redirects within the
  same scheme, host and port, and redirects of requests without any
  credential, are followed (subject to the
  [stage-in network rule](#stage-in-network-rule)).

The task's `HTTPHeaders` override is applied to every request as before.

```bash
gowe-worker --server https://gowe.example.org \
  --staging-token-http-hosts data.example.org,files.example.org:8443 \
  ...
```

### Working Directory Structure

```
$WORKDIR/
├── task_abc123/
│   ├── work/           # Execution directory
│   ├── inputs/         # Staged input files
│   ├── outputs/        # Output files
│   ├── stdout.txt      # Captured stdout
│   └── stderr.txt      # Captured stderr
└── task_def456/
    └── ...
```

## Runtime Modes

Workers declare their runtime capabilities at registration. The scheduler
uses this to match tasks to capable workers.

### none (default)

Executes commands directly on the host system, so it needs
`--allow-host-tools` (the worker refuses to start without it). Tasks with
`DockerRequirement` are **not dispatched** to `none`-only workers — they stay
queued until a container-capable worker picks them up.

```bash
gowe-worker --runtime none --allow-host-tools
```

### docker

Executes containerized tasks via Docker. Handles bare tasks (no
`DockerRequirement`) by running commands locally only with
`--allow-host-tools`. Requires Docker daemon running and user in docker group.

```bash
gowe-worker --runtime docker
```

### apptainer

Executes containerized tasks via Apptainer (Singularity). Handles bare tasks
only with `--allow-host-tools`. Suitable for HPC clusters and rootless
container execution.

```bash
gowe-worker --runtime apptainer
```

### Multi-runtime

Workers can advertise multiple runtimes. The scheduler dispatches container
tasks only to workers with a container runtime; bare tasks only to workers
started with `--allow-host-tools` (or of an older release). At execution time,
the worker selects the appropriate runtime per task.

```bash
# Can handle both bare and Apptainer tasks
gowe-worker --runtime none,apptainer --allow-host-tools
```

## Service Mode

**Experimental.** A worker started with `--service-mode` runs long-lived services: tasks of workflows whose tool
carries the [`gowe:Service`](../cwl-hints.md#goweservice--long-running-service-experimental) hint, for example a
model server on a GPU node. It runs services only, and only such a worker runs them (the server offers each kind only
to its own workers; a worker that gets the other kind anyway reports it FAILED without running it: `this worker runs
services only` / `this worker does not run services`).

```bash
gowe-worker --server https://gowe.example.org --group llm \
  --runtime apptainer --image-dir /scout/containers \
  --worker-key-file /etc/gowe/worker.key \
  --service-mode --concurrency 2 --gpu \
  --service-port-range 20000-20099 --advertise-host gpu01.example.org
```

**Start-up requirements** (the worker refuses to start otherwise, with a message naming the problem):

- Linux (the worker checks through `/proc` that a service's port is held by the service; refused on other systems);
- `--runtime apptainer` and no other runtime (not `none`, not `docker`), and the `apptainer` executable on `PATH`
  (`singularity` alone is not enough: a service is launched as `apptainer`);
- `--worker-key-file`: the server accepts service mode only with worker authentication, from a key whose groups
  name the worker's group;
- a host id (derived or `--host-id`);
- `--concurrency` at most 64 (the most service statuses the server reads from one heartbeat);
- with `--gpu`, a GPU inventory from `nvidia-smi` in which every GPU has a UUID, also at `--concurrency 1` (when this
  fails, it is the error given, also above concurrency 1);
- neither `--inherit-host-env` nor `--apptainer-no-containall`;
- `--service-port-range` within 1024-65535, `LO <= HI`, with at least `--concurrency` ports;
- the advertised host (`--advertise-host`, default the hostname) passes the server's host rule;
- the state directory `<workdir>/.gowe-services` can be created (mode 0700; an existing one must be a directory,
  not a symlink), and `/proc/self/stat` and `/proc/sys/kernel/random/boot_id` can be read (see *Worker crash*);
- the server confirms `service_mode: true` in its registration answer (an older server does not: the worker
  deregisters and exits).

**First run on a host.** The ownership check below reads `/proc` (the socket tables and the descriptors of the
service's processes). Under some Apptainer set-ups (for example a setuid starter, or `/proc` mounted with
`hidepid`) part of that may not be readable by the worker's user, and a service then never becomes ready (its
`detail` says `cannot verify the listener of port <n>: ...`). Confirm with a first real service on each host that it
becomes `ready`.

`--service-port-range` and `--advertise-host` without `--service-mode` are refused. Without `--service-mode` the
worker behaves exactly as before.

**What a service task does.** `--concurrency N` is the most services the worker runs at once: a service keeps its
slot, its GPUs and its entry in the heartbeat's `running_tasks` until it has ended and been reported. With `--gpu`, a
service gets exactly the devices the server charged for it, at every `--concurrency` including 1 (unlike a batch
worker at concurrency 1, which gives every task the whole `--gpu` configuration): `CUDA_VISIBLE_DEVICES` names those
devices and the status lists them; a service charged no GPU gets no GPU access (no `--nv`, `CUDA_VISIBLE_DEVICES=`).
For each service the worker:

1. refuses it before anything runs (FAILED) when its tool has no `DockerRequirement` image, when the task carries
   secret inputs (`cwltool:Secrets`: their values can reach the command line; pass secrets through
   `gowe:Execution.secret_env`, which sets environment variables only), when it asks for token injection, or when it
   carries a storage credential (a service identity's `storage_token`) without a Shock artifact (Shock image, fetch
   dataset), with one on another host than the credential's, or with a `shock://` input or output destination (and,
   before its task dir is created, when its task id is not `[A-Za-z0-9._-]+` not starting with a dot: it names the
   state file; server task ids always are);
2. runs the artifact step (a local image is checked; a Shock image and the fetch datasets: fetch or authorised cache
   hit, see [Artifact Cache](#artifact-cache-container-images-from-shock));
   a storage credential is dropped from the task right after the whole step, whatever its outcome, before anything is staged
   (the redaction mask keeps it); then prepares the job like any task (file literals, `secret_env` secrets, stage-in), then drops the task's
   credentials (the submitter's staging token and the task's secrets) from the task: a service does not hold them for
   its whole life (the redaction mask keeps the token, so reported log tails stay masked; `secret_env` values stay in
   the service's own environment). Its task dir's siblings `<task id>_tmp` (the container's `/tmp`),
   `<task id>_staging` and `<task id>_output` are mode 0700 like the task dir;
3. picks the lowest port of `--service-port-range` that none of its other services holds and that can be bound right
   now, and sets the tool's `port_input` to it;
4. starts the tool through the usual Apptainer launch (`--containall --cleanenv`, the same binds and environment)
   with three differences: the container always uses the **host network** (no `--net --network none`, whatever
   `NetworkAccess` says: the service can reach services on the host's loopback and the network), there is **no time
   limit** (`ToolTimeLimit` is ignored), and the process runs in its own process group with its output written
   straight to `gowe-service.stdout.log` / `gowe-service.stderr.log` in the task dir (`<workdir>/<task id>/`, mode
   0700 for a service). The logs are created new with mode 0600 (a stale regular file of the worker's user there is
   replaced; anything else at the name, e.g. a symlink, refuses the launch), and the worker opens the stderr log for
   reading before the start and reads the reported tail only through that descriptor: the task dir is the
   container's writable home, so a service could replace the name by a symlink to a file the worker can read, or by
   a FIFO; neither is ever read or waited on;
5. hashes a local `.sif` image (sha256, cached) for the status and launches the hashed file;
6. writes a state file `<workdir>/.gowe-services/<task id>.json` (mode 0600, written atomically, in a directory of
   mode 0700 created at start-up; outside every task dir, so it is never bound into a container): task id, pid,
   process group, the process start time from `/proc/<pid>/stat`, port and launch time, and its writer: the worker's
   host id, the boot id (`/proc/sys/kernel/random/boot_id`), and the worker's pid and start time. It is removed once
   the service has ended (see *Worker crash* below);
7. checks its health every `health.interval` seconds: `GET <scheme>://127.0.0.1:<port><health.path>` (5 s timeout,
   redirects not followed, at most 1 MiB of body read; for `https` the certificate is **not verified**, as the check
   only ever talks to the loopback address), then `health.ready_path` when set, which must answer 200 and contain
   `health.ready_contains` when set. A check passes only if, in addition, **every** socket listening on the port
   (IPv4 and IPv6, any local address, from `/proc/net/tcp{,6}`) belongs to the service: is held by the launched
   process or one of its descendants (their descriptors in `/proc/<pid>/fd`), and there is at least one. Otherwise
   the check fails:
   - a listener on the port that is not the service's: `detail` says `port <n> also has a listener that is not this
     service` (with no listener on the port at all: `port <n> is answered by a process that is not this service`);
     before the first `ready`, 3 such checks in a row end the service (see below), after it they are failed checks;
   - when no listener was found held by the service and the descriptors of one of its processes cannot be read
     (permission): `cannot verify the listener of port <n>: cannot read /proc/<pid>/fd: <error>`. This is a failed
     check, but it never counts towards the 3 checks that end a service.

   A service whose listening process leaves the launched process tree (daemonizes to init) is therefore never ready.

The health check talks to **127.0.0.1**, and clients reach the service on `<advertise host>:<port>`, which the server
shows as the task's `service_status`: the model server must listen on **all interfaces** (`0.0.0.0`, or `[::]`
dual-stack). A second listener on the service's port by anyone, on any address (another process binding
`<some address>:<port>` next to the service's), makes the service not ready (or unhealthy once it was ready): a
visible local denial of service instead of a silent hijack of some of its clients.

**Port ranges.** Give the workers of one host disjoint `--service-port-range`s. Overlapping ranges are safe but
wasteful: a worker takes only a port it can bind at that moment, but another worker (or any local process) can bind
it between that test and the service's own bind. The ownership check above then keeps the service from being
reported ready while the other process listens on the port, and a service that never became ready whose port has a
listener that is not its own for 3 consecutive checks ends FAILED at once (`another process holds port <n>`); the
task is lost and has to be submitted again.

**States** (reported in every heartbeat's `services` list with host, port, scheme, GPUs (index and UUID), image
sha256, pid, `ready_at` and the last health error as `detail`):

| State | Meaning |
|-------|---------|
| `starting` | Launched; no health check has passed yet |
| `ready` | A health check (and the ready check) passed, with every listener on the port held by the service; `ready_at` is the first time |
| `unhealthy` | `health.failure_threshold` consecutive checks failed after it was ready. The service is **not** stopped (the router decides); the next good check makes it `ready` again |
| `stopping` | Being stopped, or its process has exited and the report is under way |

**How a service ends** (always reported through `/complete`, retried for `--report-retry-window` like any result; the task dir is always kept,
with a `failed` or `cancelled` kept-dir marker, never removed as after a success):

| Event | Report |
|-------|--------|
| The process exits | FAILED, with its exit code (`-1` when killed by a signal) and the tail of its stderr log (secrets masked; `(service log could not be read: <error>)` when it cannot be read). What is left of its process group is SIGKILLed, so helpers cannot keep the port or GPU memory |
| Not ready within `health.start_timeout` | Stopped, FAILED: `service did not become ready within N s` (with the last health error) |
| Never ready, and a listener on its port not the service's (or none at all) in 3 consecutive checks | Stopped, FAILED: `another process holds port <n>` |
| The server asks to stop it (`cancel_tasks` in the heartbeat answer, e.g. after a cancel) | Stopped, SKIPPED: `service stopped on request` (`; SIGKILL was needed after the grace period` when it was) |
| The worker shuts down | Stopped, FAILED: `worker shut down; service stopped`. Still running when the 630 s shutdown wait expires: its process group is SIGKILLed before the worker deregisters (one WARN naming the task ids); its report may not get through |
| Cancelled or shut down before the process started | SKIPPED (server cancel) or FAILED (`worker shut down before the service started`) |

**Stopping** sends SIGTERM to the service's process group and SIGKILL after the hint's `stop_grace` if anything is
left; the worker waits until the process has exited before it reports. A service is stopped on every path once
launched, also when the worker hits an internal error.

**Shutdown.** Without `--keep-services` a worker shutdown (SIGINT/SIGTERM) stops every service as above and reports it
FAILED (SKIPPED if the server asks to stop it meanwhile); with it, see
[Keeping services across a restart](#keeping-services-across-a-restart). A service not yet
launched when the shutdown or a cancel arrives is never launched. The worker waits up to 630 s (the largest possible
`stop_grace`, 600 s, plus 30 s; instead of the batch 60 s), returning as soon as all services have ended, then
deregisters. If the wait expires with services still running, it SIGKILLs their process groups first and logs one
WARN (`services still running after the shutdown wait: SIGKILL sent to their process groups; deregistering`,
naming the task ids), so no service outlives the worker. Its heartbeats go on until then, so the server sees the services `stopping`, does not mark the worker
lost while it stops them, and can still send a cancel. If a stop could not be reported, the server refuses the
deregistration (409, logged): no heartbeat comes from the worker any more, so the service stays RUNNING (lost once
the worker is silent) and charged until an admin or a manager of the group force-releases it (`gowe admin
force-release-service`).

A **second** SIGINT/SIGTERM during the shutdown SIGKILLs the process groups of all running services and exits at once,
without reporting them (they stay RUNNING on the server until force-released, as after a crash).

**Worker crash.** If the worker dies without stopping its services (crash, SIGKILL), they keep running with nothing
watching them. The next start of a service-mode worker on the same `--workdir` stops them before it registers. It
reads the state directory `<workdir>/.gowe-services` (regular `<task id>.json` files only, never through a symlink,
at most 64 KiB, the file name must be `<task id>.json` of the task id inside, which must be `[A-Za-z0-9._-]+` not
starting with a dot; anything else is left with a WARN), under a lock (`<workdir>/.gowe-services/.sweep.lock`) that
keeps two such sweeps from running at once, and for each file:

- written on another host (host id) or in another boot (boot id): left alone, never signalled (one INFO line per
  start with their count);
- its writing worker process still runs (same pid and start time): left alone, that worker owns the service;
- otherwise, when the recorded process still exists with the same start time and process group and leads that group
  (pid = process group; never on a pid match alone), it sends SIGTERM to the group, SIGKILL after 10 s, logs
  `stopped a service left behind by an earlier worker process` (WARN) and removes the file; a file whose process is
  gone is just removed.

The state files live outside the task dirs (a service's task dir is its container's writable home, so a file there
could be forged by the service; such a file has no effect). Because each file names its writer, the sweep does not
depend on being the only worker on the work directory: **a service-mode worker may share its work directory** with
other workers, but a dedicated work directory per service-mode worker is recommended. Their tasks stay RUNNING (lost)
and charged on the server, under the old worker record, until they are force-released; the new worker does not report
them.

Under **systemd**, set `TimeoutStopSec=` to at least 630 s, so the shutdown can stop every service within its grace
before systemd escalates, and keep `KillMode=control-group` (the default), so a service left behind is killed with
the unit even if the worker could not stop it. (With `--keep-services` this is different, see below.)

**Logs.** The worker logs at INFO when a service is launched (task, port, pid, devices, image, log dir), becomes
ready, changes state, is being stopped and has stopped; a service that exits or needs SIGKILL is logged at WARN.

**Pause.** A [queue pause](server.md#queue-pause) of the server, the group or the worker stops new services only. Running
services stay, `gowe admin queue pause --wait` does not wait for them, and a worker restarted with `--keep-services`
takes its services up again during the pause. The pause of a service worker that takes up its worker record again stays
until an admin resumes it (`gowe admin queue resume --worker <id>`).

### Keeping services across a restart

With `--keep-services` (only with `--service-mode`) a worker can be stopped and started again, for example for an
upgrade, while its model servers keep running; after the start it owns them again, under the same worker record.

```bash
gowe-worker --server https://gowe.example.org --group llm \
  --runtime apptainer --image-dir /scout/containers \
  --worker-key-file /etc/gowe/worker.key \
  --service-mode --keep-services --concurrency 2 --gpu \
  --workdir /var/lib/gowe-worker-llm
```

**Requirements.** A server of GoWe 0.35.0 or later (#400). The work directory must be this worker's alone: at start
the worker must get the work directory's owner lock with no other worker process sharing it, and no state file in
`<workdir>/.gowe-services` may have been written by a worker process that still runs; otherwise it refuses to start
(two workers must never take up the same services). Do not start any other service-mode worker on that directory
while this one is down: its start-up sweep would stop the services kept for this one.

**Registration.** The worker registers with `"resumable": true` and, from `<workdir>/.gowe-services/worker.json`
(mode 0600; written after every registration except one whose start is refused, see below; used only when the worker
name, group and host id are the same; removed after a clean deregistration), the id of its worker record
(`"worker_id"`). The server answers with an
incarnation, which the worker sends on every later request (`X-Worker-Incarnation`; it is never logged), and with
`"resumed": true` when it took the record up again with its running services (same name, group, host id, and the same
worker key or one that no longer works; see the server's rules).

**Shutdown.** Every running service is left running: not stopped, not reported, its state file kept (it also records
the task dir, the GPU devices and GPUs, the image digest, scheme, stop grace and when it was first ready). Its process
runs on in its own process group, writing to its log files. The heartbeats go on listing it (`running_tasks` and
`services`) until the last one, the worker logs one INFO line naming the kept task ids and does **not** deregister. A
service the server asked to stop (also when the request arrives during the shutdown) is stopped and reported as
without the flag; so is one without a state file, and one whose process exits just as the worker shuts down is
reported FAILED with its exit code as usual. A second SIGINT/SIGTERM does not kill the kept services (it does kill a
service whose launch is still in progress, as it has no state file yet). A worker that got no incarnation (an older
server), or that could not write `worker.json` (one WARN at the start), stops its services and deregisters as
without the flag: its next start could not take them up.

**Start.** Before its first heartbeat and checkout the worker asks the server which services it still holds the worker
responsible for (`GET /api/v1/workers/{id}/services`). A failed request is retried (after 1 s, 2 s, 4 s, ... at most
15 s apart) for up to 2 minutes; a 4xx answer other than 408/429 is not retried. If it still fails, the worker logs one
ERROR (worker id, number of state files), leaves every service and state file as it is, does not deregister and exits
with a non-zero status; the next start tries again (meanwhile the server sees a silent worker and marks its services
lost, it does not fail them). A shutdown during the request leaves everything as it is as well. Otherwise the worker
matches the server's list with its state files:

- a service whose state file was written on this host in this boot and whose process still runs (same pid, start
  time and process group, leading it) is taken up: the same port, exactly the recorded GPU devices, a slot of
  `--concurrency`; it is supervised again as usual (health checks, server stop requests); one that was ready before
  gets no new start timeout and is reported from the first heartbeat in the health state its state file recorded
  last (`ready`, or `unhealthy`; `ready` for a file of an older worker that records only `ready_at`; the file is
  rewritten whenever the service changes between `ready` and `unhealthy`), then turns `unhealthy` after
  `failure_threshold` failed checks and `ready` after a good one, and is never stopped for that; one that never was gets what is left of its start timeout since its launch (at least 1 s). The scheme and stop
  grace come from the state file when they are valid for the hint, else from the task. A stop request or a submission
  that ended meanwhile is carried out by the first heartbeat's answer;
- a service whose process has gone is reported FAILED (`process gone while the worker was down`) once what is left of
  its process group has been SIGKILLed; so is one whose state file was written on this host in an earlier boot
  (nothing is signalled, the file is removed); one without a state file is reported FAILED (`no state file: this
  worker cannot manage it`, with a WARN: a process may still run that the worker cannot find); one that cannot be
  taken up (port or GPU device already held, no free slot, GPUs without `--gpu`, GPU devices and GPUs of the state
  file not naming the same devices, state file not rewritable for the new worker process, ...) is stopped and reported
  FAILED;
- a state file the server does not list is handled like the start-up sweep (its process stopped, the file removed);
  one of this host and an earlier boot is just removed. State files of another host are left alone.

All these stops (they run at the same time, each bounded as in the sweep) have ended before the first checkout, so no
GPU or port such a process still holds is handed out; the FAILED reports follow in the background. When the leader
of a taken-up service ends (by itself or when it is stopped), what is left of its process group is SIGKILLed before
its GPUs, port and state file are released, as for a launched service.

**Not taken up again.** When the server registers the worker as a **new** worker although `worker.json` named its
earlier record (record removed, renamed worker, key changed while the old one still works, GPU inventory not
containing the old one, a server that cannot resume), the server does **not** fail the services of the old record:
they stay RUNNING (lost) and charged there until force-released, and the new record cannot use their GPUs. So:

- if a kept service of this host and boot still runs, the worker does not stop it: it deregisters the record it just
  got, logs one ERROR naming the old worker id, the task ids and the remedies, keeps `worker.json` and exits with a
  non-zero status. Either fix the cause and start again (the same worker key, or the old key revoked; a GPU inventory
  that contains the old one; a server that supports resuming), or, to give the services up, start the worker once
  without `--keep-services` (its start-up sweep stops them) and then force-release them on the server (`gowe admin
  force-release-service`);
- if no kept service runs any more, the start-up sweep removes what is left, the new id is saved and the worker runs
  as a new worker, with one WARN naming the old worker id: its services stay RUNNING on the server until
  force-released.

Without a `worker.json` (first start) the worker just registers and the start-up sweep stops what an earlier process
left, as without the flag. An older server (no incarnation in its answer) gets one WARN; the worker then runs as a
plain service-mode worker.

**Limits.** The exit code of a taken-up service is unknown (the worker is not its parent): its FAILED report says `exit
code unknown: the service was adopted after a worker restart`, with exit code -1. No tail of its stderr log is ever
sent for it (the restarted worker no longer knows the submission's `secret_env` values, so it could not mask them):
its FAILED reports name the path of the log on the worker host instead (`service stderr log on the worker host:
<path>`). Its GPUs are known only by the devices recorded in its state file, so start the worker with the same
`--gpu` / `--gpu-id`. If such a process is still there 10 s after SIGKILL, the worker logs one ERROR and leaves it:
its GPU devices stay held by the worker and its state file is kept. A transient error reading its `/proc` entry never
counts as its end (one WARN). Without `--keep-services` a restart stops services as before.

**Superseded process.** If any request of the worker is answered 409 `this worker row was taken up by a newer
registration`, a newer process of the same worker owns the record: this one logs one ERROR, leaves every service
running for it, reports nothing, does not deregister and exits with a non-zero status.

**Worker key rotation.** The record is taken up only with the key it was registered with, or when that key no longer
works. So the order is: issue the new key, revoke (or disable) the old one, *then* restart the worker with the new
key file. Restarting with a new key while the old one still works registers a new worker; while kept services still
run, the worker then refuses to start (see above) until the old key is revoked.

**systemd.** `KillMode=control-group` (the default) kills every process of the unit when it stops, the kept services
included. Use `KillMode=process` for a `--keep-services` worker, so only the worker process is signalled; the
services stay in the unit's control group and the next start of the unit takes them up. Keep `TimeoutStopSec=` at
least 630 s for services that are stopped (on a server request) during a shutdown.

### Sharing a GPU between services

With `--gpu-share` (only with `--service-mode` and `--gpu`) several services can run on one GPU, each with the memory
it declares in [`gowe:Execution.gpu_memory`](../cwl-hints.md#gpu-memory-for-services) (MiB per GPU). A service without `gpu_memory`
still gets whole devices.

```bash
gowe-worker --server https://gowe.example.org --group llm \
  --runtime apptainer --image-dir /scout/containers \
  --worker-key-file /etc/gowe/worker.key \
  --service-mode --gpu --gpu-share --concurrency 4 \
  --default-task-cores 8 --default-task-ram 65536
```

**Requirements.** Every GPU of the inventory must report its total memory (`memory.total` above 0) and have a UUID
of its own; otherwise the worker refuses to start (`--gpu-share: GPU <index> reports no total memory`). The worker
sends `"gpu_share": true` at registration; it shares GPUs only when the server's answer confirms `gpu_share`. A server
that does not (an older one, or one that did not accept it) gets one WARN (`the server does not support or did not
accept --gpu-share: services get whole GPUs`) and the worker runs as without the flag. Every service-mode heartbeat
carries the worker's actual sharing state as `"gpu_share": true` or `false` (always present; false lets the server
correct a row that still says it shares).

**Placement.** The server decides: it keeps 1024 MiB free on every shared device, prefers a device that already has
shares (so empty devices stay free for whole-GPU services) and, among those, the closest fit; it never mixes a
whole-GPU service and shares on one device. It names the devices and the share of each service in the task
(`gpu_assignment`, one entry per charged GPU, the same share on each). The worker follows that assignment exactly; it
fails a service before anything runs when the assignment does not match the task (wrong number of devices, a device
not in its inventory or named twice, a share other than the task's `gpu_memory`), and when a task that declares
`gpu_memory` arrives without an assignment or at a worker that does not share GPUs (a server that is too old, or a
worker without the flag). Shares of one device never exceed its total memory in the worker's own accounting either;
a service waits (at most 60 s, as for whole devices) while other services of the worker still hold its share. On a
`--gpu-share` worker every GPU service, whole-GPU ones included, gets the device the server named and waits (up to
60 s, then fails) for exactly that device; it no longer takes whichever device is free.

**Driver memory.** The driver itself holds some memory on every device (about 0.6 GiB on H200 cards: total 143771
MiB, free 143157 MiB with nothing running). The server keeps 1 GiB per device back for it, and the start check below
compares the declared amount with nvidia-smi's `memory.free`.

**CUDA context.** Each service process also adds its own CUDA context on the device, about 0.6 GiB on top of what it
allocates: a probe declaring 8192 MiB (fraction taken over the device's total) used 8756 MiB on a 143771 MiB card.
`gpu_memory` should include it: declare about 0.6 GiB more than the model needs, more for frameworks with larger
contexts. The 1 GiB per-device reserve covers the overhead of only about two services; with more shares on a device,
undeclared contexts eat into the neighbours' memory.

**What is enforced, and what is not.** GoWe enforces the *declared* amounts: placement, the worker's accounting and
the start check below. It does **not** limit what a service actually allocates. Apptainer `--nv` exposes every device
of the host and `CUDA_VISIBLE_DEVICES` is advisory (see *Isolation* above); nothing stops a service from using more
memory than it declared, or another device. A service that does takes memory its neighbours were promised, and they
fail when they run out of memory. The service must limit itself: name a float input of the tool as
`gpu_memory_fraction_input` in `gowe:Service`, and the worker sets it to the declared memory divided by the device's
total memory (with several devices of different size, divided by the largest total, rounded down to 4 decimals, so no
device gets more than declared; one value for all devices). Pass it to the model server, for example vLLM's
`--gpu-memory-utilization` (see the example in the [CWL hints](../cwl-hints.md#gpu-memory-for-services)).
Without shares (a whole-GPU service) the input is left as submitted.

**Start check.** Right before it launches a shared service (after stage-in), the worker reads the free memory of its
devices once (`nvidia-smi --query-gpu=uuid,memory.total,memory.used,memory.free -i <its device UUIDs>`, so another
GPU of the host that cannot be read does not matter) and starts the service only when at
least the declared memory is free on every assigned device. Otherwise the service is not started and is reported
FAILED, one line per device without room:

```
GPU 3 (GPU-…) has 18304 MiB free, the service declares 24576 MiB per GPU (gowe:Execution.gpu_memory): total 98304 MiB, used 80000 MiB. Memory is held by a process GoWe did not start, or by a service that uses more than it declared. The service was not started; submit it again when the memory is free.
```

The check fails closed: when `nvidia-smi` fails, does not list an assigned device or prints a value that cannot be
read for one, it is tried once more after 2 s, then the service is reported FAILED (`cannot read the free memory of GPU
<uuid>: <error>`). A FAILED service is not retried; submit it again when the memory is free. Whole-GPU services are
not checked, as before.

A shared service whose `gpu_memory_fraction_input` cannot be set to a fraction above 0 (a declared amount too small to
express with 4 decimals, or a device total that is unknown) is reported FAILED before it starts, naming the declared
amount and the device total: leaving the input as submitted would let a default such as 0.9 take most of a shared
device.

The check is **one reading**, and nothing is checked again afterwards. Two services of this worker placed on one
device both pass while the first is still loading, which is correct: the server accounted for both. During that
loading time, memory taken by a process GoWe did not start can hide behind the share that is not yet allocated; the
service that loads last then runs out of memory and exits (FAILED with its stderr tail, as any exit).

**Concurrency.** `--concurrency` is the total number of services the worker runs at once, whole-GPU and shared
together. At `--concurrency 1` nothing is shared (the worker logs one WARN, `one service at a time: nothing is
shared`, and starts); above it the server packs new shares onto devices that already have shares, so even
`--concurrency 2` on an 8-GPU worker can put two services on one device. A service that declares
[`gowe:Execution.gpu_placement: spread`](../cwl-hints.md#gpu-memory-for-services) is put on a device without services
first (no GoWe share or whole-GPU service on it; memory used by processes GoWe did not start counts only through the
usual fit rule), then the fewest shares, then the most free memory, wherever its share fits; the worker needs no change for it,
as it follows the server's assignment. A higher `--concurrency` also lowers the default CPU and RAM share of a service that
requests none (`max(1, CPUs/N)` cores, memory/N): set `--default-task-cores` / `--default-task-ram`, or give the tool
a `ResourceRequirement`.

**Status.** Each GPU of a shared service carries its share as `mem_budget_mb` in the heartbeat's status (and in the
service's state file); `gowe status` and the web UI show `GPUs 0,3 (24576 MiB each)`.

**With `--keep-services`.** A shared service is taken up again with its share (from its state file, which must agree
with the server's assignment). This also works when the worker is restarted without `--gpu-share`: the worker's
accounting always knows shares, the flag only decides which new services it accepts. Services launched before GPU
sharing (their state files record no share) are taken up with whole devices, as before. A `--keep-services` worker
restarted *with* `--gpu-share` after running without it can share at once: for its old services (no assignment) the
server uses the devices from their stored status, which survives the resume. Only an old service that has never
reported its status keeps all of the worker's devices closed to new services until it does.

**Downgrade.** Stop the shared services before you downgrade a `--gpu-share` worker to a release without GPU sharing:
an older worker takes services up with whole devices only, so the second service of a shared device fails its adoption
and is stopped (no device is overcommitted, but the services are lost).

## Artifact Cache (Container Images from Shock)

A tool may name its image as a Shock node (`dockerPull: shock://<host>/node/<uuid>` pinned by `gowe:Image`, see
`docs/cwl-hints.md`). A worker runs such a tool only with `--artifact-cache-dir`, the Apptainer runtime and the image's
host on `--shock-host`; only then does it register `artifact_fetch: true` with its `shock_hosts`, so the server offers
it such tasks. A worker with another runtime (Docker, none) still opens the cache under the same rules but does not
advertise (one INFO line: a Shock image is a `.sif`, which needs Apptainer); a Shock-image task reaching it anyway
fails before launch.

The same cache holds **fetch datasets** (`gowe:ResourceData` entries with `mode: fetch`: a SquashFS file stored as a
Shock node, pinned by `sha256` and `size_bytes`, mounted read-only at its `path`). A worker that registers
`artifact_fetch: true` also registers `artifact_formats: [sif, squashfs]`, so the server offers it such tasks. A dataset
is stored exactly like an image (`<sha256>/image.sif`, `image.md5`): the name says nothing about the use, the same bytes
used as an image by one task and as a dataset by another are one entry, and workers of the previous release sharing
the directory stay correct. Each dataset is mounted with
`--mount type=bind,source=<cache>/<sha256>/image.sif,destination=<path>,image-src=<image_src>,ro` after the
`--extra-bind` mounts (checked with Apptainer 1.6.0 under `--containall`, which creates the mount point). Apptainer
needs unprivileged SquashFS mounting (`squashfuse_ll`/`squashfuse` and `/dev/fuse`) or a setuid installation allowed
to mount SquashFS (`allow setuid-mount squashfs`); confirm with one task on each host. Before a dataset is mounted, its
cached file must start with the SquashFS magic (`hsqs`), read on every use; else the task fails before launch and the
entry stays (it is what the node holds). A dataset's `path` equal to, above or below another mount of the container
(the home `/var/spool/cwl`, the output directory, `/tmp`, an input mount, an `InitialWorkDirRequirement` absolute path,
an `--extra-bind`/`--dataset`/`--pre-stage-dir` mount, another dataset) fails the task before launch, naming the
dataset's path and the other mount: a correctness check, not a security boundary. The Docker runtime and host-run tools
never mount one (the task fails). The worker logs one INFO line per dataset it mounts (id, sha256, path).

```bash
gowe-worker --runtime apptainer --shock-host shock.example.org \
  --artifact-cache-dir /var/cache/gowe-artifacts \
  --artifact-cache-size 200GiB --artifact-cache-min-free 50GiB --artifact-cache-max-age 720h
```

**Location.** A missing directory is created 0700; an existing one must be a directory (not a symbolic link) owned by
the worker's user with no group or other permission bit, else the worker refuses to start (it never changes the mode;
`chmod 700` it). It must lie outside every path a tool can reach: the worker refuses to start when it is at, below or
above `--workdir`, `--image-dir`, an `--input-root`, an `--extra-bind`, a `--dataset`, `--pre-stage-dir`, a `file://`
`--stage-out` or `--shared-stage-out-dir` (symlinks resolved), and whenever `--apptainer-no-containall` is set (without
`--containall` Apptainer binds `$HOME`, `/tmp`, `/var/tmp` and the working directory into every container). With
`--allow-host-tools` it logs a WARN (host-run tools act as the worker's user and could change cached files, as with
`--image-dir`). No job input, `InitialWorkDirRequirement` source, input mount or output may lie in the cache or be a
directory containing it (e.g. `/` or the cache's parent), lexically or with symlinks resolved, with or without
`--input-root` (the task fails naming the input; a relative job path is checked as taken in the worker's directory and
in the tool's directory). A tool image whose path, or a link's target (e.g. in `--image-dir`), lies in the cache is
refused before launch, batch and service: a cached image is run only through its Shock reference, after the
authorisation below. At start-up the worker checks that `flock(2)` is enforced on
the cache's file system; if not, it logs a WARN and runs without the cache (no `artifact_fetch`). The cache is for **one
host only**: several worker processes of the same host may share it (the locks coordinate them), workers of other hosts
must not (use a local directory).

**Fetch.** Before the stage-in (a service: also before its credential is scrubbed and before its port is reserved) the
worker re-derives the image and the fetch datasets from the task's tool and requires them to equal the scheduler's
`RuntimeHints.Image` and the fetch entries of `RuntimeHints.RequiredDatasets` (as sets; a tool with fetch entries the
hints lack was routed by an older server: the task fails before staging), else the task fails. The image and the
datasets are then taken in ascending sha256 order, in two phases (for more than one artifact): first every node is read
and checked (below), and the sum of the task's artifacts, cached or not, must fit `--artifact-cache-size` (the task
holds them all at once), else the task fails before any download; then each is used, its node read again under its
use lock (a hit or a download), and on any failure every use taken is released. Each
artifact's step has its own 2-hour deadline. The worker reads each node with the task's own Shock credential (the submitter's token, or a service identity's
storage credential: for a service, its only use; the server removed it from the task row and the submission at
checkout), through a Shock handler bound to one host: the storage credential to its `storage_host` (an artifact on
another host is refused before any request), the submitter's token to the artifact's host. A service carrying a
storage credential needs every Shock artifact (its Shock image if any, and every fetch dataset; e.g. a local `.sif`
with weights in Shock) on the credential's host. It
downloads each into a preallocated temporary
file, computing SHA-256 (and MD5) while writing; the size and the `gowe:Image` checksum must match (a mismatch message
names only the expected value), else nothing is placed. The first byte may take up to 30 minutes (Shock may restore an
evicted node from S3 first); after it a stalled transfer fails as for other downloads; a broken transfer starts again
from the beginning; a local write error (a full disk) is final. Each artifact's step, waiting for another task's
download included, has a 2-hour deadline. The verified file becomes `<cache>/<sha256>/image.sif` (mode 0444) and Apptainer runs that path:
the `shock://` reference is never given to a launcher. A task the worker cannot serve (no cache, another runtime, host
not on `--shock-host`, no credential, a node it may not read) fails before launch with a clear message; the task's
credential is masked in every error.

**Use and authorisation.** Every use, a cache hit included, first reads the node with the task's credential: it must
answer 200 with the expected size and, when Shock records one, the expected sha256 (else the recorded MD5 must equal
the one recorded at download). A 401, 403 or 404 (node not found or not readable) fails the task; an unreachable Shock fails it too (closed). A node
with no checksum costs the task a download into a temporary file that is verified and dropped (not counted against the
size limit, nothing evicted for it; the entry is kept; one such download per image at a time, and only when the file system keeps `--artifact-cache-min-free` after it, else the task fails); on a cold miss the task's own download is that proof. A restarted worker taking up a kept service
(`--keep-services`) does not read the node again.

**Locks, links and freshness.** Every directory of the cache is opened from the cache's own descriptor without
following a symbolic link, and files are created, renamed and removed relative to it: a link planted in the cache
(a same-user writer) never leads to anything outside it. `<cache>/locks/<sha256>.use` (shared while a task or service uses the entry, until it ends)
and `<sha256>.fetch` (exclusive while one process checks or downloads it), in that order; a second task waits for the
first download instead of fetching again. The worker re-hashes an entry whose file identity (inode, size, times)
changed since it was last hashed, and fetches it again when the content differs.

**Pins.** A service holds its entries' uses for its whole life, and its state file records the image path
(`image_path`) and the datasets' cached files (`artifact_paths`; a file of an older worker has none and is adopted as
before). A pin `<cache>/pins/<sha256>/<task id>` per entry (the service process's pid and start time) keeps it while the process lives,
also when the worker leaves it running with `--keep-services`; a pin of a process that is gone is removed, and stale
temporary pin files are removed at start-up.

**Eviction.** Before each download and once at start-up (after kept services are taken up; no periodic run) entries
unused for longer than `--artifact-cache-max-age` are removed, then the least recently used ones until the new image
fits `--artifact-cache-size` and `--artifact-cache-min-free`. Whether that room can be made is decided first, counting
only removable entries: an image larger than the size limit, or one that would need an entry in use, removes nothing.
A task's own earlier artifact is in use (its use lock is held), so it is never removed to make room for the task's
next one: the task fails instead.
An entry in use (use lock held) or with a live pin is
never removed; only names of the cache's own form are ever removed, and interrupted downloads (`.part-*`) are removed
at start-up. **A full cache:** when nothing more can be removed, the task fails before launch with a message naming the
limit and the entries in use; raise the limit or free space.

## Output Staging

### local (default)

Outputs remain in the worker's work directory. The server can retrieve them via API.

Because the task directory itself holds the outputs in this mode, it is never
auto-deleted (see [Work directory full](#work-directory-full)); with a copying
stage-out destination (`file:///path`, HTTP, S3, Shock, `ws://`) the directory
is removed automatically after successful completion.

```bash
gowe-worker --stage-out local
```

### file:// path

Copy outputs to a shared filesystem location:

```bash
gowe-worker --stage-out file:///shared/results
```

This is useful when:
- Workers share a network filesystem (NFS, Lustre, etc.)
- Results need to be accessible from multiple nodes

### http:// / https:// (HTTP Stager)

Stage inputs from HTTP/HTTPS URLs and upload outputs to an HTTP endpoint:

```bash
gowe-worker \
  --stage-out local \
  --http-upload-url "https://data.example.com/outputs/{taskID}/{filename}" \
  --http-credentials /etc/gowe/credentials.json
```

This enables:
- Downloading input files from HTTP/HTTPS URLs
- Uploading outputs to object storage or data servers
- Custom authentication per host

#### URL Templates

The `--http-upload-url` supports these placeholders:
- `{taskID}` - The task ID
- `{filename}` - Full filename with extension
- `{basename}` - Filename without extension
- `{relpath}` - Output path below the task root (e.g. `plots/a/f.js`); equals the filename for top-level outputs

Example: `https://s3.example.com/bucket/{taskID}/{filename}`

#### Credentials File

Create a JSON file with per-host credentials:

```json
{
  "data.example.com": {
    "type": "bearer",
    "token": "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9..."
  },
  "*.internal.org": {
    "type": "basic",
    "username": "service-account",
    "password": "secret"
  },
  "upload.example.com": {
    "type": "header",
    "header_name": "X-API-Key",
    "header_value": "abc123"
  }
}
```

Supported authentication types:
- `bearer` - Authorization: Bearer {token}
- `basic` - HTTP Basic authentication
- `header` - Custom header name/value

Wildcard matching (e.g., `*.example.com`) is supported for host patterns.

#### Custom CA Certificate

For internal PKI with self-signed certificates:

```bash
gowe-worker \
  --server https://internal-server:8080 \
  --ca-cert /etc/gowe/internal-ca.pem \
  --http-upload-url "https://internal-data:9000/outputs/{taskID}/{filename}"
```

The CA certificate applies to both:
- Worker ↔ Server API communication
- HTTP stager HTTPS connections

## Tutorial: Setting Up a Worker Cluster

### 1. Start the server

On your head node:

```bash
gowe-server --addr 0.0.0.0:8080
```

### 2. Deploy workers

On each compute node:

```bash
# Install the worker binary
scp gowe-worker compute-01:/usr/local/bin/

# SSH to each node and start workers
ssh compute-01 'gowe-worker --server http://head-node:8080 --name compute-01 --runtime docker &'
ssh compute-02 'gowe-worker --server http://head-node:8080 --name compute-02 --runtime docker &'
ssh compute-03 'gowe-worker --server http://head-node:8080 --name compute-03 --runtime docker &'
```

### 3. Verify registration

Check the server logs or API:

```bash
curl http://head-node:8080/api/v1/workers/
```

### 4. Submit a workflow

Workflows with `gowe:Execution.executor: worker` will be dispatched to registered workers:

```yaml
$namespaces:
  gowe: https://github.com/wilke/GoWe#

steps:
  process:
    run: tools/heavy-computation.cwl
    hints:
      gowe:Execution:
        executor: worker
    in:
      data: input_data
    out: [result]
```

### 5. Monitor execution

```bash
# From any machine with access to the server
gowe status sub_abc123
gowe logs sub_abc123
```

## Reference Data Pre-staging

Large reference datasets (model weights, sequence databases) are too large to transfer per-job. Workers declare available datasets at registration; the scheduler routes tasks to workers that have the required data.

### `--pre-stage-dir` — Managed reference data directory

```bash
gowe-worker --pre-stage-dir /local_databases
```

- Scans subdirectories at startup → auto-registers datasets (dirname = dataset ID)
- Bind-mounted into every container at the same path
- Reported to server for scheduler affinity

Example: `/local_databases/` with `boltz/`, `alphafold/`, `chai/` → datasets `boltz`, `alphafold`, `chai`.

### `--dataset` — Additional dataset aliases

```bash
gowe-worker --dataset boltz_weights=/local_databases/boltz \
            --dataset alphafold_databases=/local_databases/alphafold
```

- Additive with auto-discovered datasets
- Useful when CWL hint IDs don't match directory names

### `--extra-bind` — Generic pass-through bind mounts

```bash
gowe-worker --extra-bind /scratch --extra-bind /opt/licenses
```

- Bind-mounted into every container, no questions asked
- NOT reported to server, NOT used for scheduling
- For: scratch space, config files, license dirs

### Combined example

```bash
gowe-worker \
  --server http://localhost:8080 \
  --runtime apptainer \
  --pre-stage-dir /local_databases \
  --dataset boltz_weights=/local_databases/boltz \
  --extra-bind /scratch \
  --image-dir /scout/containers/ \
  --gpu --gpu-id 3
```

This worker:
- Auto-discovers datasets in `/local_databases/` (boltz, alphafold, chai)
- Adds alias `boltz_weights` → `/local_databases/boltz`
- Bind-mounts `/local_databases` and `/scratch` into every container
- Reports datasets `{boltz, alphafold, chai, boltz_weights}` to server

### CWL Hint: `gowe:ResourceData`

CWL tools declare dataset requirements via namespaced hints (safely ignored by other engines):

```yaml
$namespaces:
  gowe: https://github.com/wilke/GoWe#

hints:
  gowe:ResourceData:
    datasets:
      - id: boltz               # Must match worker dataset ID
        path: /local_databases/boltz
        size: 50GB
        mode: cache              # "prestage" or "cache"
```

**Modes:**
- `prestage` — Data MUST be pre-deployed; scheduler **requires** a matching worker
- `cache` — Scheduler **prefers** workers that have the data, but dispatches elsewhere if none available

### Scheduler Affinity

The scheduler matches task dataset requirements against worker datasets:

1. Parser extracts `gowe:ResourceData` hints → `StepHints.RequiredDatasets`
2. Scheduler propagates to `Task.RuntimeHints.RequiredDatasets`
3. `CheckoutTask()` filters by `prestage` (hard require) and scores by `cache` (soft prefer)
4. Worker picks up task → pre-stage-dir and extra-binds are injected as container mounts

### Verifying Worker Datasets

Check registered workers and their datasets via the API:

```bash
curl -s http://localhost:8080/api/v1/workers | python3 -m json.tool
```

Each worker's `datasets` field shows the map of dataset IDs to host paths.

## Docker Volume Mode (DinD)

When running workers inside Docker (Docker-in-Docker), tool containers need access to the same working directory. There are two approaches:

### Named Volume (Preferred)

Use `--docker-volume` (or `DOCKER_VOLUME` env) to share a named Docker volume between the worker and tool containers. The volume is mounted at the same path inside both containers, so no path translation is needed.

```yaml
# docker-compose.yml
worker-docker:
  environment:
    - DOCKER_VOLUME=gowe-workdir
  volumes:
    - /var/run/docker.sock:/var/run/docker.sock
    - gowe-workdir:/workdir

volumes:
  gowe-workdir:
    name: gowe-workdir
```

### Legacy: Host Path Mapping

Use `--docker-host-path-map` (or `DOCKER_HOST_PATH_MAP` env) to translate container paths to host paths. This is needed when using bind mounts instead of named volumes.

```bash
# Format: container_path=host_path:container_path2=host_path2
DOCKER_HOST_PATH_MAP="/workdir=/host/path/to/workdir"
```

**When to use which:**

| Approach | Use Case |
|----------|----------|
| Named volume (`DOCKER_VOLUME`) | Docker Compose deployments, single-host setups |
| Host path map (`DOCKER_HOST_PATH_MAP`) | Multi-host setups where host paths must be explicit |

## Systemd Service

Create `/etc/systemd/system/gowe-worker.service`:

```ini
[Unit]
Description=GoWe Worker
After=network.target docker.service
Requires=docker.service

[Service]
Type=simple
User=gowe
Group=gowe
ExecStart=/usr/local/bin/gowe-worker \
  --server https://gowe-server:8080 \
  --name %H \
  --runtime docker \
  --workdir /var/lib/gowe/work \
  --ca-cert /etc/gowe/ca.pem \
  --http-credentials /etc/gowe/credentials.json \
  --http-upload-url https://storage:9000/outputs/%H/{taskID}/{filename} \
  --log-format json
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
```

Enable and start:

```bash
sudo systemctl daemon-reload
sudo systemctl enable gowe-worker
sudo systemctl start gowe-worker
```

## Troubleshooting

### Worker not receiving tasks

1. Check registration:
```bash
curl http://server:8080/api/v1/workers/
```

2. Verify connectivity:
```bash
curl http://server:8080/api/v1/health
```

3. Check worker logs:
```bash
gowe-worker --debug
```

### Docker permission denied

```
Error: Got permission denied while trying to connect to the Docker daemon
```

Add user to docker group:
```bash
sudo usermod -aG docker $USER
# Log out and back in
```

### Apptainer image not found

```
Error: unable to pull image
```

Pre-pull images or configure a local registry:
```bash
apptainer pull docker://ubuntu:22.04
```

### Work directory full

Workers automatically delete a task's working directory (and its `_tmp` and
`_staging` siblings) once the server accepts the task's SUCCESS result.
Directories are retained when:

- the task **failed** or was cancelled (kept for debugging)
- the submission was run with `gowe submit --debug`
- the worker runs with `--keep-task-dirs`
- outputs are staged in place (`--stage-out local`), where downstream tasks
  read directly from the task directory

A task that runs again on the same worker (a retry, or a requeue after a worker
timeout, restart or removal) keeps its id but starts in a fresh, empty task
directory. Whatever the earlier attempt left is moved next to it as
`<task id>.attempt-N` (with `<task id>.attempt-N_tmp` /
`<task id>.attempt-N_staging`; N is the first free number). This happens on
every worker, with or without `--keep-task-dirs`, and the `.attempt-N`
directories stay even when a later attempt succeeds: they are removed only by
`--kept-task-dir-ttl` (see below), and each one can hold a full copy of the
staged inputs and partial outputs, so watch the disk on workers whose tasks are
retried often.
Absolute symlinks inside a moved directory that pointed into the task's own
directories now point at the new attempt's, or at nothing. A tool can no longer
resume from files its own earlier attempt left in the task directory. The
server keeps the earlier attempt's exit code and output, see
[Task attempt history](server.md#task-attempt-history).

#### Removing kept directories

`--kept-task-dir-ttl <duration>` (default `0`: never) removes kept task
directories once they are older than the given age. The worker checks in the
background right after start-up and then every hour; a positive value below
`1h` is refused at start-up, so a typo cannot delete fresh evidence. A
suggested value is `720h` (30 days).

When the worker keeps a directory it writes a small marker file next to it (not
inside, so tool output is unaffected): `<workdir>/<task id>.kept` or
`<workdir>/<task id>.attempt-N.kept`, holding the task id, the reason
(`failed`, `cancelled`, `debug`, `keep-task-dirs`, `earlier-attempt`) and the
time it was kept (`kept_at`, UTC). The marker moves with the directory when a
later attempt archives it as `.attempt-N`. The age is measured from the later
of `kept_at` and the marker file's modification time, so a marker file written
recently never makes an old `kept_at` count; a marker whose `kept_at` is in the
future is left alone. Ages use the host clock: a worker started with a wrong
clock can remove marked directories early or late. When the age exceeds the
TTL the worker renames `<base>`, `<base>_tmp` and `<base>_staging` to
`.gowe-swept-<name>-<number>` in the work directory, removes the marker, and
then deletes the renamed directories. Deleting a large tree can take long, but
it does not delay task starts; a `.gowe-swept-*` directory left behind by a
worker that stopped during the deletion is removed by the next sweep.

Kept directories are only removed while the worker is the only worker process
using its work directory. Every worker (with or without the flag) takes one of
two `flock` locks in the work directory while it runs. The first worker holds
`<workdir>/.gowe-worker.lock` exclusively and is the only one that can sweep;
every other worker holds a shared lock on `<workdir>/.gowe-worker.shared`. The
sweeping worker removes something only when no other worker process holds the
`.gowe-worker.shared` lock; otherwise it removes nothing and logs `work
directory is shared with another worker process; kept task directories are not
removed` once (WARN). When the first worker exits, another worker with the flag
takes over at its next hourly check and sweeps from the check after. A worker
that starts while a sweep is moving directories aside waits until that is done
(not for the deletion that follows). If the lock files cannot be created or
locked, the worker logs a WARN, runs tasks as before and never removes kept
directories. Workers of older versions do not take these locks and are not
detected: do not enable `--kept-task-dir-ttl` on a work directory shared with
other workers.

Limits of this detection:

- A worker that could not take a lock (for example one running under another
  user on a group-writable work directory) is not seen by the sweeping worker
  either.
- The locks are `flock` locks. On a network file system where `flock` is local
  to each host (NFS mounted with `nolock` or `local_lock=flock`, Lustre with
  `localflock`), workers on different hosts do not see each other. Leave the
  flag off there, or give every worker its own work directory.
- The repository's `docker-compose.yml` runs its workers on one shared work
  directory, so the flag never removes anything in that set-up.
- After an older worker version has run on the work directory (a rollback),
  delete the `*.kept` files before enabling the flag again: the older version
  does not move or remove markers when a task runs again, so a marker can
  sit next to a newer directory of the same task.

What is swept:

- directories of tasks that failed or were cancelled (including a task left for
  requeue when the worker shut down), of `gowe submit --debug` jobs and of
  successful tasks on a `--keep-task-dirs` worker;
- earlier attempts' `.attempt-N` directories, also of a task that is running
  right now.

What is never swept:

- a directory without a marker: one whose outputs are referenced in place
  (`--stage-out local`, or a failed stage-out), the directory of a task this
  worker is running, one left by a run the worker was killed during (it gets an
  `earlier-attempt` marker only if the task runs again on this worker), and a
  successful task's directory whose SUCCESS report the server did not accept;
- a directory whose name is the id of a task this worker is running;
- anything in a work directory another worker process uses (see above);
- anything outside the work directory: the marker's file name must be its task
  id or `<task id>.attempt-<number>`, otherwise it is skipped with a WARN, as
  is a marker that cannot be read, is not a regular file (a symlink is not
  followed) or is larger than 4 KiB, and one with a zero `kept_at`. A symlink
  in place of a task directory is unlinked, its target left alone; symlinks
  inside a removed directory are not followed.

Directories kept before this version have no marker and are never removed by
the worker; remove them by hand (see below). Removing a directory by hand
without its marker is harmless: the next sweep that finds the marker expired
removes it.

Staged copies in a shared stage-out directory (`--stage-out file:///...`) or in
Shock are not cleaned by the worker; submission-level retention of those
intermediates is tracked in [#159](https://github.com/wilke/GoWe/issues/159).

Directories without a marker (or all of them, on a worker without
`--kept-task-dir-ttl`) can be cleaned up by hand. For marked directories prefer
`--kept-task-dir-ttl`: the command below removes every directory of the work
directory last modified more than 7 days ago, also one whose outputs
downstream tasks still read in place (`--stage-out local`, or a failed
stage-out), and leaves the `.kept` marker files behind:
```bash
# Remove task directories older than 7 days (markers stay)
find /var/lib/gowe/work -mindepth 1 -maxdepth 1 -type d -mtime +7 -exec rm -rf {} \;
```

A variant that also removes the marker `<dir>.kept` of each directory it
removes:
```bash
find /var/lib/gowe/work -mindepth 1 -maxdepth 1 -type d -mtime +7 \
  -exec sh -c 'rm -rf "$1" && rm -f "$1.kept"' sh {} \;
```

Or configure the cleanup via cron:
```cron
0 2 * * * find /var/lib/gowe/work -mindepth 1 -maxdepth 1 -type d -mtime +7 -exec sh -c 'rm -rf "$1" && rm -f "$1.kept"' sh {} \;
```
