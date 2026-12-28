# GoWe Server

The GoWe server is the main API server that manages workflows, submissions, and task execution. It provides a REST API, runs the scheduler loop, and coordinates multiple executor backends.

## Installation

```bash
# From source
go build -o gowe-server ./cmd/server

# Or install globally
go install github.com/me/gowe/cmd/server@latest
```

## Usage

```bash
gowe-server [flags]
```

### Flags

#### Core

| Flag | Default | Description |
|------|---------|-------------|
| `--addr` | `:8080` | Listen address (host:port) |
| `--db` | `~/.gowe/gowe.db` | SQLite database path (`:memory:` for testing), or a `postgres://` / `postgresql://` URL without a password to use PostgreSQL (see [Database](#database)) |
| `--default-executor` | `""` | Default executor type: `local`, `container`, `worker`, `bvbrc` (empty = hint-based). Server host executors (every type except `worker`, `bvbrc`; also the `local` fall-through) are for server admins only, and for the anonymous user as `--anonymous-executors` allows: anyone else gets `403` at submission and the step fails at dispatch. A personal server with a signed-in user needs that user in `--admins` to run steps on the host |
| `--image-dir` | `""` | Base directory for resolving relative `.sif` image paths in `DockerRequirement` |
| `--config` | `""` | Path to the server config file (JSON): `admins` and the PostgreSQL `database` block (see [Database](#database)); any other top-level key is a start-up error. The worker group access policy is stored in the database, not here (see [Worker Group Access](#worker-group-access)) |
| `--scheduler-poll` | `2s` | Scheduler poll interval |
| `--expression-timeout` | `30s` | Wall-clock time limit for one CWL JavaScript expression evaluation (`expressionLib` included); an evaluation over it fails the step (the scheduler evaluates `when`, `valueFrom`, scatter and ExpressionTool expressions in its tick, so an endless one would hold every submission), like any expression error. `0` = no limit. See [CWL-Specs §3.9.7](../CWL-Specs.md#397-evaluation-limits) |
| `--checkout-hold-after` | `10m` | After a queued task has waited this long for capacity on a worker that runs several tasks, that worker stops taking later tasks that need the same capacity (`0` disables; see [Capacity accounting at checkout](#capacity-accounting-at-checkout)) |
| `--workspace-staging` | `""` | Workspace staging mode: `server` (pre/post-stage `ws://` on server) or empty (passthrough to workers). A `shock://` output destination is never post-staged (`output_state` `skipped`): the workers upload it |
| `--shock-intermediate-expiration` | `30D` | Expiration of the Shock nodes workers create for intermediate outputs under a `shock://` output destination, in Shock's form (`^\d+(M\|H\|D)$`); empty = never. A task's outputs are intermediate only if its step feeds no workflow output, every consumer is a CommandLineTool certain to run on the worker executor whatever workers are online (forced/default executor `worker`, or the step's `gowe:Execution` says `executor: worker`; an auto-promoted DockerRequirement step or a `worker_group` alone does not count) and the submission is not a child; everything else (also any doubt) is final and never expires. The number must be at least 1. Invalid value: start-up error |
| `--workspace-url` | `""` | BV-BRC Workspace service URL for server-side staging and the web UI workspace browser/uploads, which always run under the logged-in user's own token (default: production) |
| `--reference-dirs` | `""` | Read-only reference data directories (e.g. `/local_databases`), repeatable and comma-separated. What lies below them is readable by the server's own file access for every submitter (size lookups, `secondaryFiles`, listings and `loadContents` of the steps it evaluates). Each must be an existing absolute directory, not a symbolic link, not `/`, and must not contain or lie inside the upload directory, a download directory or the server's staging directories under `$TMPDIR`, and must not contain a server file given by `--token-key-file`, `--worker-keys`, `--config`, `--auth-denylist`, `--tls-cert`, `--tls-key` or the SQLite `--db` (with its `-wal`/`-shm` files) (start-up error otherwise). It must also not contain the server's home directory, its BV-BRC token files (`~/.bvbrc_token`, `~/.patric_token`, `~/.p3_token`), `~/.pgpass` or `~/.gowe`, nor lie inside `~/.gowe`, nor overlap `/proc`, `/sys`, `/dev` or `/run`; a SQLite `--db` given as a `file:` URI counts as its (decoded) file. The server refuses to start with `--reference-dirs` when it cannot determine its home directory. The server computes no checksum of reference data, so an ExpressionTool output below a reference dir (like one over the server's checksum limits, see CWL-Specs §3.10.3) cannot be verified or re-delivered by the admin output verification ("no recorded checksum"). Never served by `/files/download` and never delivered as a Workspace output. Empty: none |
| `--redeliver-source-dirs` | `""` | Comma-separated directories the admin re-delivery endpoint may read staged originals from (typically the shared stage-out directory; symlinks resolved). Empty refuses local re-upload |
| `--log-level` | `info` | Log level: debug, info, warn, error |
| `--log-format` | `text` | Log format: text, json |
| `--debug` | `false` | Shorthand for `--log-level=debug` |

#### Metrics

| Flag | Default | Description |
|------|---------|-------------|
| `--metrics-addr` | `""` | Listen address for a second, unauthenticated HTTP server exposing only `/metrics` (Prometheus text format). Empty disables metrics entirely — no registry is even constructed |
| `--metrics-workflow-label` | `true` | Include the (unbounded, user-authored) workflow name as a Prometheus label; `false` maps every observation to `workflow="_all"` instead |
| `--metrics-label-cap` | `200` | Per-label distinct-value cap for the user-authored `workflow`/`step` labels; values beyond the cap collapse into `_other` |

The metrics listener is deliberately separate from the main API/UI server: no auth middleware, no request logging, no routes other than `/metrics`. Bind it to `localhost` or a private interface — see [PRODUCTION.md](../PRODUCTION.md) for scrape and bind guidance.

```bash
# Enable Prometheus metrics on localhost:9090/metrics
gowe-server --metrics-addr localhost:9090
```

#### Authentication

| Flag | Default | Description |
|------|---------|-------------|
| `--allow-anonymous` | `false` | Allow unauthenticated API requests |
| `--anonymous-executors` | `local,container,worker` | Executors allowed for anonymous users. Do not list `bvbrc`: the BV-BRC executor needs the submitter's token, so an anonymous submission (also a dry run or a retry) whose workflow uses it is refused with `403` whatever this flag says, and the server logs one WARN at start-up when the list contains it |
| `--admins` | `""` | Comma-separated list of admin usernames (also: `GOWE_ADMINS` env) |
| `--worker-keys` | `""` | Path to worker keys JSON file |

Environment variables:
- `GOWE_ADMINS` — Comma-separated list of admin usernames (e.g., `alice@bvbrc,bob@mgrast`)

#### File Upload Proxy

| Flag | Default | Description |
|------|---------|-------------|
| `--upload-backend` | `""` | Enable file upload proxy: `shock`, `s3`, `local` |
| `--upload-max-size` | `1073741824` (1 GB) | Maximum upload size in bytes, for the file proxy and for web UI workspace uploads (oversized bodies get 413) |
| `--upload-local-dir` | `""` | Local directory for file uploads (created if missing). Must be, symbolic links resolved, a directory owned by the server account, checked at start-up (the server refuses to start otherwise); the server restricts it to that account (0700) and gives each upload its own 0700 folder naming the uploader, so only the server account (and processes of the same uid, such as workers run as that user) can read uploads. Workers that read uploads (`file://` locations) from a shared file system must run under the server's Unix account (same uid); a worker under another account cannot read them |
| `--upload-download-dirs` | `""` | Comma-separated directories allowed for file download |

**S3 backend flags:**

| Flag | Default | Description |
|------|---------|-------------|
| `--upload-s3-endpoint` | `""` | S3 endpoint (empty = AWS) |
| `--upload-s3-region` | `us-east-1` | S3 region |
| `--upload-s3-bucket` | `""` | S3 bucket |
| `--upload-s3-prefix` | `uploads/` | S3 key prefix |
| `--upload-s3-access-key` | `""` | S3 access key (env: `AWS_ACCESS_KEY_ID`) |
| `--upload-s3-secret-key-file` | `""` | File holding the S3 secret key (regular file, mode 0600 or stricter); wins over `AWS_SECRET_ACCESS_KEY` |
| `--upload-s3-secret-key` | `""` | **Deprecated**, refused from the next release: the S3 secret key on the command line (start-up WARN). Use `--upload-s3-secret-key-file` (env: `AWS_SECRET_ACCESS_KEY`) |
| `--upload-s3-path-style` | `false` | Use path-style S3 addressing (for MinIO) |
| `--upload-s3-disable-ssl` | `false` | Disable SSL for S3 |

**Shock backend flags:**

| Flag | Default | Description |
|------|---------|-------------|
| `--upload-shock-host` | `""` | Shock server host (e.g., `localhost:7445`) |
| `--upload-shock-http` | `false` | Use HTTP instead of HTTPS |
| `--upload-shock-token-file` | `""` | File holding the Shock authentication token (regular file, mode 0600 or stricter; needed: an upload without a token is refused) |
| `--upload-shock-token` | `""` | **Deprecated**, refused from the next release: the Shock token on the command line (start-up WARN). Use `--upload-shock-token-file` |

Secrets on the command line are readable by every local process in
`/proc/<pid>/cmdline`. `--upload-shock-token` and `--upload-s3-secret-key`
still work in this release with a start-up WARN and will be refused in the
next one; giving a flag together with its `-file` form is a start-up error.
A file flag needs a regular file (a symbolic link to one is followed) that
group and others cannot access (mode 0600 or stricter, as the worker key
file), not empty; surrounding white space is trimmed. Both files are on the
list of server files a `--reference-dirs` entry must not contain.

The upload proxy enables workers to upload output files through the server. Workers POST files to `/api/v1/upload`, and the server forwards them to the configured backend.

**Example: local upload backend for docker-compose:**

```bash
gowe-server \
  --default-executor worker \
  --upload-backend local \
  --upload-local-dir /workdir/uploads \
  --upload-download-dirs /workdir/uploads,/workdir/outputs
```

#### Container Images

| Flag | Default | Description |
|------|---------|-------------|
| `--image-dir` | `""` | Base directory for resolving relative `.sif` image paths |

When `--image-dir` is set, the local and Apptainer executors resolve relative `.sif` paths in `DockerRequirement.dockerPull` against this directory. This is required for HPC deployments where pre-built SIF images are stored in a shared location.

```bash
# Resolve tool.sif → /scout/containers/tool.sif
gowe-server --image-dir /scout/containers/ --default-executor worker
```

## Examples

### Basic startup

```bash
# Start with defaults (port 8080, database in ~/.gowe/)
gowe-server
```

### Custom configuration

```bash
# Listen on a different port with debug logging
gowe-server --addr :9090 --debug

# Use a specific database file
gowe-server --db /var/lib/gowe/production.db

# JSON logging for production
gowe-server --log-format json --log-level info

# Force all tasks to use the worker executor (distributed mode)
gowe-server --default-executor worker --debug
```

### Multi-provider authentication

GoWe supports authentication via BV-BRC and MG-RAST tokens:

```bash
# Submit with BV-BRC token
curl -X POST http://localhost:8080/api/v1/submissions \
  -H "Authorization: $(cat ~/.bvbrc_token)" \
  -H "Content-Type: application/json" \
  -d '{"workflow_id": "wf_xxx", "inputs": {}}'

# Submit with MG-RAST token
curl -X POST http://localhost:8080/api/v1/submissions \
  -H "X-MG-RAST-Token: $(cat ~/.mgrast_token)" \
  -H "Content-Type: application/json" \
  -d '{"workflow_id": "wf_xxx", "inputs": {}}'

# Anonymous submission (requires --allow-anonymous)
curl -X POST http://localhost:8080/api/v1/submissions \
  -H "Content-Type: application/json" \
  -d '{"workflow_id": "wf_xxx", "inputs": {}}'
```

User tokens are stored with submissions and delegated per-task to executors, enabling jobs to run under the submitting user's identity.

### Anonymous access

Enable anonymous access for local/demo use:

```bash
# Allow unauthenticated requests (limited to local, docker, worker executors)
gowe-server --allow-anonymous

# Restrict anonymous to specific executors
gowe-server --allow-anonymous --anonymous-executors local,docker
```

Anonymous users cannot submit jobs to BV-BRC or MG-RAST executors (require credentials).

### Distributed execution mode

When `--default-executor=worker` is set, all tasks are dispatched to registered worker nodes instead of being executed locally:

```bash
# Start server in distributed mode
gowe-server --default-executor worker --addr 0.0.0.0:8080

# Workers connect and register (see docs/tools/worker.md)
# Tasks are distributed across available workers
```

This is useful for:
- Scaling execution across multiple machines
- Isolating task execution from the API server
- Running tasks on specialized hardware (GPU nodes, high-memory nodes, etc.)

### Running in Docker

```bash
# Build the image
docker build -t gowe .

# Run with persistent storage
docker run -p 8080:8080 -v ~/.gowe:/root/.gowe gowe
```

## Architecture

The server initializes several components on startup:

### Database

SQLite database with automatic migrations. Default location: `~/.gowe/gowe.db`

The directory is created automatically if it doesn't exist.

#### PostgreSQL

The server can keep its state in PostgreSQL 16 or newer instead (see
[ADR-0014](../adr/0014-postgresql-second-store-backend.md)). SQLite stays the default. The tables are the same,
and the server still uses a single database connection, so only one server process may use a database.

PostgreSQL is selected by a `postgres://` or `postgresql://` URL, either in `--db` or in `database.url` of the
`--config` file. A `--db` value given on the command line wins over `database.url`. Any other `--db` value is a
SQLite path.

The password goes in the `--config` file, never on the command line or in the environment (both can be read by
other processes of the same user through `/proc`):

```json
{
  "admins": ["alice"],
  "database": {
    "url": "postgres://gowe@127.0.0.1:5433/gowe",
    "password": "...",
    "schema": "gowe"
  }
}
```

```bash
chmod 600 /etc/gowe/server.json
gowe-server --config /etc/gowe/server.json
# or, with the URL on the command line (password still from the file):
gowe-server --db postgres://gowe@127.0.0.1:5433/gowe --config /etc/gowe/server.json
```

| Field | Description |
|-------|-------------|
| `url` | `postgres://` or `postgresql://` URL, without a password. Any other value is an error (SQLite is configured with `--db`) |
| `password` | The database password. With a non-empty password the file must be a regular file with mode `0600` or stricter |
| `schema` | Optional schema to work in (sets `search_path`). Empty: the role's default schema |

The `database` block is read strictly: when `--config` is given, the server does not start if the file cannot be
read, is not valid JSON, has a top-level key other than `admins` and `database`, or the `database` block has an
unknown field or a field of the wrong type. A config file without a `database` block is fine. (The `admins` list is
still read leniently.) A `worker_groups` key is refused with `worker_groups is no longer read from the config file;
manage it with "gowe admin worker-groups" (stored in the database)`. (`gowe-db-copy` reads only the `database`
block of the same file and ignores the other keys.)

The server refuses to start, with an error that names the fix, when:
- the config file holds `database.password` and is not a regular file, or has any permission bit for group or
  others (`chmod 600 <file>`);
- the URL contains a password (`postgres://user:pw@host/db`) or a `password=` parameter, whether it comes from
  `--db` or from `database.url`;
- the URL has a `passfile=`, `service=`, `servicefile=` or `sslpassword=` parameter;
- `--db` looks like a PostgreSQL URL but does not start with exactly `postgres://` or `postgresql://`;
- `--config` names something that is not a regular file, or a file larger than 1 MiB;
- PostgreSQL is selected and any libpq-style `PG*` environment variable the driver reads is set (`PGHOST`,
  `PGPORT`, `PGDATABASE`, `PGUSER`, `PGPASSWORD`, `PGPASSFILE`, `PGAPPNAME`, `PGCONNECT_TIMEOUT`, `PGSSLMODE`,
  `PGSSLKEY`, `PGSSLCERT`, `PGSSLSNI`, `PGSSLROOTCERT`, `PGSSLPASSWORD`, `PGSSLNEGOTIATION`,
  `PGTARGETSESSIONATTRS`, `PGSERVICE`, `PGSERVICEFILE`, `PGTZ`, `PGOPTIONS`): the driver would read them on its
  own, and they could supply a password or change where and how the server connects. Give the whole connection
  (host, port, database, user, `sslmode`, certificate paths) in the URL. The error names the variables, never
  their values.

`--db` with a SQLite path wins over `database.url`; the server then logs one WARN line that the URL is ignored.
The driver also uses client certificates in `~/.postgresql/` (`postgresql.crt`, `postgresql.key`, `root.crt`)
when they exist, as libpq does.

The config file protects the password from other users of the machine, not from programs running as the
server's own user: a tool the server or a same-user worker runs on the host (no container) can read the file.
Run a PostgreSQL-backed server under a user that runs no tools if that matters.

The server also ignores `~/.pgpass`: the connection password is exactly `database.password` (empty for none, for
example with peer or trust authentication over a Unix socket). A `database.password` while the server uses SQLite
is not an error; the server logs one WARN line that it is unused.

The URL and the password are never logged. At start the store logs host, port, database and schema, then
`database ready` with `backend=postgres`.

Create the database with UTF8 encoding and the C collation; the server checks both at start:

```sql
CREATE ROLE gowe LOGIN;
\password gowe
CREATE DATABASE gowe OWNER gowe TEMPLATE template0 ENCODING 'UTF8' LOCALE_PROVIDER libc LC_COLLATE 'C' LC_CTYPE 'C';
-- optional, with "schema": "gowe" in the config file:
\c gowe
CREATE SCHEMA gowe AUTHORIZATION gowe;
```

The tables are created on first start, as with SQLite.

To move an existing SQLite deployment to PostgreSQL with its history, copy the database once with
[`gowe-db-copy`](db-copy.md): it reads a copy of the SQLite file, writes everything into the empty PostgreSQL
database in one transaction, verifies every row before committing, and selects the target with the same rules and
the same `--config` file as the server. Start the server on PostgreSQL with the same token key file
(`--token-key-file`) as before, and keep the SQLite file as the way back; there is no tool for the reverse
direction.

### Executor Registry

The server registers multiple executor backends:

| Executor | Trigger | Description |
|----------|---------|-------------|
| `local` | Default | Runs commands as OS processes |
| `docker` | `DockerRequirement` hint | Runs in Docker containers |
| `worker` | `gowe:Execution.executor: worker` | Delegates to remote workers |
| `bvbrc` | `gowe:Execution.executor: bvbrc` | Submits to BV-BRC cloud |

### BV-BRC Integration

If a valid BV-BRC token is found, the server:
- Registers the `bvbrc` executor
- Enables `/api/v1/apps` endpoints for app discovery
- Enables `/api/v1/workspace` endpoints for file browsing

Token sources (checked in order):
1. `BVBRC_TOKEN` environment variable
2. `~/.gowe/credentials.json`
3. `~/.bvbrc_token`
4. `~/.patric_token`
5. `~/.p3_token`

### Worker Authentication

Workers authenticate by sending an `X-Worker-Key` header. The server validates it against two sources. Worker endpoints are open (dev convenience — production SHOULD configure keys) only while there are no static keys **and** no database key has ever been created (or an operator reopened the fleet, see below).

**1. Per-worker keys (recommended, hashed at rest).** Minted and revoked through the admin API (see [Admin](#admin) below), or for one group by its managers (see [Worker group managers](#worker-group-managers)). Only the SHA-256 hash of each key is stored, so the datastore never holds the raw secret, and one leaked worker's key can be revoked without disrupting the fleet.

**Once a database key has existed, worker authentication stays on.** Creating a key also sets the server setting `worker_auth.required` to `true` (table `server_settings`, same transaction), and the server enforces worker keys while it is set, whatever the number of keys: revoking the last key does not open the fleet. Any stored value other than `false` (case-insensitive, surrounding whitespace ignored) counts as set; only a missing row or `false` leaves worker authentication off. At start-up a database that holds keys but not the setting (keys created by an older version) gets it, so existing deployments keep requiring keys; the server refuses to start when it cannot check this. To go back to an open fleet, with no static keys configured, an operator deletes **all** rows of `worker_keys` and the setting's row:
`DELETE FROM worker_keys; DELETE FROM server_settings WHERE key = 'worker_auth.required';`. Deleting the setting alone is not enough: while key rows exist, the server sets it again at its next start-up. No restart is needed for the change to take effect: the setting is read on every worker request.

**2. Static keys (file/env, for bootstrap or dev).** A key set can also be configured statically and mapped to allowed groups:

```json
// ~/.gowe/worker-keys.json
{
  "keys": {
    "secret-key-1": {
      "id": "gpu-cluster",
      "groups": ["default", "gpu-workers"],
      "description": "Production GPU cluster"
    },
    "sha256:9f86d0818...": {
      "id": "cpu-workers",
      "groups": ["cpu-workers"],
      "description": "Stored as a hash instead of the raw secret",
      "disabled": false,
      "expires_at": "2026-12-31T00:00:00Z"
    }
  }
}
```

```bash
gowe-server --worker-keys ~/.gowe/worker-keys.json
# or: GOWE_WORKER_KEYS='{"secret-key-1":["default"]}' gowe-server
```

Each static entry may carry an `id` (logged for attribution — the raw key is never logged), and optional `disabled` / `expires_at` lifecycle fields. A map key prefixed with `sha256:` is treated as an already-hashed key, so the raw secret need not live in the config file. Tasks target specific groups via `RuntimeHints.WorkerGroup`.

### Worker Group Access

Worker keys decide which **workers** may join a group. Which **submitters** may send tasks to a group (with
`gowe:Execution.worker_group` on a tool or step, or the `worker_group` label: `gowe submit --group`, the UI form) is
decided by the worker group access policy. It is stored in the database (tables `worker_group_policies` and
`server_settings`, SQLite or PostgreSQL alike) and server admins read and change it while the server runs, with
`gowe admin worker-groups` (see [cli.md](cli.md#admin)) or the [admin API](#admin):

```bash
gowe admin worker-groups set model-router --user awilke@bvbrc --user svc-router@bvbrc --admins
gowe admin worker-groups default-deny true
gowe admin worker-groups list
gowe admin worker-groups delete model-router
```

- A group with a rule is restricted: a submitter may use it only when their username is in its `users` (exact,
  case-sensitive match), when they are one of its `managers` (see [Worker group managers](#worker-group-managers)),
  or when `admins` is `true` and they are a server admin. Empty `users` and `managers` with `admins: false` means
  nobody.
- A group without a rule is open, unless `default_deny` is `true`: then every group without a rule except the
  default group is open to server admins only.
- The default group (`""` or `"default"`, the same group) is open unless it has a rule itself, written for the
  group name `default`.
- Anonymous submitters (unauthenticated REST submissions, stored as user `anonymous`) are never in a `users` list
  and never admins; `anonymous` cannot be put in a `users` list.
- A service identity (`<name>@service.gowe`, a service token) follows these rules like any signed-in user; it is
  never a server admin or a manager, so `admins: true` does not admit it. To close a group to programs, give it a
  rule that does not list them.
- Nothing stored (no rules, no `default_deny`) means no restriction (the behaviour before this policy existed).

The API refuses (400) a group name that is not letters, digits, `.`, `_` or `-` starting with a letter or digit (the
rule tool blessings use; no surrounding whitespace, `default` for the default group) or is longer than 64 bytes, an
empty username, a username longer than 256 bytes, with leading or trailing whitespace or with a control character,
`anonymous`, and a `users` list of more than 1000 entries; duplicate usernames are dropped. A change is written to the
database and then loaded into the policy the server enforces, so it **takes effect at once** for new submissions,
for dispatch and for re-queued tasks; tasks already QUEUED or RUNNING are not checked again (to revoke access for
work already queued, cancel the user's submissions). The write and the reload run to completion even when the client
disconnects meanwhile. Each change logs one INFO line with the acting admin, the group and the number of users (never
the user names).

If the stored policy cannot be loaded after a write, the API answers `500` ("stored but ... could not be reloaded")
and logs an ERROR. The change **is stored, but not enforced**: the server keeps enforcing the previous policy, so the
stored and the enforced policy differ — and when the change restricted access (a rule deleted under `default_deny`,
a user removed, `default_deny` set to `true`), access you meant to revoke is still granted.
`gowe admin worker-groups list` (`GET /api/v1/admin/worker-groups`) reloads the stored policy before listing it, so
once the cause is fixed, running it re-syncs the enforced policy with the store; while the cause remains it fails
with `500` as well. The usual cause is a row the API would refuse, written by a direct SQL edit;
`gowe admin worker-groups delete` removes a rule whatever its name.

The server loads the policy from the database at start-up and refuses to start when a stored rule is invalid (fail
closed). It does not watch the tables: a direct SQL edit is only seen after a restart, the next change through the
API, or the next `gowe admin worker-groups list`. At start-up the server logs one INFO line: the restricted group names (never the user lists) and
`default_deny`, or `no worker group policy: every user may use every worker group`. The `worker_groups` block of
the `--config` file, read by earlier development builds, is no longer read: the server refuses to start while the
file has one (move the rules over with the commands above).

The policy is only as strong as the username it is given: with `--insecure-skip-token-verify` or
`--allow-unverified-mgrast` set, a caller can claim a listed username, or a manager's. When the policy loaded at
start-up has restrictions, the server logs a WARN naming the flag and saying that group managers are identified by
username too (restrictions added later through the API do not repeat it).

#### Worker group managers

A rule may name **managers** (`managers`, appointed by server admins: `gowe admin worker-groups set <group>
--manager <user>`, or `"managers"` in the PUT body). For their group only, a manager:

- may use the group (submit to it) without being in its `users`;
- adds and removes `users` (`gowe worker-groups add-user` / `remove-user`);
- lists, issues and revokes worker keys valid for **exactly** that group (groups `[<group>]`): starting a worker with
  such a key (`gowe-worker --group <group> --worker-key-file FILE`) is how a manager adds resources to the group.
  A manager cannot revoke a key with any other groups, and cannot issue keys before a server admin has created the
  first worker key (worker authentication must already be on; `409` otherwise).
- lists the group's workers (those whose group is `<group>`, whatever key they registered with), with their
  [peer address](#worker-peer-address), and removes offline ones (`gowe worker-groups workers` / `remove-worker`; see
  [Offline workers and removing them](#offline-workers-and-removing-them)).

Managers, the `admins` switch, `default_deny` and deleting a rule stay admin-only (the `/api/v1/admin/...` routes);
managers cannot appoint managers. The default group cannot have managers (`400`): its workers receive every
untargeted task of every user. Server admins may use the manager routes on every group. The routes are under
`/api/v1/worker-groups` (see [Worker groups (managers)](#worker-groups-managers)); every write takes effect at once and
logs one INFO line with the actor, the group and the action (never the user names or key material); issuing a key
logs two: `worker key issued` (key id, label, groups, `created_by`, as on the admin route) and the line with the
action. A manager
removed by an admin loses access at once: each write reloads the stored policy and checks the right again before it
writes.

What a manager can do, and what removing one does not undo:

- Whoever can issue a key for a group can run a worker that receives **every task sent to that group**, including
  the submitter's input data and the token the worker uses for staging. Appoint managers you would trust to run
  such workers.
- Revoking a key stops new registrations and checkouts with it; it does not stop a task already running on a worker
  nor recall the token that task received.
- Removing a manager (or deleting the rule) does not revoke the keys they created: they may hold the raw keys. The
  admin's PUT or DELETE answer lists them in `group_key_ids` (the keys whose groups are exactly `[<group>]`); revoke
  them with `DELETE /api/v1/admin/worker-keys/{id}` if needed. When an admin later changes the groups of a key a
  non-admin created, the server logs a WARN (it does not refuse).
- Static keys (`--worker-keys`, `GOWE_WORKER_KEYS`) are outside manager control.

#### Web UI pages

The web UI has two pages for the policy. They run the same server code as the REST routes (the same checks,
limits, `409`s, log lines and lock-reload-recheck). Whether the signed-in user is a server admin is decided on every
request to every signed-in page of the UI (these pages, every `/admin` page, the submission, task and workflow
pages), by the rule the REST API applies: a configured admin
(`--admins`, `GOWE_ADMINS`, config file) or a user whose stored role is `admin`
(`PUT /api/v1/admin/users/{username}/role`); the role recorded in the session at login is not used. An admin who is
demoted (stored role `user` and not configured) gets `403` on the next request and is no longer an admin for the
group operations; a user who is promoted gains access without logging in again. As on the REST API, removing a user
from the configured admins alone does not demote them while their stored role is `admin`. Like the REST API, the UI
applies `--auth-denylist` (username and the token's id): a denylisted user or token cannot log in, and an existing
session of one is deleted on its next request (the browser is sent to the login page). The pages:

- **`/admin/worker-groups`** (server admins only; *Worker groups* tab of the admin pages): every rule with its
  users (expandable), managers, *admins allowed*, the number of worker keys valid for exactly the group, the
  group's workers online / total, and who changed it last and when; `default_deny` with a switch; a form to create
  or replace a rule (group, users and managers one per line, *admins allowed*; *Edit* pre-fills it with the stored
  rule, and saving replaces both lists as submitted: users a manager added or removed since the page was loaded are
  overwritten, and an empty managers box removes the managers); a *Delete* button per rule
  (with a confirmation). After managers or a rule were removed, the page lists the ids of the group's keys that
  stay valid (`group_key_ids`). Each group name links to the group page.
- **`/worker-groups`** and **`/worker-groups/{group}`** (the managers of the group, and server admins): the list
  shows the groups the user manages (server admins: every rule); a user who manages none gets `403`. The navigation
  link *Worker groups* is shown only to server admins and to users who manage at least one group (and not at all
  when the server runs without the group operations). The page of a
  group has three sections: *Users* (add, remove; managers and *admins allowed* shown read-only), *Worker keys*
  (label, prefix, created by / at, expiry, last use; issue with label, description and optional expiry date — the key
  expires at 00:00 UTC at the start of that day —, revoke with a confirmation; a new key's raw value is shown once, in
  the answer to the issue form, which is sent with `Cache-Control: no-store`, and never again; reloading that answer
  submits the form again and issues another key, as on the admin *Keys* page; if the page cannot be read after the
  key was issued, the key is still shown, on a minimal page with the error), and *Workers* (id, name, state,
  hostname, peer address, last seen, version; *Remove* is enabled only for workers the server would remove, and the
  server's message is shown when it refuses one). A manager of one group gets `403` on any other group's page and on `/admin/worker-groups`.

Like the other admin forms, the pages' changes are plain form POSTs that need the UI session cookie (`HttpOnly`,
`SameSite=Strict`); without it the request is redirected to the login page and nothing changes. When a stored rule is
invalid (written by a direct SQL edit), `/admin/worker-groups` is an error page (`500`) that names the rule and ends
with `Remove the invalid rule with "gowe admin worker-groups delete <group>".`; the page itself cannot remove it.

**Request-forgery protection.** Every state-changing request to the web UI's signed-in pages (any method other than
`GET`, `HEAD` and `OPTIONS`: the worker group forms, the admin forms, the htmx buttons, workspace uploads) is
refused with `403` when a browser sent it from another site: when its `Sec-Fetch-Site` header is present and is not
`same-origin` or `none`, or else when its `Origin` header names a host (host:port) other than the request's `Host`
(with `--behind-proxy`, the first `X-Forwarded-Host` value is accepted too). Each refusal logs a WARN with the path
and those headers. A request with neither header (a non-browser client) is let through. (The session cookie is
`SameSite=Strict`, so a browser does not send it with a cross-site request, but it does with a same-site one, e.g.
from another subdomain of the same site; this check refuses those.) Behind a reverse proxy, the proxy
must pass the browser's host on as `Host`, or as `X-Forwarded-Host` with `--behind-proxy`; otherwise same-origin
forms are refused too. The limit: the check tells sites apart by origin only, so another application served from the
**same origin** (same scheme, host and port, e.g. under another path of the same proxy) is not covered; serve GoWe
from an origin of its own. The login form (`POST /login`) is checked the same way.

**Content-Security-Policy.** Every web UI response carries a `Content-Security-Policy` header
(`contentSecurityPolicy` in `internal/ui/middleware.go`): scripts only from the server itself and the exact
third-party URLs the page layout loads (htmx, the Tailwind CDN, Vue), no inline scripts and no inline event handler
attributes (page behaviour lives in `ui/assets/js/app.js`, wired to `data-*` attributes of the templates), connections,
form targets and `<base>` limited to the server's own origin, no plugins. `'unsafe-eval'` stays allowed for Vue's
template compiler (the workflow graph) and inline styles for Tailwind, htmx and the templates' `style` attributes. A
reverse proxy that adds its own `Content-Security-Policy` must not loosen or replace this one. The third-party scripts
are still loaded from their CDNs (Vue as `vue@3`, a floating version) without subresource integrity.

**What each signed-in user sees.** The dashboard lists and counts only the user's own submissions (server admins:
everyone's), like the submissions list. The `/workers` page shows server admins every field; everyone else sees the
fields of `GET /api/v1/fleet` (name, state, group, runtime, version, GPU enabled, last seen, current task id), without
hostname, GPU device, registration time or the current task's submission, and its search matches only those fields.
The submissions CSV export (`/submissions/export`) is written with a CSV encoder, and a text cell starting with `=`,
`+`, `-`, `@`, a tab or a carriage return gets a leading `'` so that a spreadsheet does not read it as a formula.

The policy is applied when a task is created or re-queued:

- **At submission** (REST and UI): when the `worker_group` label or a step hint of the registered workflow names a
  group the submitter may not use, `POST /api/v1/submissions` answers `403` with code `FORBIDDEN` and the message
  `user "X" may not use worker group "Y"`, and nothing is stored; the UI shows the same message on the form.
- **At dispatch** (authoritative for new tasks): before a worker task is created, the scheduler checks the group the
  step will be routed to, for every step including scatter steps, those of nested sub-workflows and tool-level hints
  in `run:` documents. A denied step FAILS with `submitter "X" may not use worker group "Y"` (no task is created,
  nothing is retried) and the submission ends FAILED with that reason. `PUT /api/v1/submissions/{id}/retry`
  re-dispatches failed steps through this check.
- **At retry**: before the scheduler puts a FAILED worker task back in the queue, it checks the group stored on the
  task against the submitter. A denied task stays FAILED with that reason and its retries are used up, so it is
  not retried again.
- **At UI resume / recompute**: *Resume*, *Recompute Failed* and a single task's *Recompute* refuse to re-queue a
  worker task whose group the submitter may not use (`403` with the same message). When several tasks are
  re-queued at once, the denied ones are skipped, the others proceed. The check uses the submission's submitter,
  not the person clicking, so an admin cannot re-queue a denied user's task either. The reason is in the response
  body and the server log; the page itself does not display it.

Independently of any policy, *Recompute Failed* and a single task's *Recompute* are now limited to the submission's
owner and server admins, like *Resume* (before, any logged-in user could re-queue another user's failed tasks).

Only tasks that run on the `worker` executor are checked; tasks run by the server's own executors are not routed
by group.

The policy is not applied to tasks that are already QUEUED or RUNNING when the server restarts with a stricter
policy (a running task that is handed back to the queue because its worker was lost is not re-checked either): to
revoke access for work already admitted, cancel the user's submissions.

### Scheduler

A tick-based scheduler loop that:
- Polls for pending tasks
- Resolves dependencies
- Checks token expiry before dispatch
- Dispatches tasks to appropriate executors (with user credentials)
- Handles state transitions and retries

#### Worker queue order

Workers pull their tasks (`CheckoutTask`). Among the queued tasks a batch worker may take, it
gets them in this order (#419):

1. priority of the task's **top-level** submission (`priority`, -100..100, default 0), higher first;
2. the task's own priority (`PUT /api/v1/admin/tasks/{tid}/priority`), higher first;
3. creation time of the top-level submission, older first;
4. creation time of the task, older first.

A sub-workflow child submission takes the place and priority of its top-level ancestor, so an
older submission's later stages are not queued behind the fan-outs of newer submissions. The
eligibility rules (runtime, worker group, datasets, capacity, GPUs) are unchanged and apply
first. Among the first eligible tasks in that order a GPU worker prefers GPU tasks; among tasks
of the same rank (same priorities and same top-level submission) the best `cache` dataset match
wins; otherwise the first is taken. The hold rule uses the same order. Service-mode workers keep
the order by task priority, then task age. The keys are copied onto each task when it is created
(`tasks.submission_priority`, `tasks.root_created_at`) and filled in for existing rows at start-up.
Only server admins change a submission's priority (`PUT /api/v1/admin/submissions/{id}/priority`,
`gowe admin set-priority`, the control on the UI submission page); see [Admin](#admin).

#### Queue pause

A server admin can stop the hand-out of worker tasks, for example to upgrade workers without losing work (#458):
`gowe admin queue pause`, `PUT /api/v1/admin/queue`, or the *Queue* panel of the admin page `/admin/fleet`. Workers need
no upgrade for it.

| Scope | Effect | Stored in | Ends |
|-------|--------|-----------|------|
| server | no worker gets a task | setting `queue.paused` | on resume |
| group | no worker of the group gets a task | setting `queue.paused.group:<group>` | on resume |
| worker | this worker gets no task | `workers.paused` | on resume, or when its record is removed (a batch worker that stops) |
| submissions | no submission is created or restarted | setting `queue.submissions_stopped` | on resume |

- The pauses are independent: a worker gets tasks only when neither the server, nor its group, nor itself is paused.
  They survive a server restart.
- **Running work goes on.** A pause touches no running task or service. Heartbeats, results and cancels work as usual.
  For services it stops new starts only.
- **Not paused:** tasks of the local, server-side container and BV-BRC executors, ExpressionTools and other work the
  scheduler does itself.
- While the server or a step's group is paused, the scheduler does not fail the step or its queued tasks for missing
  workers, so all workers may be stopped. The pause of a single worker gives no such protection.
- A step with a container image runs on the worker executor only while a batch worker is online. When none is, such a
  step waits during the pause (it stays `READY`, no task is created) instead of running on the default executor. This
  also holds on a server that has no workers at all.
- **Start the workers before the resume.** With no batch worker online, a waiting step with a container image runs on
  the default executor right after the resume, or fails for good when its submitter may not use that executor. Steps
  and tasks that are for the worker executor anyway get the usual times from zero (`--preflight-deferral`,
  `--stuck-task-threshold`) before they are failed for missing workers.
- A resume of the server or of a group is therefore refused (`409`) while no batch worker is online on the whole server
  (service-mode workers and workers with exclusive labels do not count), and a resume of a group also while no worker
  of the group is online (any kind counts). Paused workers count as online. `"force": true`, `gowe admin queue resume
  --force` or the box *resume without workers* resumes anyway, for example on a server without workers. Resuming
  something that is not paused changes nothing and is never refused.
- When the settings cannot be read, nothing is handed out and the scheduler acts as if the queue were paused.
- A queued task or service held by a pause says so in its wait reason.
- **Submissions stopped:** creating a submission (REST and web UI) and restarting an ended one (retry; resume and
  recompute in the web UI) answer `503` `UNAVAILABLE`, for admins too. Dry runs, workflow registration, uploads, cancel
  and delete work. Running submissions go on, with their child submissions, retries and recomputes. A request that is
  handled at the moment of the change may still get its submission in.
- The web UI shows a banner to signed-in users while the server, a group or submissions are paused. An authenticated
  `GET /api/v1/health` has the same in `queue`.
- An older server ignores all pauses (see [Upgrading](../upgrading.md)).

## API Reference

All endpoints are prefixed with `/api/v1`. All responses use a standard JSON envelope:

```json
{
  "status": "ok",
  "request_id": "req_abc123",
  "timestamp": "2026-03-28T12:34:56Z",
  "data": { ... },
  "pagination": { ... }
}
```

Error responses:

```json
{
  "status": "error",
  "request_id": "req_abc123",
  "timestamp": "2026-03-28T12:34:56Z",
  "error": {
    "code": "NOT_FOUND",
    "message": "Workflow not found"
  }
}
```

### Authentication

Protected endpoints require one of:
- `Authorization` header (BV-BRC token): `un=username|tokenid=...|expiry=...`
- `Authorization: Bearer gowe_svc_...` (a GoWe [service token](#post-apiv1adminservice-tokens), identity
  `<name>@service.gowe`)
- `X-MG-RAST-Token` header (MG-RAST token)
- Anonymous access (if `--allow-anonymous` is set)

Worker endpoints use `X-Worker-Key` header (once worker authentication is on: static keys, or a database key has ever been created; see [Worker Authentication](#worker-authentication)).

### Error Codes

| Code | HTTP Status | Meaning |
|------|------------|---------|
| `ErrValidation` | 400 | Invalid request body or query parameters |
| `ErrUnauthorized` | 401 | No auth token or invalid token |
| `ErrForbidden` | 403 | Authenticated but insufficient permissions |
| `ErrNotFound` | 404 | Resource not found |
| `ErrConflict` | 409 | Invalid state transition or resource conflict |
| `ErrInternal` | 500 | Server error. The detail is answered to server admins only; any other caller gets `internal error; ask a server admin (request <id>)`, and the server logs the detail with that request id |

---

### Health & Discovery

#### `GET /api/v1/health`

Server health and version. No auth required: without credentials (and as the
anonymous user of `--allow-anonymous`) the answer holds only `status` and
`version`. An authenticated caller also gets the Go version, uptime, scheduler
state, executors, the worker summary (with group names), `token_blessing` and
`queue` (`paused`, `paused_groups`, `submissions_stopped`; see [Queue pause](#queue-pause)).
A request with credentials is authenticated as on every other API route, so
invalid credentials answer 401.

```bash
curl http://localhost:8080/api/v1/health                          # status, version
curl -H "Authorization: $TOKEN" http://localhost:8080/api/v1/health  # full answer
```

```json
{
  "status": "healthy",
  "version": "0.1.0",
  "go_version": "go1.24",
  "uptime": "2h15m30s",
  "executors": {
    "local": "available",
    "worker": "available",
    "bvbrc": "unavailable"
  }
}
```

#### `GET /api/v1/`

API endpoint discovery. No auth required.

---

### Workflows

#### `POST /api/v1/workflows`

Create a workflow from CWL. If CWL content matches an existing workflow, returns the existing one (deduplication by content hash).
A service identity (`<name>@service.gowe`) gets `409` when a workflow of that name was created by somebody else
(checked before the deduplication); its own names and new names are unaffected.

```bash
curl -X POST http://localhost:8080/api/v1/workflows \
  -H "Authorization: $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "my-workflow",
    "description": "optional description",
    "cwl": "cwlVersion: v1.2\nclass: CommandLineTool\n..."
  }'
```

Response (201):

```json
{
  "id": "wf_abc123",
  "name": "my-workflow",
  "class": "Workflow",
  "cwl_version": "v1.2",
  "step_count": 3,
  "content_hash": "sha256...",
  "created_at": "2026-03-28T12:00:00Z"
}
```

#### `GET /api/v1/workflows`

List workflows (paginated).

| Parameter | Default | Description |
|-----------|---------|-------------|
| `limit` | 20 | Max results (max: 100) |
| `offset` | 0 | Skip N results |

```bash
curl http://localhost:8080/api/v1/workflows?limit=10
```

#### `GET /api/v1/workflows/{id}`

Get workflow details (accepts ID or name). Returns full CWL, steps, inputs, outputs.

```bash
curl http://localhost:8080/api/v1/workflows/wf_abc123
```

#### `PUT /api/v1/workflows/{id}`

Update workflow metadata or CWL content.

```bash
curl -X PUT http://localhost:8080/api/v1/workflows/wf_abc123 \
  -H "Content-Type: application/json" \
  -d '{"name": "new-name", "cwl": "cwlVersion: v1.2\n..."}'
```

If `cwl` is provided, the workflow is re-parsed and re-validated. A service identity gets `403` for every id,
existing or not (programs register with `POST`).

#### `DELETE /api/v1/workflows/{id}`

Delete a workflow.

```bash
curl -X DELETE http://localhost:8080/api/v1/workflows/wf_abc123
```

#### `POST /api/v1/workflows/{id}/validate`

Validate a workflow without creating a submission.

```bash
curl -X POST http://localhost:8080/api/v1/workflows/wf_abc123/validate
```

```json
{
  "valid": true,
  "errors": [],
  "warnings": []
}
```

---

### Submissions

#### `POST /api/v1/submissions`

Submit a workflow for execution. Auth required (user token stored for per-task credential delegation).

```bash
curl -X POST http://localhost:8080/api/v1/submissions \
  -H "Authorization: $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "workflow_id": "wf_abc123",
    "inputs": {
      "sequences": {"class": "File", "path": "test.fasta"},
      "num_recycles": 3
    },
    "labels": {"experiment": "pilot-1"}
  }'
```

Response (201):

```json
{
  "id": "sub_xyz789",
  "workflow_id": "wf_abc123",
  "workflow_name": "my-workflow",
  "state": "pending",
  "inputs": { ... },
  "outputs": {},
  "labels": { ... },
  "submitted_by": "user@example.com",
  "created_at": "2026-03-28T12:00:00Z",
  "tasks": [ ... ]
}
```

Other request fields (`output_destination`, `secrets`, `secrets_retention`) are listed in
[API_GUIDE.md](../API_GUIDE.md). **`storage_token`** (service identities only): the
service's own Shock secret (8-4096 bytes, printable ASCII, no white space, not starting
with `enc:`), bound to the one Shock host given as **`storage_host`** (required with it,
refused without it; normalised like `--shock-host`), stored encrypted with the submission
(`submissions.storage_token`, same `--token-key-file` / `--allow-plaintext-tokens` rule as
the user token, but read only in the current AAD-bound format; `submissions.storage_host`
in plain text) and given only to the worker tasks that stage through Shock on that host. A
caller that is not a service identity gets `403`, a bad form, a missing `storage_host`, a
`shock://` `output_destination` on another host or a service workflow (`gowe:Service`)
`400`; the answer carries `"storage_credential": true` when it was stored; it is never
returned or logged and is purged with the submission's secrets. Under a `keep` secrets
retention it is still cleared, alone, once the default retention's TTL (`ttl:<d>`, else
720h) has passed since the submission ended. See
[authentication.md](../security/authentication.md#storage-credential-service-identities).

**Dry run** — validate inputs without executing:

```bash
curl -X POST 'http://localhost:8080/api/v1/submissions?dry_run=true' \
  -H "Content-Type: application/json" \
  -d '{"workflow_id": "wf_abc123", "inputs": { ... }}'
```

```json
{
  "dry_run": true,
  "valid": true,
  "workflow": {"id": "wf_abc123", "name": "my-workflow", "step_count": 3},
  "dag_acyclic": true,
  "execution_order": ["step1", "step2", "step3"],
  "executor_availability": {
    "local": "available",
    "worker": "available"
  }
}
```

**File literals** — files with `contents` but no `path` are auto-materialized:

```json
{
  "inputs": {
    "config": {"class": "File", "basename": "params.yaml", "contents": "key: value\n"}
  }
}
```

#### `GET /api/v1/submissions`

List submissions (paginated).

| Parameter | Default | Description |
|-----------|---------|-------------|
| `limit` | 20 | Max results (max: 100) |
| `offset` | 0 | Skip N results |
| `state` | | Filter: pending, running, completed, failed, cancelled |
| `workflow_id` | | Filter by workflow (ID or name) |

```bash
curl 'http://localhost:8080/api/v1/submissions?state=running&limit=5'
```

#### `GET /api/v1/submissions/{id}`

Get submission details including all tasks and step instances.

```bash
curl http://localhost:8080/api/v1/submissions/sub_xyz789
```

#### `PUT /api/v1/submissions/{id}/cancel`

Cancel a running submission. Marks all non-terminal tasks as SKIPPED.

```bash
curl -X PUT http://localhost:8080/api/v1/submissions/sub_xyz789/cancel
```

```json
{
  "id": "sub_xyz789",
  "state": "cancelled",
  "steps_cancelled": 2,
  "tasks_cancelled": 5,
  "services_stopping": 0,
  "tasks_already_completed": 3
}
```

`services_stopping` counts running services (`gowe:Service`) kept RUNNING with a stop request until their
worker confirms; they are not in `tasks_already_completed`.

---

### Tasks

#### `GET /api/v1/submissions/{sid}/tasks`

List tasks in a submission.

```bash
curl http://localhost:8080/api/v1/submissions/sub_xyz789/tasks
```

#### `GET /api/v1/submissions/{sid}/tasks/{tid}`

Get task details (state, executor type, runtime hints, inputs, outputs).

```bash
curl http://localhost:8080/api/v1/submissions/sub_xyz789/tasks/task_123
```

#### `GET /api/v1/submissions/{sid}/tasks/{tid}/logs`

Get task stdout, stderr, and exit code.

```bash
curl http://localhost:8080/api/v1/submissions/sub_xyz789/tasks/task_123/logs
```

```json
{
  "task_id": "task_123",
  "step_id": "step_1",
  "stdout": "Processing...\nDone.",
  "stderr": "",
  "exit_code": 0
}
```

#### `GET /api/v1/submissions/{sid}/tasks/{tid}/attempts`

The earlier attempts of a task, oldest first (see
[Task attempt history](#task-attempt-history)). Same access rule as the task
itself; 404 when the task does not belong to the submission.

```bash
curl http://localhost:8080/api/v1/submissions/sub_xyz789/tasks/task_123/attempts
```

```json
{
  "attempts": [
    {
      "task_id": "task_123",
      "attempt": 1,
      "submission_id": "sub_xyz789",
      "reason": "retry",
      "state": "SCHEDULED",
      "exit_code": 137,
      "stdout": "",
      "stderr": "Killed\n",
      "executor_type": "worker",
      "external_id": "wrk_abc",
      "worker_name": "gpu-node-1",
      "retry_count": 0,
      "started_at": "2026-11-20T10:00:05Z",
      "completed_at": "2026-11-20T10:42:17Z",
      "archived_at": "2026-11-20T10:42:20Z"
    }
  ]
}
```

#### Task attempt history

Before a task record is retried, reset or requeued, the server copies what it
holds about the attempt that ended into the `task_attempts` table, in the same
transaction as the reset: the task's state at that moment (`SCHEDULED` for a
scheduler retry, which archives right after claiming the task; `FAILED` for a
user reset; `RUNNING` for a requeue), exit code, stdout and stderr (the same
text the task record held, not more), executor, worker id and the worker's
name at that moment, retry count, start and end times. Attempts are numbered
1, 2, 3 ... per task in the order they ended. `reason` says why the attempt
ended:

| Reason | When |
|--------|------|
| `retry` | the attempt failed and the scheduler retried the task |
| `reset` | the attempt failed and a user re-queued it: UI resume or recompute of the task, or a submission retry (`PUT /api/v1/submissions/{id}/retry`, see below) |
| `worker_offline` | the worker stopped sending heartbeats and the server requeued its running tasks |
| `worker_removed` | the worker was deleted or deregistered while running the task |
| `requeued` | another requeue of a running worker task (a worker that no longer reports the task, `RequeueWorkerTasks`) |

Scheduler retries, UI resume or recompute of a task and worker requeues run
the task again under the same task id, so its history is on that task. A
submission retry (`PUT /api/v1/submissions/{id}/retry`) is different: it
resets the failed task records, and the scheduler then dispatches the steps
again as new tasks with new ids. The failed attempt (`reset`) stays on the old
task record; look it up there, not on the new task.

The history keeps the newest 20 attempts per task: archiving a newer one
deletes the older ones (numbering goes on: 21, 22, ...). A task that is reset
before it ever started and has no output leaves no record. The history is
read through the route above, `gowe logs <submission> --attempts`, and the
"Earlier attempts" section of the task logs page in the web UI. It is deleted
together with the submission.

---

### Workers

Worker endpoints use `X-Worker-Key` auth (if configured).

#### `POST /api/v1/workers`

Register a worker.

```bash
curl -X POST http://localhost:8080/api/v1/workers \
  -H "X-Worker-Key: secret-key-1" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "gpu-worker-01",
    "hostname": "compute-01.example.com",
    "group": "esmfold",
    "runtime": "apptainer",
    "version": "abc1234",
    "gpu_enabled": true,
    "gpu_device": "cuda:0",
    "datasets": {
      "boltz": "/local_databases/boltz",
      "alphafold": "/local_databases/alphafold"
    },
    "host_id": "3f2a9c1d8e7b6a50",
    "host_cpus": 192,
    "host_mem_mb": 1547000,
    "slots": 1,
    "cgroup_cpu": true,
    "cgroup_memory": true,
    "gpus": [
      {"index": 0, "uuid": "GPU-1a2b3c4d-0000-1111-2222-333344445555", "name": "NVIDIA H200 NVL", "mem_total_mb": 143771}
    ]
  }'
```

`host_id`, `host_cpus`, `host_mem_mb`, `slots`, `cgroup_cpu`, `cgroup_memory` and `gpus` (#323) are optional and
informational; a worker that omits them registers as before and they are absent from the record. `host_id` must be 1-64
characters of `[A-Za-z0-9._-]` (400 otherwise); numbers `<= 0` count as not reported; `gpus` is capped at 64 entries
(extra and invalid entries — negative index or empty uuid — are dropped) with strings truncated to 128 bytes.

`default_task_cores` and `default_task_ram_mb` are optional too: the charge applied at checkout to a task that requests
no cores / no RAM (see [Capacity accounting at checkout](#capacity-accounting-at-checkout)). Numbers `<= 0` count as not
reported; a value above `max_cpus` / `max_mem_mb` (when those are set) is rejected with 400.

Response (201):

```json
{
  "id": "wrk_abc123",
  "name": "gpu-worker-01",
  "hostname": "compute-01.example.com",
  "group": "esmfold",
  "state": "online",
  "runtime": "apptainer",
  "version": "abc1234",
  "gpu_enabled": true,
  "gpu_device": "cuda:0",
  "datasets": { ... },
  "host_id": "3f2a9c1d8e7b6a50",
  "host_cpus": 192,
  "host_mem_mb": 1547000,
  "slots": 1,
  "cgroup_cpu": true,
  "cgroup_memory": true,
  "gpus": [ ... ],
  "last_seen": "2026-03-28T12:34:56Z",
  "registered_at": "2026-03-28T12:34:56Z"
}
```

The server records the worker's [peer address](#worker-peer-address) at registration; it is not part of this answer.

A service-mode registration with `"resumable": true` is issued an incarnation: the answer carries `"incarnation"`, the
row stores it, and from then on every `/api/v1/workers/{id}/...` request for that row must send it in the
`X-Worker-Incarnation` header, else 409 (`this worker row was taken up by a newer registration`); a row registered
without `resumable` (every released worker) needs no header.

A service-mode worker restarted while its services kept running may send `"worker_id": "wrk_..."` (its previous id),
with `"resumable": true`, to take its row up again. The row is resumed only when the registration has
`service_mode: true` and `resumable: true` with a key that names the group, `worker_id` has the form of a worker id,
the stored row exists, is in service mode and has the same `name`, `group` and non-empty `host_id`, and the row is
bound to the calling key, to no key, or to a key that can no longer authenticate (deleted, disabled, expired, or no longer naming the group): another
key of the group never takes over a row whose key still works. While the row holds a RUNNING service charged GPUs, the
registration's GPU inventory must also contain every GPU UUID of the stored one (it may hold more). The row is then
updated in place with the registration's values and a new incarnation (the previous one gets 409 from then on); its
RUNNING services stay RUNNING with their charges and their `service_lost_at` is cleared (`service_missing_at` stays
until a heartbeat lists the service). The answer is the usual one plus `"resumed": true`. Otherwise the worker is
registered as a new row exactly as without the field (the old row is left alone, the server logs one WARN with the
reason, and the answer carries the new id and no `resumed`).

#### `GET /api/v1/workers`

List all registered workers with state, group, runtime, GPU, and dataset info, plus the latest heartbeat usage
(`usage`, `usage_at`; see below). The callers of this route are workers, so `peer_addr` is never included.

```bash
curl http://localhost:8080/api/v1/workers
```

#### `PUT /api/v1/workers/{id}/heartbeat`

Worker keep-alive. Updates `last_seen` and the worker's [peer address](#worker-peer-address). Workers are marked
offline after 30s without heartbeat and stay listed until removed (see
[Offline workers and removing them](#offline-workers-and-removing-them)); a heartbeat from an offline worker brings it
back online.

```bash
curl -X PUT http://localhost:8080/api/v1/workers/wrk_abc123/heartbeat \
  -H "X-Worker-Key: secret-key-1"
```

The optional JSON body lists the tasks the worker is running and, from #323 on, its latest usage sample (taken every
15 s; `gpu_usage` only for a `--gpu` worker with a registered GPU inventory):

```json
{
  "running_tasks": ["task_456"],
  "host": {
    "load1": 12.5, "load5": 10.1,
    "mem_total_mb": 1547000, "mem_available_mb": 900000,
    "psi_cpu_some_avg10": 1.23, "psi_mem_some_avg10": 0.0,
    "sampled_at": "2026-11-24T10:00:00Z"
  },
  "gpu_usage": [
    {"uuid": "GPU-1a2b3c4d-0000-1111-2222-333344445555", "mem_used_mb": 40960, "util_pct": 87}
  ]
}
```

Every field is optional. The body is capped at 64 KiB; an oversized or malformed body is answered with 400 (`last_seen`
is still updated). Usage is telemetry and never fails a heartbeat: non-finite or negative numbers are dropped,
`util_pct` is clamped to 100, and `gpu_usage` entries for GPUs not in the worker's registered inventory are dropped.
The sanitised sample is stored and shown on the worker record as `usage` (`{"host": {...}, "gpus": [...]}`) with
`usage_at`, the server's receive time; a heartbeat without usage keeps the previous sample.

A service-mode worker may also send `services`, one status per service it runs (ignored from any other worker):

```json
"services": [
  {"task_id": "task_789", "state": "ready", "host": "gpu01.example.org", "port": 8000, "scheme": "http",
   "gpus": [{"index": 0, "uuid": "GPU-1a2b3c4d-0000-1111-2222-333344445555"}],
   "image_sha256": "<64 lower-case hex>", "pid": 4242, "ready_at": "2026-11-24T09:58:00Z", "detail": ""}
]
```

A list of more than 64 entries, or a `services` value that is not a list, is ignored as a whole with a WARN; the rest
of the heartbeat (reconcile, `cancel_tasks`, usage) is processed as usual and answered 200. An invalid entry (including
a `task_id` longer than 128 bytes or holding a byte outside printable ASCII without spaces) is skipped with a WARN. The
status is stored for a RUNNING service task of that worker only and shown on the task as `service_status` (see
[`gowe:Service` Status](../cwl-hints.md#server-behaviour)). `ready_at` is taken only from an entry in state `ready`
and only once (a reported value earlier than the task's start is replaced by the server's time). A stored status can be
stale: it is what the worker last reported, at `updated_at` (the server's receive time); check it before trusting the
status. `host` and `port` are whatever the worker reports, any host it names: the server checks their form only. The
heartbeat answer does not change.

A service-mode worker may also send a top-level boolean `gpu_share`: whether it actually shares GPUs between services
(a `--gpu-share` worker whose registration the server accepted). Only `false` is acted on: when the worker's record has
`gpu_share` set, the server clears it (one WARN naming the worker), so its GPU services are placed by count again.
This repairs a record left set after a server rollback and roll-forward that resumed the worker without echoing
`gpu_share`. An absent field changes nothing (older workers), and `true` never sets it: only a registration or resume
does, after its checks. It is ignored from a worker that is not in service mode.

```json
{"running_tasks": ["task_789"], "services": [...], "gpu_share": false}
```

#### `GET /api/v1/workers/{id}/work`

Poll for a task. Returns 204 if no work available. Task matching considers: runtime capability, worker group, and dataset affinity (prestage=require, cache=prefer).

```bash
curl http://localhost:8080/api/v1/workers/wrk_abc123/work \
  -H "X-Worker-Key: secret-key-1"
```

Response (200): Full task object with CWL tool, inputs, runtime hints.

Response (204): No content — no work available.

#### `GET /api/v1/workers/{id}/services`

The services the server holds a service-mode worker responsible for: its RUNNING service tasks (at most 64, oldest
first). Authorized like the heartbeat (the key bound to the worker, and its incarnation header if the row has one); a
key that may no longer join the worker's group gets 403, as on `/work`, and so does a worker row that is not in service
mode.

```json
[
  {"task": { ... }, "stop_requested": false, "submission_live": true}
]
```

`task` is the task as `/work` hands it out, but without any credential or secret (a resumed service is never given a
staging token again). `stop_requested` is true when the task has a stop request; `submission_live` is false when its
submission row is missing or terminal. In both cases the worker should stop the service (the heartbeat's
`cancel_tasks` lists it too).

#### `PUT /api/v1/workers/{id}/tasks/{tid}/status`

Report task progress.

```bash
curl -X PUT http://localhost:8080/api/v1/workers/wrk_abc123/tasks/task_456/status \
  -H "X-Worker-Key: secret-key-1" \
  -H "Content-Type: application/json" \
  -d '{"state": "RUNNING"}'
```

Returns `409 Conflict` (`error.code: CONFLICT`) instead of applying the report when:
- **already-terminal** — the task has already reached a terminal state (SUCCESS, FAILED, or SKIPPED), e.g. a concurrent cancel fan-out or a prior report beat this one.
- **not-owner** — the task's `external_id` no longer matches this worker's id (it was reaped/requeued and re-checked-out, or never checked out by this worker to begin with). This is the guard a stuck-task reap or a checkout race relies on: a late report from a worker that lost ownership is dropped rather than silently accepted.
- the requested state is itself terminal (terminal results must go through `/complete`, not `/status`).
- the task cannot transition from its current state to the requested state (`CanTransitionTo` rejects it).
- the state changed concurrently between the read and the compare-and-set write.

In every 409 case the worker's report is dropped; the worker logs and moves on rather than retrying (a 409 is a deliberate, not transient, refusal — see `/complete` below and the report retry behavior in `internal/worker/worker.go`).

#### `PUT /api/v1/workers/{id}/tasks/{tid}/complete`

Report task completion with results.

```bash
curl -X PUT http://localhost:8080/api/v1/workers/wrk_abc123/tasks/task_456/complete \
  -H "X-Worker-Key: secret-key-1" \
  -H "Content-Type: application/json" \
  -d '{
    "state": "success",
    "exit_code": 0,
    "stdout": "Prediction complete.",
    "stderr": "",
    "outputs": {
      "predictions": {
        "class": "Directory",
        "location": "file:///scratch/gowe/task_456/output"
      }
    }
  }'
```

Returns `409 Conflict` (`error.code: CONFLICT`) instead of applying the report when:
- **already-terminal** — the task has already reached a terminal state, e.g. a concurrent cancel fan-out already SKIPPED it, or the task was reaped as stuck and FAILED, or another report already landed.
- **not-owner** — the task's `external_id` no longer matches this worker's id, e.g. the task was reaped/requeued and re-checked-out by a different worker while this worker was still running it.
- **another attempt** — the report carries `retry_count` (the task's value when this worker checked it out) and the task's is different now: the task was retried under the same id after an earlier report was stored and its answer lost. Reports of older workers have no `retry_count` and are not compared.
- the terminalizing compare-and-set write loses a race against a concurrent terminal write between the read and the write.

A worker that gets a 409 from `/complete` drops its result and keeps the task's working directory on disk (it does not retry and does not clean up) — see the worker protocol note above. Its retryable-vs-declined classification is in `reportComplete` (`internal/worker/worker.go`): network errors, 5xx, 429, and 408 are retried until the worker's `--report-retry-window` (default 10 min) ends; a 409 is never retried.

#### `DELETE /api/v1/workers/{id}`

Deregister a worker.

```bash
curl -X DELETE http://localhost:8080/api/v1/workers/wrk_abc123 \
  -H "X-Worker-Key: secret-key-1"
```

#### Worker peer address

The server records, at registration and on every heartbeat, the host part of the network address the request came
from (`peer_addr`), as its own connection saw it: printable ASCII, at most 64 bytes. It is **never** taken from
`X-Forwarded-For`, `X-Real-IP` or `True-Client-IP` (any client can set them), whatever `--behind-proxy` says, so
**behind a reverse proxy the value is the proxy's address**, not the worker's. An empty address, or `@` (the server
listens on a unix socket), is unknown: a registration stores it as empty, and a heartbeat with an unknown address
keeps the stored one. It is shown only to server admins and to managers of the worker's group
(`GET /api/v1/worker-groups/{group}/workers`, `gowe worker-groups workers`, the group's page `/worker-groups/{group}`
in the web UI, and the *Peer address* column of the `/workers` page, which only server admins see); the worker
routes (`POST`/`GET /api/v1/workers`), `/api/v1/fleet`, `/api/v1/hosts` and the `/workers` page for non-admins never
carry it. The server's INFO log line `worker registered` contains it (`peer_addr=`): server logs are for operators
and admins, so give access to them accordingly.

#### Offline workers and removing them

A worker that sends no heartbeat for 30 s is marked offline by the reaper (its RUNNING tasks are requeued) and its
row **stays listed**, so operators see which worker stopped. "Offline" does not mean stopped: a worker that only
missed heartbeats becomes online again with its next one. In its first 30 s after a start, and for 30 s after a pass
that failed (database away), the reaper marks no worker offline, so that workers can send a heartbeat and report the
tasks that ended meanwhile. Removing the row is an explicit action:

- managers of the group and server admins: `DELETE /api/v1/worker-groups/{group}/workers/{id}`
  (`gowe worker-groups remove-worker <group> <worker-id>`), or the *Remove* buttons of the group's page
  `/worker-groups/{group}` in the web UI;
- server admins, any group: `DELETE /api/v1/admin/workers/{id}` (`gowe admin remove-worker <worker-id>`), or the
  delete buttons of the `/workers` page.

A worker is removed only when it is offline **and** has sent no heartbeat for 3 x the worker timeout (90 s); otherwise
the answer is `409` (the UI: an error message). The margin over the 30 s after which the reaper marks a worker
offline keeps a worker with a short heartbeat gap from being removable the moment it is marked offline. The check is
made in the same database transaction as the delete, which also requeues any RUNNING task still attributed to the
worker, so a worker whose heartbeat reached the server before the delete is not removed. The server cannot tell a
stopped worker from one that is still running but has not reached it for 90 s (a network partition, a suspended
process): such a worker is removed, its tasks are requeued and may run a second time elsewhere, and from then on its
requests (heartbeat, checkout, task reports) are answered `404`. **It does not register again by itself**: restart
it, and it registers as a new worker. After its row is removed a checkout never hands it a task. To retire a worker:

1. stop it on its host (or revoke its key, which refuses its next heartbeat);
2. wait until it is offline (30 s without heartbeat, then up to 10 s for the reaper), and until it has sent no
   heartbeat for 90 s in all;
3. remove it.

A removed worker that is started again with a valid key registers again, as a new worker with a new id. Revoking a
key does not stop a task already running on a worker, nor recall the token that task received.

---

### Services

#### `GET /api/v1/services`

Lists the long-running services (`gowe:Service` tasks) and the resources they hold, newest first. Who sees which
services is decided in one place (`ListServices` in `internal/server/group_admin.go`, also behind the web UI page
`/services` and `gowe services`): a server admin sees all; any other signed-in caller, a service identity included, sees
the services of their own submissions and of the worker groups they manage; no user or the anonymous user gets `401`.

Query: `all=true` (ended services too; default only services whose task has not ended), `label` (repeatable,
`key:value` exact or `value` for any key, all must match the submission's labels), `limit` (1-500, default 200). A
malformed value is `400`.

```bash
curl "http://localhost:8080/api/v1/services?all=true&label=project:llm" -H "Authorization: $TOKEN"
```

Response (`data`):

```json
{
  "services": [
    {
      "submission_id": "sub_1a2b", "task_id": "task_3c4d", "workflow_id": "wf_5e6f", "workflow_name": "vllm-service",
      "owner": "alice@bvbrc", "worker_group": "llm", "labels": {"project": "llm"},
      "task_state": "RUNNING", "service_state": "ready",
      "host": "gpu01.example.com", "port": 20000, "scheme": "http", "url": "http://gpu01.example.com:20000",
      "gpus": [{"uuid": "GPU-1a2b3c4d-0000-1111-2222-333344445555", "index": 3}],
      "worker_id": "wrk_7a8b", "worker_name": "gpu01-svc",
      "charged_cores": 8, "charged_ram_mb": 65536, "charged_gpus": 1,
      "image_sha256": "4f…", "submitted_at": "2026-12-10T09:00:00Z", "queued_since": "2026-12-10T09:00:01Z",
      "started_at": "2026-12-10T09:00:05Z", "ready_at": "2026-12-10T09:03:00Z", "updated_at": "2026-12-10T10:00:00Z",
      "stop_requested": false
    }
  ]
}
```

- `service_state` is the state the server shows for every task read: the reported one (`starting`, `ready`,
  `unhealthy`, `stopping`), `stopped` once the task ended, `lost` while its worker is silent, `stopping` with a stop
  request; empty while a task not yet RUNNING has no status. `queued_since` is when the task was created, so a reader
  sees how long a service has waited for a worker.
- `url` is `scheme://host:port` when the worker reported host and port. `ended_at` is set for an ended task.
- `reason` (when present) says why a service ended or is not healthy: the status detail; otherwise taken from the
  task's stderr (of which the server reads only the first 1 KiB and the last 4 KiB): the last non-empty line of the
  service's log tail, or the worker's own message (start timeout, foreign listener, shutdown, ...) followed by the
  last line of the log tail it attached; prefixed with `exit code N: ` for a positive exit code the text does not
  already name; cut to 300 characters. The secrets the server still holds for the task (its delegated credential and
  submission secrets while it has not ended, the submission's token until it is purged) are masked as `[REDACTED]`;
  once a task has ended its hints are scrubbed, so for an ended service the reason relies on the redaction its worker
  applied to the log tail before reporting it. A task whose stored hints cannot be read shows no reason. Tokens, the
  storage credential, the environment, the tool document and full stderr are never part of the answer.
- For a `QUEUED` service without such a reason, `reason` is a wait reason computed when the list is read, from the
  online service-mode workers of its group and the checkout's own GPU accounting. The workers are narrowed step by
  step, and the first step that leaves none is named, describing exactly the workers it looked at: none in the
  group; none with its `prestage` dataset(s); it declares `gpu_memory` but none of those shares GPUs
  (`--gpu-share`); none of those has the number of GPUs it needs (with `gpu_memory`, only a GPU-sharing worker's
  GPUs count); none of those has a free slot. Then, on the workers that could take it: no free whole GPU(s), no GPU
  with enough free memory for the share (naming the declared and the largest free amount), or every GPU held whole.
  When nothing blocks it the text is `waiting for a worker`, which claims nothing (a service just queued shows it
  until a worker polls; the checkout's other gates, such as cores, memory or the container runtime, are not
  repeated). While the server, the group or the workers that could take it are paused, the text says that instead.
- A service task whose submission row is gone (the case force release handles for admins only) is listed to server
  admins only.

---

### Active tasks

#### `GET /api/v1/tasks/active`

Lists the tasks that are waiting (`PENDING`, `SCHEDULED`, `QUEUED`) or `RUNNING`, in the worker queue order
([Worker queue order](#worker-queue-order); `submission_priority` is the priority of the task's top-level submission),
at most 500. Sub-workflow proxy tasks (`executor_type` `subworkflow`) are left out. Who sees which tasks is decided in
one place (`ListActiveTasks` in `internal/server/group_admin.go`, also behind the web UI page `/tasks`), by the
services list's rule: a server admin sees all; any other signed-in caller, a service identity included, sees the tasks
of their own submissions (child submissions of sub-workflows included) and the worker tasks of the worker groups they
manage (group from the task's `worker_group` hint, `default` when empty or unreadable); a task whose submission row
is gone is listed to admins only; no user or the anonymous user gets `401`. The filter is applied in the query, and
the totals and the page are read in one transaction, so `total` and `counts` count exactly what the caller may see.

Query: `state=running|queued|all` (default `all`); another value is `400`.

```bash
curl "http://localhost:8080/api/v1/tasks/active?state=queued" -H "Authorization: $TOKEN"
```

Response (`data`):

```json
{
  "tasks": [
    {
      "task_id": "task_1a2b", "submission_id": "sub_3c4d", "step_id": "fold", "scatter_index": -1,
      "state": "RUNNING", "executor_type": "worker", "worker_group": "gpu", "submission_priority": 0, "priority": 0,
      "created_at": "2026-12-12T09:00:00Z", "started_at": "2026-12-12T09:02:00Z",
      "owner": "alice@bvbrc", "workflow_name": "protein-fold", "worker_name": "gpu01",
      "charged_cores": 8, "charged_ram_mb": 32768, "charged_gpus": 1
    }
  ],
  "total": 1, "truncated": false,
  "counts": {"PENDING": 0, "SCHEDULED": 0, "QUEUED": 0, "RUNNING": 1}
}
```

Every caller, admins included, gets these fields only: no runtime hints, tool, job, inputs, outputs, logs or
`external_id`. `worker_name` is the name of the worker row whose id is a `RUNNING` worker task's `external_id` (where
checkout records the worker); empty otherwise. `total` is the number of tasks the state filter selects, before the
cap; `truncated` is `true` when `tasks` holds fewer; `counts` gives the tasks per active state whatever the filter.

`GET /api/v1/admin/tasks/active` (admins only) is unchanged: every active task as a full task record (credentials
scrubbed), proxies included, uncapped.

---

### Hosts

#### `GET /api/v1/hosts`

Read-only per-host view of the fleet (#323): workers grouped by the `host_id` they reported at registration, sorted by
`host_id`. Same authentication as `GET /api/v1/fleet` (any signed-in user via the normal provider token; no worker key).
The numbers are the ones behind the `gowe_host_*` Prometheus gauges (label `host`); the charged totals are exported as
`gowe_host_charged_cpus` and `gowe_host_charged_mem_bytes`, next to `gowe_host_claimed_cpus` /
`gowe_host_claimed_mem_bytes`.

```bash
curl http://localhost:8080/api/v1/hosts -H "Authorization: $TOKEN"
```

Response (`data`):

```json
{
  "hosts": [
    {
      "host_id": "3f2a9c1d8e7b6a50",
      "hostnames": ["compute-01.example.com"],
      "cpus": 192,
      "mem_mb": 1547000,
      "claimed_cpus": 96,
      "claimed_mem_mb": 700000,
      "charged_cpus": 8,
      "charged_mem_mb": 32000,
      "usage": {"load1": 12.5, "load5": 10.1, "mem_total_mb": 1547000, "mem_available_mb": 900000, "sampled_at": "2026-11-24T10:00:00Z"},
      "usage_at": "2026-11-24T10:00:01Z",
      "gpus": [
        {"index": 0, "uuid": "GPU-1a2b3c4d-0000-1111-2222-333344445555", "name": "NVIDIA H200 NVL", "mem_total_mb": 143771, "mem_used_mb": 40960, "util_pct": 87, "usage_at": "2026-11-24T10:00:01Z"}
      ],
      "workers": [
        {"id": "wrk_abc123", "name": "gpu-worker-01", "group": "esmfold", "state": "online", "runtime": "apptainer",
         "slots": 1, "max_cpus": 64, "max_mem_mb": 500000, "gpu_enabled": true, "gpu_device": "0", "version": "abc1234", "last_seen": "2026-11-24T10:00:01Z", "running_tasks": 1},
        {"id": "wrk_def456", "name": "gpu-worker-02", "group": "esmfold", "state": "offline", "runtime": "apptainer",
         "last_seen": "2026-11-23T08:00:00Z", "running_tasks": 0}
      ],
      "workers_online": 1,
      "workers_total": 2,
      "running_tasks": 1
    }
  ]
}
```

- A host is listed while it has any worker row, but `cpus`/`mem_mb` (physical, max over workers; omitted when unknown),
  `claimed_cpus`/`claimed_mem_mb` (sum of `max_cpus`/`max_mem_mb`), `charged_cpus`/`charged_mem_mb` (sum of the
  charges of their running tasks, see [Capacity accounting at checkout](#capacity-accounting-at-checkout)), `usage` and
  `gpus` come from its **online** workers only; `workers` lists all of them, offline ones included.
- `usage` is the most recent host sample of an online worker, omitted when older than 2 minutes. `gpus` has one entry per
  distinct uuid (not deduplicated by index), sorted by `index` then `uuid`.
- An absent `mem_used_mb` / `util_pct` means **unknown** (no sample in the last 2 minutes), not zero. `usage_at` on a GPU
  is the server receive time of the worker report that supplied its `mem_used_mb` (or `util_pct` when there is no
  `mem_used_mb`); it is absent when the GPU has no fresh sample.
- `gpus`, `cpus`, `mem_mb` and the claimed totals are computed from **online** workers only, so a host whose GPU worker
  is offline or restarting lists no `gpus`.
- Each worker carries `gpu_enabled` and `gpu_device` (omitted when false/empty) as registered, to relate running work to
  GPUs.
- `running_tasks` counts RUNNING worker tasks checked out by each worker.
- Workers registered without a `host_id` (older workers) are grouped by hostname under `host_id` `hostname:<hostname>`
  with `"legacy": true`; they get no `gowe_host_*` gauges.
- The `hostnames` field is admin-only: for non-admin callers it is omitted and a legacy host's id becomes
  `legacy:<smallest worker id>`. Worker names default to the machine's hostname and are returned to every caller, exactly
  as on `/fleet`. Admins see everything (the admin fleet page shows the same view).
- The charged totals are summed by `host_id` only. The checkout host gate below also groups by worker key, so workers
  registered with different keys on one host show up together here but are gated separately.

#### Capacity accounting at checkout

When a worker checks out a task, the server charges the task against the worker and its host, per dimension (cores,
RAM): the **charge** is the task's request (`ResourceRequirement` cores / ram), else the worker's default share
(`default_task_cores` / `default_task_ram_mb`, optional at registration; a share above the worker's effective
capacity is rejected with 400), else 0. The charge is stored on the task (`charged_cores`, `charged_ram_mb`) and
cleared when the task is requeued (stale worker, heartbeat reconciliation, worker deletion).

A task is only handed to a worker when its charge fits two gates:
- **Worker gate:** `max_cpus` / `max_mem_mb` minus the charges of the worker's own RUNNING tasks.
- **Host gate:** the host capacity (`host_cpus` / `host_mem_mb`) minus the charges of the RUNNING tasks of all workers
  that are not offline with the same `host_id` **and** the same worker key. Workers without a `host_id`, or without a reported host
  capacity, are only worker-gated.

A request larger than the effective capacity (the smaller of `max_cpus` and `host_cpus`; same for memory) is never
offered to that worker, and the scheduler uses the same effective capacity when it decides whether any worker could ever
run a task. A task that charges nothing (no request, no default share) is never held back, even on an over-committed
host. Running tasks of offline workers are not counted (the reaper requeues them), except the checking-out worker's own; a RUNNING task checked out by an older server has no charge and counts as 0.

**GPUs** are a third dimension, counted per worker only (no host term, no default share). A task's GPU request is
`gpus` (from `gowe:Execution.gpu_count` or `CUDARequirement.cudaDeviceCountMin`), else 1 when it only carries
`requires_gpu` (`gpu: true`, and tasks and workflows from before GPU counts), else 0. A worker's GPU capacity is the
number of GPUs in the inventory it registered with `--gpu`:
- A CPU-only worker is never offered a task that needs a GPU.
- A GPU worker with an inventory of `c` GPUs is offered a task needing `k` GPUs only when `k <= c` and, for `k > 0`,
  `k` fits `c` minus the GPUs charged to the worker's own RUNNING tasks.
- A GPU worker that registered no inventory (older worker) or an empty one (`nvidia-smi` failed) has an unknown
  capacity: it is offered only tasks needing at most one GPU, with no free-GPU gate.

The GPU charge is stored on the task (`charged_gpus`, 0 for a task that needs no GPU) with the same lifecycle as
`charged_cores`; a multi-task GPU worker gives the task exactly that many of its devices. A task that needs more
GPUs than any online GPU worker of its group can give is not failed at dispatch: it stays queued, like a GPU task
while no GPU worker is online. GPU workers are still preferred for GPU tasks at checkout.

When a GPU worker registers with GPU UUIDs that another **online** worker with the same `host_id` also reports, the
server logs a WARN naming both workers and the shared UUIDs: the two would hand out the same devices (give each worker
its own GPUs with `--gpu-id`). The registration is not rejected, since a restarted worker's previous row stays online
until the reaper marks it offline.

**Holding capacity for a waiting task** (`--checkout-hold-after`, default `10m`, `0` disables). On a worker that runs
several tasks at once, a large task could otherwise wait forever: whenever one of the worker's tasks ends, smaller
tasks behind the large one take the freed capacity before enough is free for it. So when a worker that has running
tasks checks out, the server looks for the first queued task in queue order (priority, then age) that this worker
could otherwise take and that has waited longer than the hold-after duration (counted from its last dispatch, else its
creation), whose charge does not fit what is free on the **worker gate** (`max_cpus` / `max_mem_mb` minus the charges
of the worker's own running tasks) in some dimension, and that would fit the host gate once the worker's own running
tasks finished. If it finds one, the worker does not take tasks behind it that charge the dimension it is short of
(cores, RAM, GPUs, or several). GPUs count only on a worker with a GPU inventory; a task that needs no GPU is never
held for a GPU shortfall. It still takes tasks ahead of it, and tasks behind it that charge nothing in that dimension
(including tasks that charge nothing at all), as usual. Once enough capacity is free, tasks behind the one
the worker held for are not considered at that checkout, whatever their GPU or cache-dataset preference; tasks ahead
of it keep their place. The server keeps the held-for task per
worker in memory; after a server restart the next checkout re-establishes it.

- A worker that runs one task at a time never holds: it only asks for work when it is idle, so its own gate is never
  short.
- Only the worker gate triggers a hold. A task waiting only for host capacity used by other workers on the same host
  is not protected, because those workers may never be offered it and holding on this worker would not free anything
  for it.
- A dimension without `max_cpus` / `max_mem_mb` never triggers a hold.
- A hold has no time limit: it lasts until the worker's own running tasks have freed enough capacity.
- Every worker of a group that could run the waiting task holds for it at the same time, and only one of them will
  take it; the others release at their next checkout.
- If other workers on the host take the freed capacity before the waiting task is checked out, the task waits again
  and the hold starts over.
- A task requeued after its worker went away keeps its dispatch time, so it can count as waiting immediately.
- The search looks at the first 50 short, aged tasks in queue order; if none of them qualifies, nothing is held.
- The server logs at Info when a worker starts holding for a task (worker id, task id, the short dimensions, charge
  and free capacity).

Known undercounts:
- A cancelled task releases its charge as soon as the server marks it terminal, before the worker has actually stopped
  its process. For GPUs, a multi-task worker makes the next task wait (at most 60 s) until the device is released.
- Tasks already RUNNING when the server is upgraded have no charge until they are requeued and checked out again.

---

### File Upload & Download

Requires `--upload-backend` to be configured. See [File Upload Proxy](#file-upload-proxy) flags.

#### `POST /api/v1/files`

Upload a file. Forwarded to configured backend (local, shock, s3).

```bash
curl -X POST http://localhost:8080/api/v1/files \
  -H "Authorization: $TOKEN" \
  -F "file=@input.fasta"
```

Response (201):

```json
{
  "location": "file:///workdir/uploads/input.fasta",
  "filename": "input.fasta",
  "size": 12345
}
```

The returned `location` URI can be used directly in submission inputs.

#### `GET /api/v1/files/download`

Download a file or list a directory below `--upload-download-dirs`. Query parameters: `location` (a `file://` URI or absolute path) and, for the output of a submission, `submission_id`.

What a caller may read:

- A server admin: any file below a download directory, and a listing of any directory there.
- Anyone else (the anonymous user and service identities included, each as its own user):
  - their own local uploads (`--upload-backend local`): the folder of each upload records the uploader, and that folder may be listed. Uploads made before this rule (folders without an uploader) are readable by admins only.
  - with `submission_id` naming a submission they may read (their own): a location that is one of its outputs (submission outputs, or outputs of its tasks) or lies below an output `Directory`, and whose outermost ancestor named like a task directory (`<task id>`, or its `_output`, `_staging`, `_tmp` siblings: worker and server executor task directories, stage-out directories) is the directory, not a symbolic link, of a task of the submission or of one of its child submissions, or of a task of another submission they may read (an output passed through from their earlier submission); another user's task directory there refuses the request, and so does a path with more than 8 components named like task ids that are not tasks of the submission. Only a directory at or below an output `Directory` may be listed.

All anonymous callers share one identity (`anonymous`): anonymous uploads and the outputs of anonymous submissions are readable by every anonymous caller. Outputs that exist only in the server's private expression-output or literal directories (ExpressionTool results and literal file contents the server writes itself) are not served by this route to non-admins. These rules cover this route only: a worker stages the local paths a submission names, whoever owns them (restrict those with the worker's `--input-root` allow-list).

Anything else is `403 DOWNLOAD_FORBIDDEN`. The path is opened through `os.Root` at the granted directory (the upload folder, the task directory, or for admins the download directory), so a symbolic link never leads out of it; only regular files are served, and FIFOs or devices are refused. `gowe run` sends `submission_id` when it downloads outputs; an older `gowe` does not, so its output download is refused for non-admins and it falls back to the local path.

```bash
# Download an output of a submission
curl 'http://localhost:8080/api/v1/files/download?location=file:///workdir/stage/task_123/out.txt&submission_id=sub_456' \
  -H "Authorization: $TOKEN" -o out.txt

# List an output directory
curl 'http://localhost:8080/api/v1/files/download?location=file:///workdir/stage/task_123/results&submission_id=sub_456' \
  -H "Authorization: $TOKEN"
```

Directory listing response:

```json
[
  {"basename": "counts.tsv", "location": "file:///workdir/stage/task_123/results/counts.tsv", "is_dir": false, "size": 12345},
  {"basename": "plots", "location": "file:///workdir/stage/task_123/results/plots", "is_dir": true, "size": 4096}
]
```

---

### BV-BRC Integration

Requires a valid BV-BRC token (server-side or user-provided).

#### `GET /api/v1/apps`

List BV-BRC applications (cached 5 minutes).

```bash
curl http://localhost:8080/api/v1/apps -H "Authorization: $TOKEN"
```

#### `GET /api/v1/apps/{appID}`

Get BV-BRC app details.

```bash
curl http://localhost:8080/api/v1/apps/GenomeAssembly2 -H "Authorization: $TOKEN"
```

#### `GET /api/v1/apps/{appID}/cwl-tool`

Auto-generate a CWL CommandLineTool wrapper from the BV-BRC app schema.

```bash
curl http://localhost:8080/api/v1/apps/GenomeAssembly2/cwl-tool -H "Authorization: $TOKEN"
```

```json
{
  "app_id": "GenomeAssembly2",
  "cwl_tool": "cwlVersion: v1.2\nclass: CommandLineTool\nhints:\n  gowe:Execution:\n    executor: bvbrc\n    bvbrc_app_id: GenomeAssembly2\n..."
}
```

#### `GET /api/v1/workspace`

Browse BV-BRC workspace.

| Parameter | Default | Description |
|-----------|---------|-------------|
| `path` | user home | Workspace path to list |

```bash
curl 'http://localhost:8080/api/v1/workspace?path=/awilke@bvbrc/home/' \
  -H "Authorization: $TOKEN"
```

---

### Server-Sent Events (SSE)

#### `GET /api/v1/sse/submissions/{id}`

Stream real-time submission updates. Connection auto-closes when submission reaches terminal state.

```bash
curl -N http://localhost:8080/api/v1/sse/submissions/sub_xyz789 \
  -H "Authorization: $TOKEN"
```

Events:

| Event | When | Data |
|-------|------|------|
| `init` | Immediately on connect | Full submission state |
| `update` | State changes | Updated submission state |
| `complete` | Terminal state reached | Final submission state |
| (heartbeat) | Every 2s when idle | Comment line (`: heartbeat`) |

```
event: init
data: {"id":"sub_xyz789","state":"pending",...}

event: update
data: {"id":"sub_xyz789","state":"running",...}

: heartbeat

event: complete
data: {"id":"sub_xyz789","state":"completed","outputs":{...}}
```

---

### Admin

Requires admin role (configured via `--admins`, `GOWE_ADMINS`, or config file).

#### `GET /api/v1/admin/users`

List all users.

```bash
curl http://localhost:8080/api/v1/admin/users -H "Authorization: $ADMIN_TOKEN"
```

```json
[
  {"username": "awilke@bvbrc", "provider": "bvbrc", "role": "admin", "created_at": "..."},
  {"username": "user@bvbrc", "provider": "bvbrc", "role": "user", "created_at": "..."}
]
```

#### `PUT /api/v1/admin/users/{username}/role`

Update a user's role.

```bash
curl -X PUT http://localhost:8080/api/v1/admin/users/user@bvbrc/role \
  -H "Authorization: $ADMIN_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"role": "admin"}'
```

#### `PUT /api/v1/admin/submissions/{id}/priority`

Set the queue priority of a top-level submission (-100..100; `400` outside, or without an integer `priority`). It is
copied to the submission's sub-workflow submissions and to all their tasks: tasks not yet handed out (and those a
retry or requeue puts back) are ordered by it, running tasks are not interrupted. A sub-workflow submission is `400`
naming its top-level submission; an unknown id `404`; a caller who is not a server admin `403`. The change is logged
(`submission priority changed`, with `by`, `old` and `new`). Submission JSON carries `priority` (a child: its top-level
submission's).

```bash
curl -X PUT http://localhost:8080/api/v1/admin/submissions/sub_3c4d/priority \
  -H "Authorization: $ADMIN_TOKEN" -H "Content-Type: application/json" -d '{"priority": 10}'
```

```json
{"submission_id": "sub_3c4d", "old_priority": 0, "priority": 10}
```

#### `GET /api/v1/admin/queue`

What is paused and how many tasks run ([Queue pause](#queue-pause)).

```json
{
  "server": {"paused": false, "changed_by": "root", "changed_at": "2026-12-28T10:00:00Z"},
  "submissions": {"paused": false},
  "groups": [{"group": "gpu", "paused": true, "changed_by": "root", "changed_at": "2026-12-28T11:00:00Z", "running": 2}],
  "workers": [{"id": "wrk_1a2b", "name": "gpu01", "group": "gpu", "state": "online", "paused": true,
               "changed_by": "root", "changed_at": "2026-12-28T11:05:00Z", "running": 1}],
  "running": {"total": 5, "groups": {"default": 3, "gpu": 2}, "other_executors": 1}
}
```

`groups` and `workers` list only what is paused by name. `changed_by` and `changed_at` name the last change of a switch,
a resume included; they are absent when it was never changed. `running` counts `RUNNING` tasks: batch worker tasks in
`total` and, by the worker's group, in `groups`; tasks of the other executors in `other_executors`. Services and
sub-workflow proxies are not counted.

#### `PUT /api/v1/admin/queue`

Set one switch: `scope` is `server`, `group`, `worker` or `submissions`; `name` is the group or the worker id (only for
those two scopes); `paused` is required; `force` (optional) resumes the server or a group without online workers and is
ignored otherwise. Answers the status after the change; for `server` and `group` with
`online_batch_workers`, the number of batch workers of the scope that are online and not paused themselves. `400` for an
invalid body, `404` for an unknown worker, `409` for a resume without online workers and without `force`, `403` for a caller who is not a server admin. The change is logged (`queue
pause changed`, with `admin`, `scope`, `name` and `paused`).

```bash
curl -X PUT http://localhost:8080/api/v1/admin/queue \
  -H "Authorization: $ADMIN_TOKEN" -H "Content-Type: application/json" \
  -d '{"scope": "group", "name": "gpu", "paused": true}'
```

#### `POST /api/v1/admin/worker-keys`

Mint a per-worker key. The raw secret is returned **exactly once**; only its SHA-256 hash is persisted. `groups` scopes which worker groups the key may join (empty = any); `expires_at` is optional. `label` may be at most 200 bytes long and `description` at most 1000 bytes (`400` otherwise).

```bash
curl -X POST http://localhost:8080/api/v1/admin/worker-keys \
  -H "Authorization: $ADMIN_TOKEN" -H "Content-Type: application/json" \
  -d '{"label":"gpu-node-01","groups":["esmfold"],"description":"A100 box","expires_at":"2026-12-31T00:00:00Z"}'
```

Response (201) — save `key` now, it cannot be retrieved again:

```json
{
  "key": "gwk_o4Zk...redacted...",
  "worker_key": {
    "id": "wk_1f2e...",
    "label": "gpu-node-01",
    "key_prefix": "gwk_o4Zk8Q",
    "groups": ["esmfold"],
    "disabled": false,
    "created_by": "awilke@bvbrc",
    "created_at": "2026-07-06T12:00:00Z",
    "expires_at": "2026-12-31T00:00:00Z"
  },
  "warning": "store this key now; it cannot be retrieved again"
}
```

#### `GET /api/v1/admin/worker-keys`

List all worker keys. Key hashes and raw secrets are never returned — only metadata and the non-secret `key_prefix`.

```bash
curl http://localhost:8080/api/v1/admin/worker-keys -H "Authorization: $ADMIN_TOKEN"
```

#### `PATCH /api/v1/admin/worker-keys/{id}`

Enable/disable or edit a key. Disabling is the **reversible** form of revocation. Any subset of fields may be sent; `clear_expiry: true` removes an expiry.

```bash
# Disable a key without deleting it
curl -X PATCH http://localhost:8080/api/v1/admin/worker-keys/wk_1f2e... \
  -H "Authorization: $ADMIN_TOKEN" -H "Content-Type: application/json" \
  -d '{"disabled": true}'
```

#### `DELETE /api/v1/admin/worker-keys/{id}`

Permanently revoke (delete) a key. Use this for a compromised worker — other workers' keys are unaffected.

```bash
curl -X DELETE http://localhost:8080/api/v1/admin/worker-keys/wk_1f2e... \
  -H "Authorization: $ADMIN_TOKEN"
```

#### `POST /api/v1/admin/service-tokens`

Create a [service token](../security/authentication.md#service-tokens): an identity of its own for a program such as
the model router. A request made with a token of name `N` is the user `N@service.gowe` (role user, never an admin, no
BV-BRC token). `name` is 1-64 characters, a lower-case letter or digit followed by lower-case letters, digits, `.`, `_`
or `-`; several tokens may share a name (rotation). `description` is at most 1000 bytes. `expires_in` is an optional
Go duration between `1h` and `8760h`; without it the token does not expire. Unknown fields are refused (`400`), so a
misspelt `expires_in` cannot create a token that never expires. At most 20 tokens per name and 500 in total (`409`
beyond).

```bash
curl -X POST http://localhost:8080/api/v1/admin/service-tokens \
  -H "Authorization: $ADMIN_TOKEN" -H "Content-Type: application/json" \
  -d '{"name":"model-router","description":"router in prod","expires_in":"2160h"}'
```

Response (201, `Cache-Control: no-store`) — `token` is returned only here; only its SHA-256 hash is stored:

```json
{
  "id": "svt_6d1c...",
  "name": "model-router",
  "username": "model-router@service.gowe",
  "token": "gowe_svc_...redacted...",
  "token_prefix": "gowe_svc_Q2xhdW",
  "created_at": "2026-11-26T12:00:00Z",
  "expires_at": "2027-02-24T12:00:00Z"
}
```

Allow it in a worker group with `gowe admin worker-groups set model-router --user model-router@service.gowe`. The
program sends it as `Authorization: Bearer gowe_svc_...` (never in `X-MG-RAST-Token`, where it is refused).

#### `GET /api/v1/admin/service-tokens`

List every service token, newest first, as `{"total": N, "service_tokens": [...]}`: `id`, `name`, `username`,
`token_prefix`, `description`, `created_by`, `created_at`, `expires_at`, `last_used_at` (written at most once a
minute) and `expired`. Never the token or its hash.

#### `DELETE /api/v1/admin/service-tokens/{id}`

Revoke (delete) a service token: `200` `{"id": ..., "revoked": true}`, `404` when there is no such token. The next
request made with the token is refused (`401`); work it already submitted is not cancelled.

#### `GET /api/v1/admin/worker-groups`

The [worker group access policy](#worker-group-access) as stored: `default_deny` and every rule, sorted by group name.
It first reloads the stored policy into the enforced one, so the listing is what is in force, and it re-syncs the two
after a write answered `500` "stored but not reloaded". `500` when the stored policy cannot be loaded (the previous
policy then stays in force).

```json
{
  "default_deny": false,
  "groups": [
    {"group": "model-router", "users": ["awilke@bvbrc", "svc-router@bvbrc"], "managers": ["lead@bvbrc"], "admins": true,
     "updated_by": "root@bvbrc", "created_at": "2026-11-25T10:00:00Z", "updated_at": "2026-11-25T10:00:00Z"}
  ]
}
```

#### `PUT /api/v1/admin/worker-groups/{group}`

Create or replace the rule of `{group}` (`default` for the default group). The body is
`{"users": [...], "managers": [...], "admins": bool}`; `users` replaces the previous list, duplicates are dropped,
unknown fields are refused. `managers` is optional: absent keeps the stored managers (none for a new rule), a list —
also `[]` — replaces them, and `null` is refused (`400`: use `[]` to clear, omit to keep); it is validated like
`users`, and managers on `default` are refused (`400`). Answers with the stored rule. When the PUT removed one or
more managers, the answer also carries `"group_key_ids": [...]`, the ids of the worker keys whose groups are exactly
`[{group}]`: they stay valid, the admin decides (one INFO line with their count). Takes effect at once. If the rule
cannot be read back after it was stored and loaded, a PUT without `managers` answers `500` saying so (the rule is
stored and in force; the kept managers are not known to the answer); a PUT with `managers` answers with the rule as
sent.

```bash
curl -X PUT http://localhost:8080/api/v1/admin/worker-groups/model-router \
  -H "Authorization: $ADMIN_TOKEN" -H "Content-Type: application/json" \
  -d '{"users": ["awilke@bvbrc", "svc-router@bvbrc"], "managers": ["lead@bvbrc"], "admins": true}'
```

#### `DELETE /api/v1/admin/worker-groups/{group}`

Remove the rule of `{group}`: the group becomes open, or admin-only when `default_deny` is `true`. `404` when the
group has no rule. The name is not checked against the group name rule, so a stored row with an invalid name (which
makes every reload fail) can be removed. When the rule had managers, or keys exist whose groups are exactly
`[{group}]`, the answer carries `"group_key_ids": [...]` (those keys stay valid).

#### `PUT /api/v1/admin/worker-groups-default-deny`

Set `default_deny` with the body `{"default_deny": true}` or `{"default_deny": false}` (required).

All three writes answer `400` (`VALIDATION_ERROR`) for an invalid group name (DELETE: an empty one), username or body
(a body larger than 1 MiB or with data after the JSON value is invalid), `503` "worker group policy is not enabled on
this server" when the server runs without a policy handle, and `500` (with an ERROR in the server log) when the change
was stored but could not be loaded; the previous policy then stays in force until a reload succeeds, so the stored
and the enforced policy differ: `GET /api/v1/admin/worker-groups` (`gowe admin worker-groups list`) re-syncs them
(see [Worker Group Access](#worker-group-access)).

### Worker groups (managers)

For the managers of a group and for server admins (normal user authentication, not under `/admin`; see
[Worker group managers](#worker-group-managers)). Every route on one group answers `401` to an unauthenticated or
anonymous caller, `400` for an invalid `{group}`, `403` (`FORBIDDEN`) when the caller is neither a server admin nor a
manager of `{group}` (also for a group without a rule), `404` when an admin names a group without a rule, and `503`
when the server runs without a policy handle. Writes take effect at once and answer `500` when the policy cannot be
reloaded. A `500` (reload failure or any other internal error) tells a caller who is not a server admin only
`internal error; ask a server admin` (the detail can name other groups and their users); the detail is in the
server log at ERROR, and server admins get it in the answer.

#### `GET /api/v1/worker-groups`

The rules the caller manages (a server admin: every rule), each with `users` and `managers`: `{"groups": [...]}`
(empty for a user who manages nothing).

#### `GET /api/v1/worker-groups/{group}`

The rule of `{group}`, in the format of the admin listing.

#### `POST /api/v1/worker-groups/{group}/users`

Add a user: body `{"username": "..."}` (validated like the admin `users`; unknown fields refused). Answers with the
rule. Adding a user already listed changes nothing.

#### `DELETE /api/v1/worker-groups/{group}/users/{username}`

Remove a user (`{username}` path-escaped). Answers with the rule; `404` when the user is not in the list.

#### `GET /api/v1/worker-groups/{group}/keys`

The worker keys whose groups are exactly `[{group}]`, in the format of `GET /api/v1/admin/worker-keys` (never a hash
or raw key).

#### `POST /api/v1/worker-groups/{group}/keys`

Issue a worker key for exactly `[{group}]`, `created_by` the caller: body `{"label": "...", "description": "...",
"expires_at": "RFC 3339"}` (same validation as the admin route: `label` at most 200 bytes, `description` at most
1000 bytes; `groups` is refused). Answers `201` like `POST /api/v1/admin/worker-keys`, with the raw key **once**.
`409` (`CONFLICT`) while worker authentication is not enabled yet (an admin must create the first worker key), and
while 100 keys whose groups are exactly `[{group}]` exist (revoke unused ones first; the admin route has no such
bound).

```bash
curl -X POST http://localhost:8080/api/v1/worker-groups/model-router/keys \
  -H "Authorization: $TOKEN" -H "Content-Type: application/json" \
  -d '{"label":"gpu-node-07","expires_at":"2027-06-30T00:00:00Z"}'
```

#### `DELETE /api/v1/worker-groups/{group}/keys/{id}`

Revoke (delete) a key whose groups are exactly `[{group}]`; `404` when the key does not exist or has any other
groups. A task already running with it is not stopped.

#### `GET /api/v1/worker-groups/{group}/workers`

The workers of `{group}` (worker group `{group}`, an empty stored group counting as `default`, whatever key they
registered with), offline ones included, sorted by name: `{"total": N, "workers": [...]}`. Each entry is a summary,
not the full worker record:

```json
{"id": "wrk_abc123", "name": "gpu-node-07", "hostname": "gpu-node-07.example.com", "peer_addr": "192.0.2.17",
 "state": "online", "last_seen": "2026-11-25T10:00:00Z", "registered_at": "2026-11-20T08:00:00Z",
 "version": "abc1234", "runtime": "apptainer", "gpu_enabled": true, "current_task": "task_456", "key_id": "wk_1f2e..."}
```

`peer_addr` is the [peer address](#worker-peer-address) (the proxy's behind a reverse proxy). `key_id` is the id of
the key the worker registered with when that key's groups are exactly `[{group}]`, `"other"` for any other key, and
`""` for a worker bound to no key (registered while worker authentication was off).

#### `DELETE /api/v1/worker-groups/{group}/workers/{id}`

Remove a worker of `{group}` that is offline and has sent no heartbeat for 3 x the worker timeout (90 s), requeueing
any RUNNING task still attributed to it (see [Offline workers and removing them](#offline-workers-and-removing-them)).
Answers `{"id": "...", "removed": true}`; `404` when there is no such worker in `{group}`; `409` (`CONFLICT`) when the
worker exists but is online, draining, or silent for less than 90 s (the message says which). Logs one INFO line
`worker removed` with the actor, the worker id and the group.

#### `DELETE /api/v1/admin/workers/{id}`

Server admins only: the same removal for a worker of any group (`404` when there is no such worker, `409` as above).

#### `POST /api/v1/admin/submissions/{id}/verify-outputs`

Download every `ws://` output of a delivered (or `upload_failed`) submission,
including sub-workflow children, and compare it to the SHA-1 checksum and size
the worker recorded before upload. Read-only; acts with the submission's stored
token. Answers `503` when Workspace staging is not available and `409` when the
submission is not `delivered`/`upload_failed`, not terminal, or its stored
token is missing or expired.

```bash
curl -X POST http://localhost:8080/api/v1/admin/submissions/sub_abc/verify-outputs \
  -H "Authorization: $ADMIN_TOKEN"
```

#### `POST /api/v1/admin/submissions/{id}/redeliver`

Re-upload every output that fails verification from its local original,
matched by checksum+size among the submission's task outputs and read only
from under `--redeliver-source-dirs`; then re-verify, rewrite the output
manifest, and mark the submission `delivered` (restoring `COMPLETED` for an
`OUTPUT_STAGING_FAILED` failure) once every output verifies. `?dry_run=true`
reports the plan without changing anything. One re-delivery per submission at
a time (`409`); writes are compare-and-set (`409` on a concurrent change).

```bash
curl -X POST "http://localhost:8080/api/v1/admin/submissions/sub_abc/redeliver?dry_run=true" \
  -H "Authorization: $ADMIN_TOKEN"
```

Request/response details: [API_GUIDE.md §10](../API_GUIDE.md#10-admin-verify-and-re-deliver-workspace-outputs).
CLI: `gowe admin verify-outputs`, `gowe admin redeliver`.

## Graceful Shutdown

The server handles `SIGINT` and `SIGTERM` signals:

1. Stops accepting new requests
2. Waits for the scheduler to complete current tick
3. Drains in-flight HTTP requests (5 second timeout)
4. Closes database connection

## Tutorial: Running Your First Workflow

### 1. Start the server

```bash
gowe-server --debug
```

### 2. Create a simple workflow

Create `hello.cwl`:

```yaml
cwlVersion: v1.2
class: CommandLineTool
baseCommand: echo
inputs:
  message:
    type: string
    inputBinding:
      position: 1
outputs:
  output:
    type: stdout
stdout: output.txt
```

### 3. Register the workflow

```bash
curl -X POST http://localhost:8080/api/v1/workflows/ \
  -H "Content-Type: application/json" \
  -d '{
    "name": "hello-world",
    "cwl": "cwlVersion: v1.2\nclass: CommandLineTool\nbaseCommand: echo\ninputs:\n  message:\n    type: string\n    inputBinding:\n      position: 1\noutputs:\n  output:\n    type: stdout\nstdout: output.txt"
  }'
```

Response:

```json
{
  "status": "success",
  "data": {
    "id": "wf_abc123",
    "name": "hello-world",
    "step_count": 1
  }
}
```

### 4. Submit a run

```bash
curl -X POST http://localhost:8080/api/v1/submissions/ \
  -H "Content-Type: application/json" \
  -d '{
    "workflow_id": "wf_abc123",
    "inputs": {"message": "Hello, GoWe!"}
  }'
```

### 5. Monitor progress

```bash
# Check submission status
curl http://localhost:8080/api/v1/submissions/sub_xyz789/

# View task logs when complete
curl http://localhost:8080/api/v1/submissions/sub_xyz789/tasks/task_001/logs
```

## Troubleshooting

### Server won't start

```
open database: unable to open database file
```

Ensure the parent directory exists and is writable:

```bash
mkdir -p ~/.gowe
chmod 755 ~/.gowe
```

### BV-BRC executor not registered

```
bvbrc executor not registered (no token)
```

Set your BV-BRC token:

```bash
export BVBRC_TOKEN="un=user@patricbrc.org|tokenid=...|expiry=...|sig=..."
gowe-server
```

Or use the CLI to save it:

```bash
gowe login --token "..."
```

### Port already in use

```
listen tcp :8080: bind: address already in use
```

Use a different port:

```bash
gowe-server --addr :9090
```
