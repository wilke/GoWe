# Upgrading GoWe

Version-specific operator guidance. Routine upgrades (stop server, replace binaries,
restart) need no special steps — schema migrations run automatically at startup. Entries
below cover the exceptions.

## 0.45.x → next

- **New**: server admins can pause the hand-out of worker tasks (server, worker group or worker) and stop new
  submissions: `gowe admin queue`, `GET`/`PUT /api/v1/admin/queue`, the admin fleet page. See
  [Queue pause](tools/server.md#queue-pause) and the
  [worker upgrade steps](PRODUCTION.md#upgrading-workers-without-losing-work). Only the server and the CLI need the new
  version, not the workers.
- New columns `workers.paused`, `workers.paused_by` and `workers.paused_at` are added at start-up, on SQLite and
  PostgreSQL; no manual steps.
- **Downgrade**: an older server ignores the pauses. It hands out tasks and accepts submissions at once, whatever is
  paused. The settings stay in the database and apply again after the next upgrade; check `gowe admin queue status`
  then.
- A worker whose record the server cannot read at checkout gets an error (`500`) instead of possibly a task.

## 0.45.0 → 0.45.1

- **Behaviour change**: 0.45.0 refused service identities (`<name>@service.gowe`) on every worker group whose rule
  does not list them, including groups without a rule, the default group and servers without rules. 0.45.1 treats
  them like signed-in users: groups without a rule and the default group are open to them (with `default_deny` on,
  only the default group among those), and a group with a rule admits them only when it lists them in `users`
  (`admins: true` does not). **Before upgrading from 0.45.0**: every group without a rule, the default group
  included, becomes open to every service token again; give a group a rule if it must stay closed to programs.
  Rules written for 0.45.0 that list a service identity keep working. A rule on the default group that was created
  only to admit a program under 0.45.0 still closes the default group to everyone it does not list, and can now be
  deleted. The other 0.45.0 limits for service identities (workflow replace, names, ownership) are unchanged.

## 0.40.x → next

- **Behaviour change** (group part superseded by 0.45.1, see above): a service identity (`<name>@service.gowe`) may
  use only worker groups whose rule lists it in `users`; a group without a rule (the default group included) and a
  server without rules are closed to it. Before upgrading, list each service identity in the rules of the groups it
  uses (`gowe admin worker-groups set <group> --user <name>@service.gowe`, keeping the rule's other users), or its
  submissions are refused (`403`) and its queued steps fail at dispatch. A service identity's
  `PUT /api/v1/workflows/{id}` is now `403`, and its `POST /api/v1/workflows` under a name another creator's workflow
  has is `409`; it may delete or relabel only workflow rows it created (ownerless rows included: `403`).
  - Creating a rule for a group that had none makes it a listed group, which closes it to every human user not in
    that rule. List the humans who use the group too, or set `admins: true` where only admins should keep it.
  - Work already QUEUED or RUNNING is not stopped by the new rule; it applies to new submissions, dispatches and
    retries.
  - Resolution by name now prefers a workflow row whose creator is not a service identity (newest first among
    equals): a row a service identity created earlier under a name someone else also uses no longer wins a by-name
    lookup (a name in a submission's `workflow_id`, `GET /api/v1/workflows/{name}`, `gowe://<name>`). Programs
    should submit by workflow id: a person's workflow registered later under the same name wins every by-name
    lookup, the service identity's own included. Child workflow rows of sub-workflow
    steps now record the parent submission's submitter as creator.
- **Deprecation**: `--upload-shock-token` and `--upload-s3-secret-key` (secrets on the server's command line, readable
  by every local process in `/proc/<pid>/cmdline`) still work in this release with a start-up WARN and will be refused
  in the next one. Move the secret to a file and pass `--upload-shock-token-file` / `--upload-s3-secret-key-file`
  (regular file, mode 0600 or stricter). Giving a flag together with its `-file` form is a start-up error.
  `deploy/apptainer/start-services.sh` now writes `SHOCK_TOKEN` to `$DATA_DIR/server/shock-token` (mode 0600) and
  passes the file.
- **Behaviour change**: `GET /api/v1/health` answers only `status` and `version` to a caller without credentials
  (including the anonymous user of `--allow-anonymous`); the Go version, uptime, scheduler, executors, worker summary
  and `token_blessing` need an authenticated caller. A request carrying credentials is now authenticated, so invalid
  credentials on it answer `401`. Probes and start scripts that only test for an answer are unaffected.
- **Behaviour change**: a `500` answer carries the error detail only for server admins. Any other caller (workers
  included) gets `internal error; ask a server admin (request <id>)`; the server logs the detail with that request id.
  A workflow registration or update (`POST`/`PUT /api/v1/workflows`) whose document fails conversion now answers `400`
  `CWL parse error: …` to every caller (some of these were `500` before), and a server-side failure while checking
  labels in `PATCH /api/v1/workflows/{id}/labels` answers `500` (was `422`).
- **Behaviour change**: workers get queued tasks by the priority of their top-level submission, then task priority,
  then the age of the top-level submission, then task age (see [Worker queue order](tools/server.md#worker-queue-order)).
  Before, only task priority and task age counted, so several large submissions advanced stage by stage together.
  Service-mode workers keep the old order.
- New columns `submissions.priority`, `submissions.root_submission_id`, `tasks.submission_priority` and
  `tasks.root_created_at` (and two indexes) are added and filled in for existing rows at start-up, on SQLite and
  PostgreSQL; no manual steps. `gowe-db-copy` copies them.
- New admin route `PUT /api/v1/admin/submissions/{id}/priority`, CLI `gowe admin set-priority`, and an admin control on
  the UI submission page.
- Workers need no upgrade: the checkout answer only gains the optional task field `submission_priority`. After rolling
  back to an older server, submissions and tasks it creates lack the new values; the next start of a new server fills
  them in (children get their top-level submission's priority back).
- **Behaviour change**: with `--upload-backend local` the upload directory (`--upload-local-dir`) is restricted to
  the server's Unix account (mode 0700) and each upload gets its own 0700 folder; the server refuses to start when the
  directory (symbolic links resolved) is not a directory owned by its account. Workers that read uploads as `file://`
  inputs from a shared file system must run under the server's Unix account (same uid).
- **Behaviour change**: `GET /api/v1/files/download` serves non-admins only their own uploads and outputs of a
  submission they may read (with `submission_id`); see [server.md](tools/server.md#get-apiv1filesdownload).
- **Behaviour change**: a worker refuses a tool without a container (no `DockerRequirement`) unless it is started with
  `--allow-host-tools`: such a task is reported `FAILED` before staging, and a worker without the flag registers
  `host_tools: false`, so the server offers it only tasks that run in a container: a tool with a `DockerRequirement`
  (in requirements or hints), or a task without a tool that names an image. A `gowe:Execution.docker_image` hint alone
  does not put a tool in a container. A step whose tool has no container, while no online worker of its group runs
  host tools, is deferred and then failed by the dispatch preflight, and a queued task in that state is reported as
  stuck (failed with `--stuck-task-action fail`); both messages name `--allow-host-tools`. `--runtime none` requires
  the flag (start-up error otherwise). **The default `--runtime` of `gowe-worker` is `none`**, so a worker started
  without `--runtime`, or whose declared runtimes are not installed (they are dropped with a WARN), no longer starts
  unless it has `--allow-host-tools`. The test and development workers (`docker-compose.yml`,
  `scripts/run-all-tests.sh`) and the conformance scripts set it. A workflow with container-less tools needs a
  container added to those tools or a worker group whose workers opt in with `--allow-host-tools`.
- **Behaviour change**: on workers and in the server's host executors a task fails when one of its collected outputs
  (or its `stdin`) resolves outside the task's directories and the job's inputs, or is a link that does not resolve
  (dangling). A `File` or `Directory` written in the tool's own `InitialWorkDirRequirement` listing is now copied into
  the working directory there also when the tool runs on the host (container runs already copied it; host runs linked
  it), so outputs naming it are collected; `cwl-runner` still links it on the host. These copies are bounded per task
  (100,000 entries, 1 GiB), and any `InitialWorkDirRequirement` directory copy whose source contains its destination
  or the task's working directory is refused.
- **Behaviour change**: a staged `InitialWorkDirRequirement` link (and the path checked for it) for a source written
  as a link followed by `..` now leads to the file the system opens for that path (the link is followed before `..`),
  not to the lexically shortened path; this holds on every worker and host executor, with or without `--input-root`.
- **Behaviour change**: all web UI sessions end at the upgrade: sessions are now stored by a hash of their id with the
  token encrypted, and start-up deletes those stored in the earlier form, so every signed-in user signs in again.
- **Behaviour change**: a web UI sign-in needs the token-encryption key (`GOWE_TOKEN_KEY` or `--token-key-file`);
  without one, sign-ins are refused unless the server runs with `--allow-plaintext-tokens`, as delegated submissions
  already were.
- **Behaviour change**: one CWL JavaScript expression evaluation (its `expressionLib` included) may take at most
  `--expression-timeout` (server, worker and `cwl-runner`; default `30s`; `0` = no limit, with a start-up WARN on
  server and worker); an evaluation over it fails. Limits that are not configurable: an expression result nested
  deeper than 512 levels, holding more than 4,000,000 values or more than 64 MiB of text, or cyclic, is refused;
  goja's recursive built-ins (`JSON.parse`, `JSON.stringify`, `Array.prototype.flat`, array-to-text conversion) walk
  at most 1000 levels; inputs (`inputs`, `self`) are readable to a depth of 20,000.
- **Behaviour change**: a worker's http(s) stage-in always refuses link-local addresses (`169.254.0.0/16`, which holds
  the usual metadata address `169.254.169.254`, and `fe80::/10`) and the cloud metadata addresses `100.100.100.200`
  and `fd00:ec2::254`, checked on the resolved address of every connection, redirects included. Hosts named in
  `--staging-token-http-hosts`, `--shock-host`, `--http-credentials` or `--http-upload-url` are exempt. The new
  `--stage-in-deny-private` also refuses loopback, private and unspecified addresses.
- **Behaviour change**: container image references (`dockerPull`, `dockerImageId`, `gowe:Execution.docker_image`) must
  not start with `-` or contain white space or control characters, and a relative `.sif` name must not contain a `..`
  element; registration refuses such a reference (`400`) and the worker checks again before launch. On a worker a
  relative `.sif` name without `--image-dir` is refused (the task fails before launch); symbolic links inside the image
  directory are followed as before, and absolute `.sif` paths are used as given.
- **Behaviour change**: on workers and in the server's host executors a task fails when an output is a FIFO, socket or
  device. On every executor (`cwl-runner` included) a task fails when an output's `basename` is not a plain file name
  (empty, `.`, `..`, or containing `/`); a `stdout`/`stderr` file name must be a local relative name.

## 0.32.x → next

GoWe-issued service tokens give programs such as the model router an identity of their own (`<name>@service.gowe`;
see [Service tokens](security/authentication.md#service-tokens)). The new table `service_tokens` is created
automatically at startup on SQLite and PostgreSQL; no manual steps. `gowe-db-copy` copies it.

- **Behaviour change**: usernames ending in `@service.gowe` are now reserved. A BV-BRC or MG-RAST token claiming such a
  username is refused with `401` (also with `--insecure-skip-token-verify`), and the web UI login refuses it. Such a
  username is never an admin, even when listed in `--admins`, `GOWE_ADMINS` or the config file.
- A credential containing `gowe_svc_` is now handled only as a service token, never as a BV-BRC token.
- `gowe --token-file FILE` reads the CLI's token from a file and takes precedence over `gowe login`. The file must be a
  regular file (a symbolic link is refused, never followed), owned by the user running `gowe`, mode 0600 or stricter,
  at most 4096 bytes.
- **Behaviour change**: the BV-BRC executor no longer falls back to the server's own BV-BRC account to **start** a job
  whose task carries no submitter token; such a task fails with `no user token for BV-BRC submission`. Before, an
  anonymous submission on a server whose `--anonymous-executors` listed `bvbrc` ran BV-BRC apps as the server's
  account (a combination that was neither documented nor tested). The server account still answers `/apps` and polls,
  cancels and reads logs of existing jobs. Service identities are refused the BV-BRC executor at submission (`403`), at
  dispatch and on retry.
- **Behaviour change**: a request with more than one `Authorization` header (or more than one `X-MG-RAST-Token`
  header) is refused with `401`. Before, only the first was read.
- **Behaviour change**: a submission without the submitter's BV-BRC token (anonymous, or a service identity) that
  needs the BV-BRC executor is refused at submission with `403`; remove `bvbrc` from `--anonymous-executors` (the
  server logs a WARN at start-up while it is listed). If such a task still reaches the scheduler it fails once,
  without retries. Rolling back to an older server restores the old fallback to the server's own BV-BRC account.
- **Behaviour change (security fix)**: `GET /api/v1/submissions/{id}/tasks/{tid}` and `.../logs` now answer `404`
  when the submission does not exist or the task belongs to another submission. Before, an unknown submission id
  skipped the ownership check, so a logged-in user who knew a task id could read another user's task and its output.
  The web UI's task pages check the same way.
- **Behaviour change**: an `Authorization` (or `X-MG-RAST-Token`) header that is present but empty is refused with
  `401`. Before, it was treated as no credential, which is anonymous access on a server with `--allow-anonymous`.
- A service identity cannot be a worker group manager: the admin API refuses it in `managers` (`400`); a stored rule
  that names one is loaded with that entry ignored (one WARN per reload), not refused at start-up.
- At start-up the server logs one WARN naming user rows in the `@service.gowe` realm that a service token did not create.
- **Before rolling back** to an older server binary, remove every `…@service.gowe` name from the worker group rules
  (`users` and `managers`): an older server does not reserve the realm, so with `--insecure-skip-token-verify` or
  `--allow-unverified-mgrast` anyone could claim such a name and its group access.
- Revoking every token of a name does not remove the identity: its user row, the worker group rules that name it and
  its submissions stay, and a new token with the same name is the same user and inherits them. Remove the name from the
  rules to retire an identity.

## 0.31.x → next

A task that runs again starts in a fresh task directory (#368). No manual steps; roll workers to get it.

- **Behaviour change**: when a task is retried or requeued and runs again on the same worker, the worker moves what the
  earlier attempt left (`<task id>`, `<task id>_tmp`, `<task id>_staging`) to `<task id>.attempt-N*` and starts in an
  empty directory. Before, the new attempt ran on top of the old files, and a tool with `InitialWorkDirRequirement`
  entries failed every further attempt with `file exists`.
- The `.attempt-N` directories are kept on every worker, with or without `--keep-task-dirs`, also when a later attempt
  succeeds; only `--kept-task-dir-ttl` (below) removes them. Watch the work directory of workers whose tasks are
  retried often.
- A tool that resumed from files its own failed attempt left in the task directory no longer finds them.

New worker flag `--kept-task-dir-ttl` (default `0`, off): removes kept task directories (failed, cancelled, `--debug`,
`--keep-task-dirs`, `.attempt-N`) once they are older than the given age (at least `1h`; e.g. `720h`), checked at
start-up and hourly. Only directories with a `<dir>.kept` marker next to them are removed; workers write the marker
from this version on, so directories kept by an older worker have none and must still be removed by hand. See
[Removing kept directories](tools/worker.md#removing-kept-directories). After a rollback to an older
worker, delete the `*.kept` files in the work directory before using the flag again.
Kept directories are removed only when the worker is the only worker process on its work directory (lock files
`.gowe-worker.lock` and `.gowe-worker.shared` there; workers of older versions are not detected).

The server keeps a history of a task's earlier attempts in a new table `task_attempts` (exit code, stdout/stderr,
worker, times; the newest 20 per task; see [Task attempt history](tools/server.md#task-attempt-history)). The table is
created automatically at startup on SQLite and PostgreSQL; no manual steps. `gowe-db-copy` copies it.

- **Behaviour change**: a retried worker task now shows an empty output (no stdout, stderr, exit code or end time)
  while it waits in the queue; the failed attempt's output is in the history. Before, the queued task still showed the
  failed attempt's stderr and end time.
- After a rollback to an older server binary, deleting a submission leaves its `task_attempts` rows behind. They are
  harmless (nothing reads them) and are not cleaned up automatically.

## 0.24.x → next

Capacity-aware checkout (#324). No manual steps; the schema gains nullable `workers.max_cpus` / `max_mem_mb`.

- Workers now report their effective `--max-cpus` / `--max-mem` at registration. A worker that does not report them
  (older binaries, or undetected memory) has NULL capacity and is **not** fit-checked, exactly as before. Roll workers
  to get gating.
- The scheduler now evaluates `ResourceRequirement` (including `$(inputs...)` expressions and step-level
  requirements) into the task's `cores` / `ram_mb` at dispatch.
- **Behaviour change**: a task that asks for more cores or memory than every capacity-reporting worker in its group is
  no longer checked out and failed by the worker after three attempts. While the group has online workers, the dispatch
  preflight fails the step (after `--preflight-deferral` ticks) with a capacity reason such as
  `no online worker in group "esviritu" has >= 64000 MiB (largest 32000 MiB)`; scatter steps are checked per iteration
  before any task is created. If the group has no online worker the step dispatches and queues as before, and the
  stuck-task detector reports (or, with `--stuck-task-action=fail`, fails) it with the same reason once workers return.
- Requirements that cannot be evaluated server-side (for example depending on `File.size`) are not gated; the worker
  still enforces them.

Stage-out keeps the output directory layout (#332). No manual steps; roll workers to get it.

- Files are now staged to `<stage-out>/<task-id>/<path relative to the task output directory>` instead of
  `<stage-out>/<task-id>/<basename>`. Two outputs sharing a basename in different subdirectories (for example
  `d/a/f` and `d/b/f`) no longer overwrite each other. Top-level outputs keep the old location. Outputs outside the output
  directory stage as `<task-id>/<basename>`.
- A `Directory` output produced inside the task output directory now has its `location` rewritten to the staged
  directory under the stage-out root. Such directories without a `listing` (`loadListing: no_listing`, shallow-listing
  subdirectories, `cwl.output.json` directories) are copied whole; inside the copy, symlinks to files are followed while
  symlinks to directories outside the tree (bind-mounted datasets, input directories) are recreated as symlinks, not
  copied.
- `Directory` outputs that live outside the task output directory — an input `Directory` echoed back through
  `outputEval` or `cwl.output.json`, or an `InitialWorkDirRequirement` symlink to one — are never copied; their
  `location` is left untouched and only their `listing` entries (if any) are staged, exactly as before.
- Because `Directory` outputs no longer reference the worker task directory, that directory is now removed after a
  SUCCESS report (it was previously kept forever whenever a `Directory` output existed). Failed tasks still keep theirs,
  and so does any task whose stage-out partially failed (a `Directory` with an unstaged listing entry keeps its local
  location rather than pointing at an incomplete copy). Directory stage-out is skipped for `ws://` destinations
  (unchanged behaviour: the task directory is kept).
- `--http-upload-url` accepts a new `{relpath}` token (output path below the task root). `{filename}` / `{basename}` are
  unchanged. The Shock stager records it as the `relpath` node attribute and the S3 stager appends it to the key prefix.
- **Behaviour change**: if two distinct source files map to the same destination path, the task now fails with
  `stage-out: destination <path> claimed by both <a> and <b>` instead of silently overwriting one with the other. The
  failure is reported as permanent (no retries — the layout is a property of the tool) and the task directory is kept
  for inspection.

## 0.21.x → 0.22.0

Provider-token containment (`security!:`). Do these in order:

1. **Back up** `gowe.db` and the token key. Old backups still hold key-protected credentials on terminal task rows.
2. **Worker start scripts**: switch to `--worker-key-file` (0600 file). The 0.22 worker refuses the key on argv
   (`--worker-key`) and in the environment (`GOWE_WORKER_KEY`): both are readable by same-uid host processes. Production start
   scripts that still pass `--worker-key "$KEY"` on argv (or export `GOWE_WORKER_KEY`) must switch before rolling, otherwise
   the 0.22 worker exits at startup.
3. **Upgrade the server.** At startup it clears stale credentials from terminal task rows (raw sweep, logged) and strips the
   unblessed token request from queued pre-upgrade tasks (WARN with count; they run without the token in their
   environment — the staging credential stays on the row for data staging, only the injection request is removed). The server
   now refuses unblessed token requests (`400 TOOL_NOT_BLESSED`), so `genome-analysis-pipeline` fails until step 5. Do NOT bless yet.
4. **Roll EVERY worker** in the groups the blessing will allow to 0.22 (the worker verifies the blessed image digest before injecting).
5. **Then bless** the three helper tools: `gowe admin blessings --pending`, then
   `gowe admin bless <workflow>/<tool> --image-file /scout/containers/python.sif` for `bvbrc-get-genome-id`,
   `bvbrc-wait-for-pgfams`, `bvbrc-create-genome-group` (or restrict the blessing's `worker_groups` to groups already rolled).
   Why this order: a 0.21 worker that checks out a blessed task injects the token on the old gate (no image digest check, no
   `--containall --cleanenv`, no env allow-list, no post-task scrub).
6. **Verify**: `/api/v1/health` (as an authenticated caller) shows `token_blessing: "enforce"`; submit the pipeline; `gowe_token_grants_total{outcome="granted"}`
   increments; `denied_*` stays at zero for expected workloads.

What changes for users: a tool gets the token only if its own document requests it (hints) AND it is blessed; a step cannot
request it; job `cwl:requirements` and step-level image settings are refused on token-requesting steps; `--token-inject-groups`
is staging-only and deprecated; worker tasks get a staging credential only when they have `ws://`/`shock://` inputs or an
output destination (passthrough mode no longer puts the token in every task); `gowe:Execution` under `requirements` is
rejected at registration. `--token-blessing=dev` (with `--dev-image-dir`) exists for development only and is announced loudly.
Requeue with the retry API, not SQL.

## 0.19.x → next

Server-side workspace pre-staging (`--workspace-staging server`) behavior change (#267): a
submission whose `ws://` input(s) cannot be staged after 10 consecutive scheduler-tick
attempts now **fails outright** (`state: FAILED`, `error.code: "PRESTAGE_FAILED"`) instead
of silently dispatching with the unstaged `ws://` location left in place — that fallback
could never succeed anyway, since a dispatched task in this deployment mode never carries
the submitter's credential to stage `ws://` itself. No script should have depended on the
old fallback; if one polled for a task-side "unsupported scheme ws" failure as its signal
that pre-staging failed, it will now see the submission itself FAIL faster and with the
real cause. `PUT /submissions/{id}/retry` on a `PRESTAGE_FAILED` submission (or one whose
inputs still carry an unstaged `ws://` location) now resets it to `PENDING` instead of
`RUNNING` so pre-staging re-runs; an ordinary task-failure retry is unchanged. `POST
/submissions` also now rejects (400 `VALIDATION_ERROR`) any `ws://` input or
`output_destination` path containing a non-ASCII character, which the BV-BRC Workspace API
cannot escape — see [`PRODUCTION.md`](PRODUCTION.md#server-side-workspace-pre-staging---workspace-staging-server)
and [`API_GUIDE.md`](API_GUIDE.md) §6.

## 0.15.x → next

Dispatch/staging attribution (#184 PR2) adds `tasks.dispatched_at`, `tasks.stage_in_ms`,
`tasks.stage_out_ms`, and four `submissions` staging timestamps
(`prestage_started_at`/`prestage_completed_at`/`poststage_started_at`/`poststage_completed_at`).
All eight columns are nullable and added via the normal idempotent `ALTER TABLE ADD COLUMN`
migration path — no manual step is required. Two behavior changes an operator should know
about:

- **`started_at` is now `NULL` on `QUEUED` worker and bvbrc tasks in the API/UI.**
  `submitAndUpdateTask` no longer stamps `started_at` for those two executors at dispatch
  time (`CheckoutTask` and, for bvbrc, `MarkTaskRunning` on first observed platform
  `RUNNING` are the sole writers now — see `internal/scheduler/loop.go`). Previously a
  `QUEUED` worker/bvbrc task carried a stale dispatch-time `started_at` that looked like a
  live duration but was not one; this is a deliberate fix, not a regression. Any script that
  read `started_at` off a `QUEUED` task row will now see `null` instead of that stale
  timestamp. The submission `/timing` endpoint's trust rules (added in the prior release)
  already treated a `QUEUED` task's `started_at` as untrustworthy, so its output is
  unaffected; the UI's "Duration" column on a `QUEUED` row now correctly shows `-` instead
  of a ticking (and misleading) live value.
- **Migration window:** a task that is `QUEUED` at the moment of the upgrade keeps whatever
  `started_at` value the old server wrote until it next reaches `RUNNING` or a terminal
  state — the migration only adds columns, it does not rewrite existing rows. The `/timing`
  trust rule (never trust a `QUEUED` row's `started_at`) is exactly the guard that makes
  this safe to ignore: both the pre-upgrade stale value and the post-upgrade `NULL` are
  already excluded from every duration computed there.

Worker/server version skew is safe in both directions: an old worker's `/complete` report
carries no `stage_in_ms`/`stage_out_ms` fields, so a new server simply persists `NULL` for
those columns (same as "staging did not occur"); a new worker talking to an old server has
those fields silently ignored by the old handler's decode struct. No coordinated rollout is
required — workers and servers can be upgraded independently and in either order.

The `GET /api/v1/submissions/{id}/timing` response (and `gowe status --timing`) gains
`dispatch_s`, `checkout_wait_s`, `stage_in_s`, `compute_s`, and `stage_out_s` per task, and
`prestage_s`/`poststage_s` on the submission — see [`API_GUIDE.md`](API_GUIDE.md) §7. The
CLI `--timing` table grows the corresponding columns; the web UI is unchanged aside from the
`started_at`-nulling behavior above.

Also new and entirely optional: Prometheus metrics on a second listener, off by default —
`--metrics-addr`, `--metrics-workflow-label`, `--metrics-label-cap` (see
[`docs/tools/server.md`](tools/server.md#metrics) and
[`PRODUCTION.md`](PRODUCTION.md#metrics)).

## 0.14.x → 0.15.0

0.15.0 ([CHANGELOG](../CHANGELOG.md)) changes four things an operator has to know about:
scatter over sub-workflows becomes non-blocking (#164), worker task directories are cleaned
up after success (#157, shipped in 0.14.0 and documented here because most deployments
skipped that release), Workspace stage-out goes through verified Shock uploads (#171, #172,
#175), and an admin recovery path exists for outputs delivered before the fix (#180).

### Scatter over sub-workflows becomes non-blocking

0.15.0 replaces the inline serial sub-workflow executor with persisted proxy tasks paired
1:1 with child submissions
([ADR-0011](adr/0011-scatter-subworkflow-proxy-tasks.md), issue #164).

**Before upgrading: cancel any in-flight scatter-over-subworkflow submissions.**

Why: the pre-0.15 code never persisted the parent step's `DISPATCHED` state, so after the
upgrade the new scheduler sees the step as `READY` and re-dispatches the whole scatter
from scratch — creating a duplicate set of children — while the old-style children already
in the database become orphans that run to completion with their results discarded.
Submissions without sub-workflow steps are unaffected.

If orphaned children are already present after an upgrade (old rows whose
`parent_task_id` points at a task that was never persisted), either let them finish (their
results are discarded) or clean them up:

```sql
UPDATE submissions SET state='CANCELLED'
WHERE state IN ('PENDING','RUNNING')
  AND parent_task_id != ''
  AND parent_task_id NOT IN (SELECT id FROM tasks);
```

Also note two API behavior changes in 0.15.0:

- `GET /api/v1/submissions` excludes child submissions by default; pass
  `include_children=true` to list them (see [`API_GUIDE.md`](API_GUIDE.md) §7).
- `DELETE /api/v1/submissions/{id}` returns `409 Conflict` while any descendant child
  submission is active — cancel first and let the cascade finish.

### Worker task-directory cleanup (0.14.0, #157 / PR #158)

Workers now delete `<workdir>/<task-id>` and its `_tmp` and `_staging` siblings as soon as
the server has accepted the task's **SUCCESS** result. Before 0.14.0 every task's staged
inputs, scratch space, and output originals stayed on disk forever (production workers had
accumulated 16–18 GB each).

Directories are **retained** when:

- the task **FAILED** or was cancelled (SKIPPED) — these never reach the cleanup path;
- the submission was made with `gowe submit --debug` (persisted as the submission label
  `debug=true` and propagated to every task as `RuntimeHints.Debug`) — per-job retention
  for troubleshooting;
- the worker runs with `--keep-task-dirs` — keeps everything that lands on that worker;
- any reported output location still resolves into the task directory — the guard for
  in-place stage-out (`--stage-out local`, or a shared-filesystem stager without a
  stage-out directory) and for a failed `StageOut` that fell back to the local path. In
  those configurations the task directory *is* the store downstream tasks read from.

With a copying or uploading stage-out (`file:///shared`, `shock://`, `s3://`, `ws://`) the
staged copy is the inter-task hand-off, so deletion right after the report is safe.

What is **not** cleaned: the staged intermediates themselves. Files copied into the shared
stage-out directory (`--stage-out file:///...`) or uploaded to Shock stay after the
submission completes; submission-level retention is tracked in #159. If you relied on
inspecting a successful task's working directory after the fact, use `gowe submit --debug`
for that job or `--keep-task-dirs` on the worker.

### Workspace stage-out through verified Shock uploads (#171, #172, #175)

Before 0.15.0 the scheduler's `ws://` post-staging (`--workspace-staging server`) and the
CLI's Workspace input upload (`gowe submit --workspace-upload`) put the file bytes into the
inline `Content` field of `Workspace.create`. That field is a JSON string, and
`encoding/json` replaces every byte that is not valid UTF-8 with U+FFFD (three bytes for
one), so **every binary output delivered to a Workspace before 0.15.0 is corrupt in the
stored copy** (gzip, float arrays, PDBs with non-ASCII bytes, ...) while text outputs
round-tripped intact. The web UI's workspace upload had its own defects, fixed at the same
time: its small-file branch handed raw bytes to `Workspace.create`, which base64-encoded
them into the object, and its large-file branch read the Shock URL from the wrong
`ObjectMeta` slot. The engine recorded the pre-upload size and reported
`output_state=delivered`, so nothing looked wrong until a downstream sha256 manifest
failed (#172). The original bytes are not present in the stored copies; recovery needs
the local originals (see the next subsection). The entangled #171 bug — the engine parsed
the Workspace `ObjectMeta` tuple with the wrong slot layout (Shock URL is slot 11, not 10)
— was fixed with it.

0.15.0 uses the Workspace service's own upload protocol for **every** file, with
verification (normative description in [`SPECIFICATION.md`](../SPECIFICATION.md) §10.6):
`Workspace.create` with `createUploadNodes` → multipart `PUT` of the bytes to the returned
Shock node with an exact `Content-Length` → check of the Shock reply (size, md5 when
present) → `Workspace.update_auto_meta`, whose reply must echo the size. A failed upload
deletes its own placeholder object; there is no size below which bytes go back through
the JSON field. Only zero-byte files are stored inline.

What changes for operators:

- **Server `--workspace-url`** now configures both the scheduler's stager and the web UI's
  workspace browser/uploads (default: the production BV-BRC Workspace).
- **The web UI acts as the logged-in user only.** The server's service-account
  (`BVBRC_TOKEN`) path for user workspace operations is gone; every browse, list, and
  upload uses the session token. A session without a token gets `401` on the UI API and a
  redirect to `/login` on pages.
- **`--upload-max-size`** (default 1 GB) now also caps web UI workspace uploads (`413`
  when exceeded). Uploads larger than 32 MiB spill to disk instead of RAM.
- **CLI:** `gowe submit --workspace-upload` takes `--workspace-url` (or
  `GOWE_WORKSPACE_URL`), retries with a fresh node per attempt, and cleans up on Ctrl-C.
- **Stage-out streams from disk** — no whole-file buffering, so multi-GB outputs no longer
  need equivalent RAM on the server. The PUT is bounded by a progress watchdog
  (5 minutes without progress), not a total timeout.
- **Text outputs are Shock-backed too.** `Workspace.get` on a staged-out object returns
  the Shock node URL as its `data`, not the content; anything that read `_gowe_outputs.json`
  inline out of `Workspace.get` must follow the URL (or use `get_download_url`). GoWe's
  own stage-in path is unaffected.

### Admin recovery of Workspace outputs (#180)

Two admin-only endpoints and matching CLI commands verify and repair Workspace deliveries
(request/response detail in [`API_GUIDE.md`](API_GUIDE.md) §10):

| Operation | What it does |
|-----------|--------------|
| `gowe admin verify-outputs <id>` / `--all [--output-state ...] [--since YYYY-MM-DD]` | `POST /api/v1/admin/submissions/{id}/verify-outputs` — read-only; downloads every `ws://` output (child submissions included) and compares it to the sha1 checksum and size the worker recorded before upload. |
| `gowe admin redeliver <id> [--dry-run]` | `POST /api/v1/admin/submissions/{id}/redeliver` — locates the local original of each failing file by checksum+size among the task outputs, re-uploads it through the verified stager to the same path, re-verifies, rewrites the manifest, and sets `delivered` (restoring `COMPLETED` for an `OUTPUT_STAGING_FAILED` failure) only when every output verifies. |

Requirements and limits:

- The server must be started with **`--redeliver-source-dirs <dir>[,<dir>...]`**, the
  allowlist of local directories originals may be read from (typically the shared
  stage-out directory, e.g. `/scout/wf/data`). Symlinks are resolved and only regular files
  of the recorded size are opened. Without the flag `redeliver` refuses every local
  re-upload (originals report `original_missing`).
- Workspace staging must be configured (`--workspace-staging server`), otherwise `503`.
- Both operations use the **submission's stored token only** — the admin's token has no
  write access to another user's home. A missing or expired stored token yields `409`; the
  owner must re-submit.
- Only terminal submissions with `output_state` `delivered` or `upload_failed` are
  accepted (`409` otherwise, including `uploading`). One re-delivery per submission at a
  time; the final write is compare-and-set (`409` on a concurrent change).
- Nothing is ever deleted from the Workspace.

**Recommended post-upgrade procedure** for deployments that delivered outputs to a
Workspace before 0.15.0 — the local originals must still exist in the stage-out
directory (task-dir cleanup does not touch it):

```bash
# 1. Restart the server with the allowlist (plus your existing flags)
gowe-server ... --workspace-staging server --redeliver-source-dirs /scout/wf/data

# 2. Find every affected submission (read-only; exits non-zero when anything mismatches)
gowe admin verify-outputs --all --output-state delivered,upload_failed
gowe admin verify-outputs --all --output-state delivered,upload_failed --json > verify.json

# 3. For each submission with mismatches: plan, then repair
gowe admin redeliver sub_abc --dry-run     # would_reupload / original_missing per file
gowe admin redeliver sub_abc               # re-upload, re-verify, mark delivered

# 4. Confirm
gowe admin verify-outputs sub_abc
```

Outputs whose originals are gone (`original_missing`) cannot be repaired; regenerate them
by re-running the submission.
