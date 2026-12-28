# Production Deployment — coconut

GoWe production setup on `coconut`, an 8x NVIDIA H200 NVL workstation.

## Machine Specs

| Resource | Value |
|----------|-------|
| Hostname | `coconut` |
| CPUs | 384 cores |
| Memory | 1.5 TiB |
| GPUs | 8x NVIDIA H200 NVL (143 GB each) |
| OS | Ubuntu, kernel 6.8.0-94-generic |
| Container runtime | Apptainer 1.4.5 |
| Go | Not natively installed; compiled via `apptainer exec docker://golang:1.24` |

## Directory Layout

```
/scout/
├── Experiments/GoWe/          # Source code + binaries
│   ├── bin/                   # Compiled binaries (symlinked to versioned builds)
│   └── scripts/               # Start/stop/conformance scripts
├── containers/                # SIF container images
│   ├── folding_prod.sif       # Production protein folding tools
│   ├── folding_compare_prod.sif
│   ├── alphafold.sif
│   ├── boltz.sif
│   ├── chai.sif
│   ├── esmfold.sif
│   ├── hmmer.sif
│   ├── mmseqs2.sif
│   └── python.sif
└── wf/                        # Production runtime data
    ├── gowe/
    │   ├── gowe.db            # SQLite database (WAL mode)
    │   ├── logs/              # Server and worker logs
    │   ├── pids/              # PID files for start/stop scripts
    │   ├── uploads/           # File upload storage (local backend)
    │   ├── workdir/           # Per-worker working directories
    │   │   ├── cpu-worker-1/      # task dirs are deleted after SUCCESS (see --keep-task-dirs)
    │   │   ├── worker-1/
    │   │   └── ragstack-oa-1/
    │   ├── secrets.env        # HuggingFace tokens (mode 600)
    │   └── token.key          # Token-encryption key (--token-key-file, mode 600)
    └── data/                  # Staged output files (also the --redeliver-source-dirs allowlist)

/local_databases/              # Pre-staged reference datasets
├── alphafold/                 # AlphaFold model weights + databases
├── boltz/                     # Boltz model weights
└── chai/                      # Chai model weights
```

## Starting the Server

### Quick Start

```bash
cd /scout/Experiments/GoWe
./scripts/start-server.sh
```

This starts 1 server + 2 workers with default settings.

### Configuration

The start script reads environment variables (all have defaults):

| Variable | Default | Description |
|----------|---------|-------------|
| `GOWE_PORT` | `8091` | Server listen port |
| `BASE_DIR` | `/scout/wf` | Root for database, logs, uploads, workdirs |
| `IMAGE_DIR` | `/scout/containers` | SIF image directory |
| `PRE_STAGE_DIR` | `/local_databases` | Pre-staged reference data |
| `NUM_WORKERS` | `2` | Number of workers to start |
| `LOG_LEVEL` | `info` | Log level (debug, info, warn, error) |
| `ADMINS` | `awilke,awilke@bvbrc,olson,olson@bvbrc` | Admin usernames |

Example with overrides:

```bash
NUM_WORKERS=4 LOG_LEVEL=debug ./scripts/start-server.sh
```

### What the Start Script Does

1. Creates required directories under `$BASE_DIR/gowe/`
2. Starts `gowe-server` on port `$GOWE_PORT` with:
   - `--default-executor worker` (routes all work through workers)
   - `--allow-anonymous` with executors `local,docker,worker,container`
   - `--scheduler-poll 100ms`
   - `--upload-backend local` with uploads in `$BASE_DIR/gowe/uploads`
   - `--workspace-staging server` (server-side ws:// staging)
3. Waits for health check to pass
4. Starts `$NUM_WORKERS` workers, each with:
   - `--runtime apptainer`
   - `--gpu --gpu-id $i` (GPU IDs start at 1; GPU 0 is reserved)
   - `--image-dir /scout/containers`
   - `--pre-stage-dir /local_databases`
   - `--workspace-stager` enabled
   - `--stage-out file:///scout/wf/data`
   - `--poll 500ms`
5. Writes PIDs to `$BASE_DIR/gowe/pids/`
6. Logs to `$BASE_DIR/gowe/logs/`

### Apptainer resource limits (`--apptainer-cgroups`)

A task's `runtime.cores` / `runtime.ram` become Apptainer `--cpus` / `--memory` limits when the
host can enforce them. With the default `--apptainer-cgroups=auto` the worker checks which cgroup v2
controllers Apptainer can use: all controllers at the cgroup root when running as root, otherwise
those delegated to the user's systemd manager, `user@<uid>.service/cgroup.controllers`. Rootless
Apptainer creates its scopes under that service even when the worker itself runs in an ssh
`session-N.scope`. Check a host with
`cat /sys/fs/cgroup/user.slice/user-$(id -u).slice/user@$(id -u).service/cgroup.controllers`.
A missing controller skips only its flag and logs one WARN at startup, e.g.
`cpu limit not enforced: cpu controller not delegated to …`; tools still receive the core count
through `runtime.cores` (for example `--cpu $(runtime.cores)`).

Many distros delegate only `memory pids` to user services. To enforce CPU limits for rootless
workers, an admin adds `Delegate=cpu cpuset io memory pids` to a `user@.service` drop-in. Use
`--apptainer-cgroups=on` to force both flags, or `off` to never pass them. Hosts without a unified
cgroup v2 hierarchy (v1 or hybrid) get no limits. With `systemd cgroups = no` in `apptainer.conf`,
rootless limits fail regardless of delegation.

## Server-side Workspace Pre-staging (`--workspace-staging server`)

With `--workspace-staging server` (the production default via `start-server.sh`), the
scheduler downloads every `ws://` input for a PENDING submission to a per-submission
directory and rewrites the input to `file://` before the submission dispatches. This
exists because workers dispatched a task never get the submitter's BV-BRC credential to
stage `ws://` inputs themselves in this mode — `addUserToken` only embeds it when
server-side staging is *not* configured (pure passthrough deployments, no
`--workspace-staging` flag).

**Fail-fast on pre-stage failure (#267).** If a `ws://` input cannot be staged (bad path,
expired token, an unreachable Workspace service, or a workspace object the BV-BRC
Workspace API cannot serve — see below), the scheduler retries for up to 10 consecutive
scheduler ticks before giving up. Once it gives up, the submission is marked `FAILED` with
`error.code = "PRESTAGE_FAILED"`, naming the exact `ws://` path that failed and the
underlying Workspace error in `error.context`. No task is ever created for a submission
whose pre-staging fails or is still in progress — dispatch is deferred until pre-staging
either completes or fails outright. This replaces the pre-#267 behavior, which silently
left the input as `ws://` and dispatched the submission anyway; since workers never have
the credential to resolve it themselves in this mode, that always failed downstream with a
confusing, worker-side "unsupported scheme" or authentication error instead of the true
cause.

**Retrying a `PRESTAGE_FAILED` submission** (`PUT /submissions/{id}/retry`) resets the
pre-stage markers and error and routes the submission back through `PENDING` (not directly
to `RUNNING`) so pre-staging runs again — e.g. after fixing the underlying file or renaming
it. A submission that failed for an ordinary (non-pre-stage) reason, with inputs already
fully staged to `file://`, retries exactly as before (straight to `RUNNING`).

**Non-ASCII workspace paths are rejected at submission time.** A production incident
(`sub_b189807d`) hit a BV-BRC Workspace service bug where a path containing U+2010 (a
non-ASCII hyphen) made `Workspace.get_download_url` fail with `[-32603] Can't escape
\x{2010}, try uri_escape_utf8() instead`. `POST /submissions` now rejects any `ws://`
location (in an input, or `output_destination`) whose path contains a character above
U+007F, with a 400 `VALIDATION_ERROR` naming the input (or `output_destination`), the
offending code point, and the file's basename — before it ever reaches pre-staging. Valid
ASCII workspace path characters (`#`, `%`, `?`) are never rejected; only non-ASCII code
points are.

## Stopping the Server

```bash
./scripts/stop-server.sh
```

Sends SIGTERM to the workers first, waits 2 seconds, then stops the server. Force-kills with SIGKILL what is still running 10 seconds later (`TIMEOUT`).

**Stopping a worker does not let it finish its current task.** The worker cancels its running tasks, their tools are terminated, and the server requeues the tasks: they start again from the beginning. Drain the workers first, see [Upgrading workers without losing work](#upgrading-workers-without-losing-work).

## Health Check

```bash
curl -s http://localhost:8091/api/v1/health | python3 -m json.tool
```

Without credentials it returns only `status` and `version`. With a token
(`-H "Authorization: $TOKEN"`) it also returns executor availability, worker
summary (online/offline counts, runtimes, groups), uptime and the
token-blessing mode.

## Metrics

`gowe-server` can expose Prometheus metrics on a **second, unauthenticated HTTP listener** — separate from the main API/UI server, with no auth middleware, no request logging, and no route other than `/metrics`. It is off by default.

```bash
gowe-server ... --metrics-addr localhost:9090
```

| Flag | Default | Description |
|------|---------|-------------|
| `--metrics-addr` | `""` | Listen address for the metrics-only server. Empty disables metrics entirely (no registry is even constructed, so instrumentation is a true no-op). |
| `--metrics-workflow-label` | `true` | Include the workflow name as a label. Set `false` on a shared/multi-tenant server if workflow names themselves are sensitive — every observation collapses to `workflow="_all"`. |
| `--metrics-label-cap` | `200` | Cap on distinct values tracked per user-authored label (`workflow`, `step`); values beyond the cap collapse into `_other` so an unbounded set of workflow/step names can never blow up cardinality on a shared server. |

**Bind guidance:** because this endpoint has no authentication of its own, bind `--metrics-addr` to `localhost` or a private/internal interface — never to a publicly routable address — and let your Prometheus server (or a reverse proxy in front of it) reach it over a private network, an SSH tunnel, or a scrape-side sidecar. Do **not** put `--metrics-addr` on the same address as `--addr`; they are intentionally two separate `http.Server`s so a metrics scrape can never touch the authenticated API surface (and vice versa).

If the metrics listener fails to bind (e.g. `--metrics-addr` already in use), `gowe-server` logs the error and continues running with metrics disabled — the main API/UI server is never taken down by a metrics-port conflict.

**Prometheus scrape config example:**

```yaml
scrape_configs:
  - job_name: gowe-server
    static_configs:
      - targets: ["localhost:9090"]
```

Metrics cover task queue/run/staging durations, submission wall time, per-tick scheduler phase durations, retry/failure/skip counters, and live gauges for task/submission/worker counts and per-group queue depth. See `SPECIFICATION.md` §12 for the full metric catalog.

## TLS & Secure Cookies

The server transmits provider tokens (BV-BRC) and session cookies, so production traffic **must** be encrypted. There are two supported deployment modes.

Session-cookie hardening is tied to the transport: the `Secure` attribute (which stops browsers from ever sending the cookie over plain HTTP) is set automatically when the server knows the connection is HTTPS. The relevant flags:

| Flag | Effect |
|------|--------|
| `--tls-cert <path>` / `--tls-key <path>` | Terminate TLS in-process (native HTTPS). Both required together. Implies `--secure-cookies`. |
| `--secure-cookies` | Always mark session cookies `Secure`. Use when a trusted upstream proxy always terminates TLS. |
| `--behind-proxy` | Trust the `X-Forwarded-Proto` header to mark cookies `Secure` per-request. Enable **only** behind a trusted reverse proxy — a direct client can otherwise spoof the header. |

### Mode 1 — Native TLS (server terminates HTTPS)

The server terminates TLS itself. No external proxy is required.

```bash
gowe-server \
  --addr :8443 \
  --tls-cert /etc/gowe/tls/fullchain.pem \
  --tls-key  /etc/gowe/tls/privkey.pem \
  ...
```

- The server calls `ListenAndServeTLS`; only HTTPS is accepted on `--addr`.
- `--secure-cookies` is implied automatically, so session cookies are marked `Secure`.
- If only one of `--tls-cert` / `--tls-key` is supplied, the server refuses to start.

Use a real certificate in production (e.g. Let's Encrypt / your org CA). Self-signed certs are fine for internal testing but browsers and API clients will warn.

### Mode 2 — External TLS terminator (reverse proxy)

The server serves plain HTTP on a loopback/private interface and a proxy (nginx, Caddy, an ingress controller, a load balancer) terminates TLS and forwards requests. The proxy **must** set `X-Forwarded-Proto: https` on forwarded requests.

```bash
gowe-server \
  --addr 127.0.0.1:8091 \
  --behind-proxy \
  ...
```

With `--behind-proxy`, cookies are marked `Secure` for any request the proxy tags as HTTPS via `X-Forwarded-Proto`. If your proxy always terminates TLS for every client, you can instead use `--secure-cookies` to force `Secure` unconditionally.

Example nginx snippet:

```nginx
location / {
    proxy_pass http://127.0.0.1:8091;
    proxy_set_header Host              $host;
    proxy_set_header X-Real-IP         $remote_addr;
    proxy_set_header X-Forwarded-For   $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;  # required for Secure cookies
}
```

> **Warning:** Only enable `--behind-proxy` when a proxy you control actually sits in front of the server and overwrites `X-Forwarded-Proto`. If the server is directly reachable, a client can send a forged `X-Forwarded-Proto: https` header. Do not combine `--behind-proxy` with a directly-exposed listener.

Running with `--secure-cookies` but neither native TLS nor `--behind-proxy` logs a warning: browsers will refuse to send `Secure` cookies over plain HTTP, breaking login.

## Provider Token Verification

`gowe-server` cryptographically verifies inbound BV-BRC provider token signatures (RSA
PKCS#1 v1.5 over SHA-1) against a hard-pinned set of issuer keys before trusting the
identity a token claims. This is **on by default**.

**Pinned issuers.** Only a token whose `SigningSubject` field matches one of these four
canonical BV-BRC key-server URLs is ever checked — the issuer is never taken from the
token itself:

- `https://user.patricbrc.org/public_key`
- `https://user.bv-brc.org/public_key`
- `https://user.alpha.patricbrc.org/public_key`
- `https://user.beta.patricbrc.org/public_key`

The verifying key for each is fetched over HTTPS, cached for 24h, and refetched (rate
limited to once per minute per issuer) on a signature failure to accommodate key
rotation.

**Key-server outage semantics.** If a pinned key server is unreachable and no cached key
is available, requests using that issuer fail with `503` (`UNAVAILABLE`) rather than
`401` — this is a dependency outage, not a rejected credential, and is meant to be
distinguishable from mass credential failure in monitoring. If a cached key exists but
has passed its TTL and a refetch fails, the server logs a warning and verifies against
the stale cached key rather than failing requests — a transient outage during the
refetch window does not itself cause an outage of authentication.

**Air-gapped / dev escape hatch.** Deployments with no outbound access to the BV-BRC key
servers can disable verification:

```bash
gowe-server ... --insecure-skip-token-verify
```

This restores the previous behavior of trusting a token's `un=` field as claimed, with
no signature check. Use only where the deployment cannot reach the pinned key servers,
or for local/testing purposes.

**Local denylist.** `--auth-denylist <file>` rejects specific usernames or provider
token IDs immediately, independent of token expiry — useful for revoking access to a
compromised account or token before its natural expiry:

```bash
gowe-server ... --auth-denylist /scout/wf/gowe/auth-denylist.txt
```

File format, one entry per line (`#` comments and blank lines ignored):

```
# Compromised account, revoked ahead of expiry
user:alice@patricbrc.org
tokenid:11111111-1111-1111-1111-111111111111
```

The denylist is checked after identity is established and applies whether or not the
token's signature was verified. The web UI applies it too: at login, and on every request of
an existing session, which is deleted when its user or token is denylisted.

**MG-RAST gating.** The `X-MG-RAST-Token` header establishes identity with no signature
check (MG-RAST does not currently offer a verifiable token format). When provider token
verification is enabled (the default), that header is rejected with `401` unless
explicitly re-enabled:

```bash
gowe-server ... --allow-unverified-mgrast
```

**Known limits, by design of the token format:**

- **No revocation before expiry**, beyond the local `--auth-denylist`. BV-BRC tokens
  carry no introspection or revocation endpoint; a compromised token remains valid at
  the platform level until it expires unless you add it to the denylist.
- **No audience claim.** A BV-BRC token is not scoped to GoWe specifically — the same
  token is equally valid at any BV-BRC-integrated service. Verification here confirms
  the token was issued by a pinned BV-BRC issuer and is unmodified, not that it was
  issued for use with this server.

## Browser Clients & CORS

`/api/v1` accepts a bearer token via `Authorization`. GoWe's own web UI (mounted at `/`) is
server-rendered and same-origin, so it never needs CORS — this section is only about a
**separate** browser-based client (a standalone SPA, a third-party dashboard, etc.) that talks
to `/api/v1` directly.

**The intended story: a same-origin reverse proxy.** Never ship a bearer token to a browser.
The token must live server-side; the browser calls the proxy's own origin, and the proxy
injects `Authorization` (or the session mechanism of your choice) before forwarding to
`gowe-server`. From the browser's point of view the API is same-origin, so no CORS
configuration is needed at all — this is the deployment shape to prefer, and the one GoWe's
own UI already follows. It also means a captured request/response body from the browser side
never contains the token.

**`--cors-origins` exists for deliberate cross-origin deployments, and is off by default.**
Sometimes a same-origin proxy genuinely isn't practical (e.g. a client hosted on a different
domain than the API, with its own separate auth flow that already keeps the token out of
client-side JS via other means). For that case:

```bash
gowe-server ... --cors-origins https://app.example.com,https://staging.example.com
```

- Comma-separated **exact** origins (scheme + host + port); no wildcards, no suffix matching.
- Empty (the default) disables CORS entirely: `/api/v1` emits no `Access-Control-*` headers,
  and `OPTIONS` on any API route 405s — exactly as it always has.
- When set, only listed origins get `Access-Control-Allow-Origin` (echoed verbatim, never `*`
  — a token-bearing API cannot safely pair a wildcard origin with `Authorization`) plus
  `Vary: Origin` on normal responses, and a full `OPTIONS` preflight response (204,
  `Access-Control-Allow-Methods`, `Access-Control-Allow-Headers: Authorization, Content-Type`,
  `Access-Control-Max-Age`) for preflighted requests. Unlisted origins receive no CORS headers
  at all and behave exactly like the disabled case.
- Scoped to `/api/v1` only — the web UI and `/metrics` (a separate, unauthenticated listener;
  see [Metrics](#metrics) above) are untouched either way.

Treat `--cors-origins` the same way you'd treat any other widening of the API's reachable
surface: only list origins you control, and prefer the reverse-proxy story above whenever it's
an option.

## Secrets

Worker secrets live in `/scout/wf/gowe/secrets.env` (mode `600`, never committed):

```
# HuggingFace Hub authentication
HUGGING_FACE_HUB_TOKEN=<token>
HF_TOKEN=<token>
```

Workers load these via `--secret-file`. Secret values are injected into containers at runtime and never sent to the server, stored in task data, or exposed in API responses or logs.

### Provider-token encryption at rest

The server encrypts each submitter's BV-BRC/MG-RAST token before persisting it (in
`submissions.user_token` and any bearer credential inside `tasks.runtime_hints`), using
AES-256-GCM under a server-held key. Configure the key with **one** of:

- `GOWE_TOKEN_KEY` — a 32-byte key, base64 or hex encoded, in the server's environment.
- `--token-key-file <path>` — a file (mode `600`) whose contents are the encoded key; takes
  precedence over the env var.

Generate a key:

```bash
openssl rand -base64 32   # 32-byte AES-256 key
```

Behavior:

- **Key set** → tokens are encrypted at rest; any legacy plaintext rows are re-encrypted on
  startup. Decrypted values live only in memory on the delegated-execution path and are never
  logged.
- **No key** → the server **fails closed**: submissions that carry a delegated provider token
  are rejected at persistence time, and so are web UI logins (the session holds the user's
  token). Pass `--allow-plaintext-tokens` only for local/dev or a
  staged migration; it stores tokens unencrypted (a startup warning is logged).

Rotating the key requires decrypting with the old key and re-encrypting with the new one;
there is no in-place multi-key support yet, so rotate during a maintenance window.

### Submission-time secrets (#260)

Distinct from the worker-level `--secret`/`--secret-file` env vars above (which every container
that worker runs receives, regardless of submitter) and from the provider-token encryption above
(which protects the submitter's *BV-BRC identity*): a submission may also carry its own
application secrets — `secrets: {"NAME": "value"}` on `POST /api/v1/submissions` — scoped to that
one submission and delivered only to steps that opt in (`gowe:Execution.secret_env`/
`inject_secrets`, or a `cwltool:Secrets`-declared workflow input). Full lifecycle, delivery
scoping, and the `cwltool:Secrets` extension: [`docs/cwl-hints.md`](cwl-hints.md) and
[`docs/security/authentication.md`](security/authentication.md#8-submission-time-secrets-260).

**`--secrets-retention <policy>`** sets the server-wide default automatic-purge policy for
submission secret *values* once a submission is terminal (`secret_names` is always kept for
auditability):

```bash
gowe-server ... --secrets-retention ttl:720h    # default: purge 30 days after terminal
```

| Policy | Behavior |
|---|---|
| `keep` | never purged automatically (reproducible-debugging tenants can request this per submission) |
| `ttl:<duration>` | purged `<duration>` after the submission reaches a terminal state — **default: `ttl:720h`** |
| `on_success` | purged on COMPLETED only; kept on FAILED/CANCELLED so a retry still has them |
| `on_terminal` | purged as soon as the submission reaches any terminal state |

A submission's own `secrets_retention` in the create request overrides this default; an operator
never needs a per-tenant table for it (GoWe sees submitters, not tenants). The scheduler's
retention sweep runs at most once per minute regardless of `--scheduler-poll`. Manual purge at any
time: `DELETE /api/v1/submissions/{id}/secrets`.

Uses the same `GOWE_TOKEN_KEY`/`--token-key-file` encryption key as provider tokens above — no
separate key to manage. With no key configured, a submission carrying `secrets` is refused
(fail-closed) unless `--allow-plaintext-tokens`, exactly like a delegated provider token.


### Input type validation (`--input-validation`)

**`--input-validation warn|enforce|off`** (env `GOWE_INPUT_VALIDATION`, flag wins; default
`warn`) controls how the server treats input values that do not match their declared CWL
type (#273). The server stamps the mode into every task, so workers follow it without a flag
of their own; a task with no mode (created by an older server) behaves as `warn`.

- `warn`: accept, return `warnings` on the create response, log the input ids (never values)
  and count `gowe_input_validation_failures_total{workflow,input,mode}`.
- `enforce`: reject submissions with `400`; a type mismatch detected just before a tool runs
  fails that task once, without retries.
- `off`: skip the new checks; the existing required/null checks still apply.

Rollout: run `warn` first and watch the counter. Before switching, replay stored submissions
against the new rules with the read-only report tool, on a **copy** of the database (it refuses
to open the live file):

```bash
cp /scout/wf/gowe/gowe.db /tmp/gowe-copy.db
go run ./cmd/validate-replay --db /tmp/gowe-copy.db
```

Switch to `enforce` once real traffic shows no warnings. `cwl-runner` enforces by default;
`--no-input-validation` turns it off.

## GPU Assignment

GPU 0 is reserved for interactive/other use. The start script assigns workers to GPUs starting at index 1:

| Worker | GPU ID | Device |
|--------|--------|--------|
| worker-1 | 1 | H200 NVL |
| worker-2 | 2 | H200 NVL |
| worker-3 | 3 | H200 NVL |
| ... | ... | ... |

Up to 7 GPU workers can run simultaneously (GPUs 1-7).

## Deploying a Release

Production runs **tagged releases**, not local builds. Each `vX.Y.Z` tag is built by
GoReleaser into per-binary archives named `<binary>_<X.Y.Z>_linux_amd64.tar.gz` (plus
`checksums.txt`) on the [GitHub release](https://github.com/wilke/GoWe/releases). Binaries
live in `bin/` as `<name>-vX.Y.Z`; the unversioned names (`gowe`, `gowe-server`,
`gowe-worker`, `cwl-runner`) are symlinks, so rolling back is repointing four links.

```bash
cd /scout/Experiments/GoWe
VER=0.15.0

# 1. Download the linux_amd64 archives and install them as versioned binaries
mkdir -p /tmp/gowe-release-$VER && cd /tmp/gowe-release-$VER
gh release download v$VER --repo wilke/GoWe --pattern '*_linux_amd64.tar.gz' --pattern checksums.txt
sha256sum -c --ignore-missing checksums.txt
for b in gowe gowe-server gowe-worker cwl-runner; do
  tar -xzf "${b}_${VER}_linux_amd64.tar.gz" "$b"
  install -m 755 "$b" /scout/Experiments/GoWe/bin/${b}-v$VER
done

# 2. Repoint the symlinks
cd /scout/Experiments/GoWe/bin
for b in gowe gowe-server gowe-worker cwl-runner; do ln -sfn "${b}-v$VER" "$b"; done
ls -l gowe gowe-server gowe-worker cwl-runner

# 3. Restart the server first, then the workers
cd /scout/Experiments/GoWe
SERVER_PID=$(pgrep -f "gowe-server --addr :8091")
tr '\0' ' ' < /proc/$SERVER_PID/cmdline > /tmp/server_cmdline   # keep the exact flags
kill -TERM $SERVER_PID && sleep 3
nohup $(cat /tmp/server_cmdline) > /scout/wf/gowe/logs/server-v$VER.log 2>&1 &
until curl -sf http://localhost:8091/api/v1/health > /dev/null; do sleep 1; done
# then drain each worker group (see "Upgrading workers without losing work" below), SIGTERM its
# workers (a running task is killed and starts again from the beginning) and relaunch each with its
# previous cmdline — capture it from /proc the same way; per-worker flags are in docs/STATUS.md

# 4. Verify: every worker registers with the new version
curl -s http://localhost:8091/api/v1/workers | python3 -c \
  "import sys,json; [print(w['name'], w['state'], w.get('version')) for w in json.load(sys.stdin)['data']]"
```

Restart the server before the workers: the server owns the schema migrations and the API
surface. A restarted worker re-registers on start; any task it was running is requeued by
the server (it no longer appears in the worker's heartbeat) and re-dispatched from scratch.

### Upgrading workers without losing work

Pause the group, wait until none of its batch tasks runs, replace the workers, resume. Server admins only.

```bash
G=default
gowe admin queue pause --group $G --wait      # returns when no batch task of the group runs
# stop the group's workers (SIGTERM), start them again with the new binary
curl -s -H "Authorization: $TOKEN" http://localhost:8091/api/v1/fleet   # are they online?
gowe admin queue resume --group $G
gowe admin queue status                       # nothing left paused
```

- Pause the group, not each worker: only a server or group pause keeps waiting steps and tasks from being failed
  while no worker is online.
- Start the workers first, then resume. The resume is refused while no worker of the group, or no batch worker on the
  whole server, is online: waiting steps with a container image would otherwise run on the default executor or fail at
  once. Use `--force` only when that is what you want.
- The wait is as long as the longest running task. With `--timeout` the command gives up after that time; the pause
  stays.
- Service workers (`--service-mode --keep-services`) need no drain: their services run on during the restart and are
  taken up again, also while the queue is paused.
- For the whole server leave out `--group`. To keep new work out as well, run `gowe admin queue pause --submissions`,
  and `gowe admin queue resume --submissions` afterwards.
- A server restart does not need a drain: tools keep running and the pauses are kept. The result of a task that ends
  while the server is down is sent again until the server is back, for up to 10 min (worker flag
  `--report-retry-window`); after a longer outage the task runs again. During its first 30 s the server marks no
  worker offline and requeues none of their tasks for a missed heartbeat. Do not stop workers while the server is
  down: a result still waiting to be reported is then lost. Workers older than this version give up after about 1.5 s;
  drain the queue first while any are in use.
- Tasks of the BV-BRC and server-side executors are not paused. `gowe admin queue status` shows how many run.

### Server flags added in 0.15.0

| Flag | Purpose |
|------|---------|
| `--redeliver-source-dirs <dir>[,<dir>]` | Allowlist of local directories the admin re-delivery endpoint may read staged originals from — the shared stage-out directory (`/scout/wf/data` here). Without it `redeliver` refuses every local re-upload. The live server passes it; `scripts/start-server.sh` does not yet. |
| `--workspace-url` | Now also configures the web UI's workspace browser/uploads, which run under the logged-in user's session token only (no server service-account fallback). |
| `--upload-max-size` | Now also caps web UI workspace uploads (`413` when exceeded; default 1 GB). |

### Recovering Workspace outputs delivered before 0.15.0

Every binary output post-staged to a BV-BRC Workspace by a pre-0.15.0 server is corrupt in
the stored copy (issue #172). After deploying 0.15.0 with `--redeliver-source-dirs
/scout/wf/data`, run `gowe admin verify-outputs --all --output-state delivered,upload_failed`,
then `gowe admin redeliver <id> --dry-run` and `gowe admin redeliver <id>` per affected
submission. Procedure, requirements, and limits:
[`upgrading.md`](upgrading.md#admin-recovery-of-workspace-outputs-180).

## Building Binaries (development builds)

Go is not installed natively. All builds run through Apptainer. Dev builds are for testing
against a scratch database; production is deployed from releases (above).

```bash
# Build all binaries with version tags
mkdir -p /tmp/gomod && apptainer exec --bind /tmp/gomod:/go docker://golang:1.24 bash -c "make dev"

# Update symlinks to the new build
DEV_TAG=$(ls -t bin/gowe-server-* | head -1 | sed 's|bin/gowe-server-||')
cd bin
ln -sf gowe-server-$DEV_TAG gowe-server
ln -sf gowe-$DEV_TAG gowe
ln -sf gowe-worker-$DEV_TAG gowe-worker
ln -sf cwl-runner-$DEV_TAG cwl-runner
```

Or use the `make build` target which produces unversioned binaries directly:

```bash
mkdir -p /tmp/gomod && apptainer exec --bind /tmp/gomod:/go docker://golang:1.24 bash -c "make build"
```

## Log Locations

| Log | Path |
|-----|------|
| Server | `/scout/wf/gowe/logs/server.log` |
| Worker N | `/scout/wf/gowe/logs/worker-N.log` |

For debug-level logging, set `LOG_LEVEL=debug` before starting.

## Database

SQLite in WAL mode at `/scout/wf/gowe/gowe.db`. Single-writer, no external database server needed. Back up by copying the file while the server is stopped, or use `.backup` via the SQLite CLI.

When the server uses PostgreSQL, back up with `pg_dump` while the server runs, for example
`pg_dump --format=custom --file=gowe-$(date +%F).dump gowe` (restore with `pg_restore`). Give `pg_dump` its password
through its own 0600 `~/.pgpass`, not on the command line.

### PostgreSQL

The server can use PostgreSQL 16+ instead of SQLite: a `postgres://` URL in `--db` or in `database.url` of the
`--config` file, with the password in `database.password` of that file (mode 0600). Only one server process may use
the database. Setup, the database creation statement and the checks the server makes at start are in
[docs/tools/server.md](tools/server.md#postgresql).

To move this deployment from SQLite to PostgreSQL with its history: stop the server, copy
`/scout/wf/gowe/gowe.db` with `sqlite3 'file:/scout/wf/gowe/gowe.db?mode=ro' ".backup /path/copy.db"`, and copy that
file into the empty PostgreSQL database with [`gowe-db-copy`](tools/db-copy.md) (one transaction, verified before
commit, refuses a non-empty target). Then start the server on PostgreSQL with the same `--token-key-file`, and keep
the SQLite file as the rollback: there is no tool for the reverse direction.

## Troubleshooting

**Server won't start — port already in use:**
```bash
pgrep -af 'gowe-server'       # Find existing processes
./scripts/stop-server.sh       # Stop (running tasks start again)
```

**Worker fails to register:**
Check the worker log for connectivity issues:
```bash
tail -50 /scout/wf/gowe/logs/worker-1.log
```

**Container image not found:**
Verify the SIF image exists in `/scout/containers/` and the `--image-dir` flag is set.

**GPU not available to worker:**
```bash
nvidia-smi                     # Verify GPU visibility
apptainer exec --nv docker://nvidia/cuda:12.0-base nvidia-smi  # Test inside container
```

**Database locked:**
GoWe uses `max_open_conns=1` with WAL mode. If the database reports "locked", ensure only one server instance is running against the same `.db` file.

## Reverse-proxy mount, worker keys, and fleet status (v0.19.0+)

### Mounting the web UI under a path prefix

`--base-path /some/prefix` (or `GOWE_BASE_PATH`) lets the UI live behind a **path-preserving** reverse proxy
(nginx `proxy_pass http://backend;` with no URI part — do *not* strip the prefix, do not set `X-Forwarded-Prefix`).
The server then:

- answers **both** under the prefix and at the root, so workers, the CLI and existing API clients need no change;
- emits every UI URL, redirect and form action under the prefix, and scopes the session cookie `Path` to it
  (so it cannot leak to sibling applications on a shared gateway domain);
- redirects a bare `<prefix>` to `<prefix>/`; a lookalike such as `<prefix>foo/...` is not treated as the prefix.

Static assets are resolved relative to the **working directory** (`ui/assets`), so start the server from the
repository/deploy root (see #255). Update `ui/assets` together with the `gowe-server` binary on every upgrade: the
pages' behaviour lives in `ui/assets/js/app.js` (the Content-Security-Policy allows no inline scripts), so an old
copy leaves forms and pages of the new templates without it. Static assets are served with `Cache-Control: no-cache`,
so browsers revalidate them after an upgrade. Empty/unset `--base-path` is exactly the previous behavior.

### Worker API authentication

Without `--worker-keys`, the worker endpoints (`/api/v1/workers/*` — registration, task checkout, completion) accept
**unauthenticated** requests from anything that can reach the listener; the server logs a WARN at startup in that
state. Production deployments should configure it:

```bash
# server: a JSON file of static keys (0600). Keys can also be minted per worker via the admin API.
gowe-server ... --worker-keys /path/worker-keys.json
#   {"keys": {"<raw-key>": {"id": "prod-shared", "groups": [], "description": "..."}}}
# every worker: the key is read from a 0600 file (preferred), NEVER from argv
gowe-worker ... --worker-key-file /path/worker-key.raw
```

Key file only: `--worker-key` (argv) and `GOWE_WORKER_KEY` (environment) are refused because both are readable by
same-uid host processes (`/proc/<pid>/cmdline`, `/proc/<pid>/environ`), and tools without DockerRequirement run on the
host on every worker.

`--worker-key-file` must name a regular file with mode 0600 or stricter, located outside `--workdir`, `--image-dir`,
`--pre-stage-dir` and every `--extra-bind`/`--dataset` path (tools run as the worker uid and could read it); the
worker refuses to start otherwise.
A non-empty `--worker-key` on the command line is **refused with no override**: argv is readable by every local
process through `/proc/<pid>/cmdline`, including tool containers and `--runtime none` tools. Check a host with
`ps -eo args | grep gowe-worker` (no key must appear). `deploy/apptainer/start-worker.sh` takes
`GOWE_WORKER_KEY_FILE` / `--worker-key-file` (the key file is the only accepted source; omit it only for a keyless dev server).

### Provider-token policy flags (server)

| Flag | Meaning |
|---|---|
| `--token-blessing enforce\|dev` | Default `enforce`: a tool gets the user's token in its environment only if it requests it AND an administrator blessed its exact content (`gowe admin bless`). `dev` also grants unblessed requesting tools; loud (WARN per grant, `token_blessing:"dev"` in `/api/v1/health` for authenticated callers, UI banner, warning on submissions). Never use in production. |
| `--dev-image-dir DIR` | Dev mode only: resolves relative `.sif` image refs to compute the image digest the worker verifies; without it an unblessed grant is denied. |
| `--token-inject-groups` | Deprecated, staging-only (WARN at start): no longer injects; worker tasks get a staging credential by need. Remove it. |

Upgrade notes: unblessed token requests are refused (`400 TOOL_NOT_BLESSED`), so bless the `bvbrc-*` helper
tools before submitting `genome-analysis-pipeline`, but only AFTER every worker in the groups the blessing allows is
running 0.22 (a 0.21 worker would inject the token on the old gate: no image digest check, no `--containall --cleanenv`,
no env allow-list, no post-task scrub); otherwise restrict the blessing's `worker_groups` to groups already rolled.
At startup the server (1) clears stale credentials from terminal
task rows (raw JSON sweep, logged count) and (2) removes the token request (`inject_bvbrc_token`) from NON-terminal
rows that have no blessing id (queued by a pre-policy server), logging a WARN with the count: those tasks run
**without** the token rather than being injected unblessed. As a second layer, `CheckoutTask` never hands such a row to a
worker, and the store refuses to write one. Requeue via the retry API, not SQL (SQL bypasses credential attachment).
`--dev-image-dir` without `--token-blessing=dev` is a startup error (exit 2).

### Tool isolation defaults and their opt-outs (v0.21.x → next release)

- **Apptainer** tools run with `--containall --cleanenv`: private PID namespace (`cat /proc/1/cmdline` inside a task
  shows `appinit`, the worker command line is unreadable), private `/tmp` and `/var/tmp`, no implicit `$HOME`/cwd
  mounts, and no host environment. Everything a tool needs is still bound explicitly (`--home`, `--pwd`, `/tmp`,
  inputs, `--pre-stage-dir`/`--extra-bind`, `--nv`), and secrets keep arriving via `APPTAINERENV_*`.
  Hosts without PID/mount namespace support (some non-setuid HPC installs) can opt out of `--containall` only with
  `--apptainer-no-containall` (`--cleanenv` is kept). The worker logs a WARN and registers the label
  `apptainer_containall=false`. Run a `--nv` job after rolling a GPU worker.
- **Local / `--runtime none` tools** (and the legacy `_base_command` bare runtime) get an allow-listed environment:
  `PATH`, `LANG`, `LC_*`, `TZ`, `USER`, `LOGNAME`, `SHELL`, `TERM` (plus `NVIDIA_*`, `CUDA_*`, `LD_LIBRARY_PATH` with
  `--gpu`), then `HOME`/`TMPDIR`, `EnvVarRequirement`, `--env` and `--secret` values. A tool that relied on other
  worker environment variables must get them through `--env`/`--env-file` (or `--secret`/`--secret-file`).
  `--inherit-host-env` restores the old behavior; the worker logs a WARN and registers the label
  `inherit_host_env=true`.
- Under `--containall` the container's `/tmp` is the per-task `<taskdir>_tmp` bind, but `/var/tmp` (and `/run`, `/dev/shm`)
  are small in-memory session tmpfs mounts (about 64 MiB by default): tools that write large scratch files to
  `/var/tmp` must use `$TMPDIR`/`/tmp` instead.
- Both degraded flags show up as labels on the worker (`GET /api/v1/workers`) and as a "degraded" badge in the
  admin fleet table (`GET /api/v1/fleet` carries the same labels).
- `cwl-runner` (standalone) follows the same rule for tools run on the host: they no longer inherit the host
  environment (PYTHONPATH, conda, proxies, ...). Pass variables with `--preserve-environment NAME` (repeatable),
  `--preserve-entire-environment`, or an `EnvVarRequirement`.
- The legacy `_base_command` bare runtime sets `HOME` to the task directory and `TMPDIR` to `<taskdir>_tmp`.

- Key ids: workers are bound to the id of the key that registered them. Static keys SHOULD set `id`; otherwise the id is a 16-hex sha256 prefix of the secret, so rotating the secret of an id-less key (or adding an `id` to it) changes the key id and orphans its workers (403 on every route; workers do not re-register on 4xx) until they are restarted. `id` must be unique and not `none` (the server refuses to start otherwise).

Once keys are on, `GET /api/v1/workers` requires a worker key too and lists only that key's workers. **UIs that show fleet status must use
`GET /api/v1/fleet`** instead: user-authenticated (the normal provider token), read-only, a slim projection
(`id, name, state, group, runtime, version, gpu_enabled, last_seen, current_task` + a `summary`), no `hostname` field (worker names default to the machine's hostname and are shown).
`GET /api/v1/hosts` (per-host capacity, claimed totals, usage and GPUs; see [server.md](tools/server.md#get-apiv1hosts))
uses the same auth; its `hostnames` field is admin-only, while worker names (which default to the hostname) are
visible to every caller, as on `/fleet`.
Migrate UIs before or with enabling keys — otherwise their browser sessions receive 401 from `/workers`.
At a public gateway, additionally deny `/api/v1/workers` outright (defense in depth).

**Worker keys/groups and submission-time secrets (#260) are orthogonal controls.** A worker key
authorizes a *worker process* to pull work at all, and a group scopes *which* tasks it may pull
(`--group esmfold` / `gowe:Execution.worker_group`); neither has anything to do with *which
submission's* secrets a task carries. A secret is bound to the submission that supplied it and
delivered per-task only via that step's own `secret_env`/`inject_secrets`/`cwltool:Secrets` opt-in
— a worker with a valid key serving the right group still only ever sees the secrets of the
specific task it checks out, never another submission's, and grouping many submissions onto one
shared worker group does not widen that. See
[`docs/security/authentication.md`](security/authentication.md#8-submission-time-secrets-260).

### Grafana link

`--grafana-url` is rendered in the authenticated nav and may point at a proxied public Grafana. Grafana itself
should then run with `GF_SERVER_ROOT_URL=<public url>` and `GF_SERVER_SERVE_FROM_SUB_PATH=true` rather than
relying on proxy-side HTML rewriting.

### Nothing here is boot-persistent by default

The reference deployment launches the server and workers with `setsid nohup` from an idempotent start script and
has no systemd/cron hook; after a host reboot an operator runs the start script(s) explicitly. If unattended
recovery matters for your deployment, wrap the same invocations in a systemd unit or an `@reboot` cron entry.
