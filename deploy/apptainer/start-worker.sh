#!/usr/bin/env bash
# start-worker.sh — Start a GoWe worker on a compute node (bare metal).
#
# The worker runs directly on the host and uses Apptainer to execute
# CWL tool containers.  It stages through Shock only when GOWE_SHOCK_HOST
# (or --shock-host) is set: over https, with the credential that comes with
# each task (a submission with output_destination shock://<host>); the worker
# has no Shock token of its own.
#
# Usage:
#   ./start-worker.sh                           Start with defaults / env
#   ./start-worker.sh --name gpu-worker-0 --gpu --gpu-id 0
#   GOWE_SERVER_URL=http://head:8080 ./start-worker.sh
#
# All options can be set via environment variables (see gowe-stack.env.example)
# or via command-line flags below.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# ---------------------------------------------------------------------------
# Load environment if available
# ---------------------------------------------------------------------------
ENV_FILE="${GOWE_ENV_FILE:-$SCRIPT_DIR/gowe-stack.env}"
if [ -f "$ENV_FILE" ]; then
    # shellcheck disable=SC1090
    source "$ENV_FILE"
fi

# ---------------------------------------------------------------------------
# Defaults (from env or hard-coded)
# ---------------------------------------------------------------------------
SERVER_URL="${GOWE_SERVER_URL:-http://localhost:8080}"
WORKER_NAME="${GOWE_WORKER_NAME:-$(hostname)}"
WORKER_GROUP="${GOWE_WORKER_GROUP:-default}"
WORKDIR="${GOWE_WORKDIR:-/tmp/gowe-worker}"
RUNTIME="${GOWE_RUNTIME:-apptainer}"
POLL="${GOWE_POLL:-5s}"
STAGE_MODE="${GOWE_STAGE_MODE:-copy}"

STAGE_OUT="${GOWE_STAGE_OUT:-local}"

# No Shock host by default: Shock is used only when the operator sets one.
# https by default; GOWE_SHOCK_USE_HTTP=true (--shock-use-http) is accepted
# only for loopback IP addresses (not "localhost"), and any local process
# (a tool included: Apptainer uses host networking) that binds that port
# receives users' tokens. SHOCK_USE_HTTP (gowe-stack.env) is the server
# upload proxy's setting and does not apply to the worker.
SHOCK_HOST="${GOWE_SHOCK_HOST:-}"
SHOCK_USE_HTTP="${GOWE_SHOCK_USE_HTTP:-false}"

# SHOCK_TOKEN (gowe-stack.env) is the server upload proxy's token; the worker
# refuses a Shock token of its own, also from its environment.
if [ -n "${SHOCK_TOKEN:-}" ]; then
    echo "NOTE: SHOCK_TOKEN is not passed to the worker (it holds no Shock credential; tasks bring their own)." >&2
fi
unset SHOCK_TOKEN

GPU_ENABLED="${GOWE_GPU:-false}"
GPU_ID="${GOWE_GPU_ID:-}"

# The worker key is never passed on argv (/proc/<pid>/cmdline) or in the
# environment (/proc/<pid>/environ): the worker refuses both. A 0600 key file
# (GOWE_WORKER_KEY_FILE) is the only accepted source; leave it empty only for
# a keyless dev server (one started without --worker-keys).
WORKER_KEY_FILE="${GOWE_WORKER_KEY_FILE:-}"
DEBUG="${GOWE_DEBUG:-false}"

WORKER_BINARY="${GOWE_WORKER_BINARY:-$SCRIPT_DIR/../../bin/worker}"

# ---------------------------------------------------------------------------
# Parse CLI overrides
# ---------------------------------------------------------------------------
while [[ $# -gt 0 ]]; do
    case "$1" in
        --server)       SERVER_URL="$2";    shift ;;
        --name)         WORKER_NAME="$2";   shift ;;
        --group)        WORKER_GROUP="$2";  shift ;;
        --workdir)      WORKDIR="$2";       shift ;;
        --runtime)      RUNTIME="$2";       shift ;;
        --poll)         POLL="$2";          shift ;;
        --stage-mode)   STAGE_MODE="$2";    shift ;;
        --shock-host)   SHOCK_HOST="$2";    shift ;;
        --shock-use-http) SHOCK_USE_HTTP=true ;;
        --stage-out)    STAGE_OUT="$2";     shift ;;
        --gpu)          GPU_ENABLED=true    ;;
        --gpu-id)       GPU_ID="$2"; GPU_ENABLED=true; shift ;;
        --worker-key-file) WORKER_KEY_FILE="$2"; shift ;;
        --debug)        DEBUG=true          ;;
        --binary)       WORKER_BINARY="$2"; shift ;;
        -h|--help)
            head -17 "$0" | tail -16 | sed 's/^# \?//'
            exit 0
            ;;
        *)
            echo "Unknown option: $1" >&2
            exit 1
            ;;
    esac
    shift
done

# ---------------------------------------------------------------------------
# Pre-flight checks
# ---------------------------------------------------------------------------
if [ ! -x "$WORKER_BINARY" ]; then
    echo "ERROR: Worker binary not found at $WORKER_BINARY" >&2
    echo "  Build it with: CGO_ENABLED=0 go build -o bin/worker ./cmd/worker" >&2
    exit 1
fi

if [ "$RUNTIME" = "apptainer" ]; then
    # Load HPC module if available
    module load apptainer 2>/dev/null || true

    if ! command -v apptainer >/dev/null 2>&1; then
        echo "ERROR: apptainer not found in PATH (runtime=$RUNTIME)" >&2
        echo "  Install Apptainer or load the module: module load apptainer" >&2
        exit 1
    fi
fi

# Ensure work directory exists
mkdir -p "$WORKDIR"

# ---------------------------------------------------------------------------
# Build command
# ---------------------------------------------------------------------------
CMD=(
    "$WORKER_BINARY"
    -server     "$SERVER_URL"
    -name       "$WORKER_NAME"
    -group      "$WORKER_GROUP"
    -runtime    "$RUNTIME"
    -workdir    "$WORKDIR"
    -stage-out  "$STAGE_OUT"
    -stage-mode "$STAGE_MODE"
    -poll       "$POLL"
)

if [ -n "$SHOCK_HOST" ]; then
    CMD+=(-shock-host "$SHOCK_HOST")
    if [ "$SHOCK_USE_HTTP" = true ]; then
        CMD+=(-shock-use-http)
    fi
elif [ "$SHOCK_USE_HTTP" = true ]; then
    echo "NOTE: GOWE_SHOCK_USE_HTTP is ignored without a Shock host (GOWE_SHOCK_HOST)." >&2
fi

if [ "$GPU_ENABLED" = true ]; then
    CMD+=(-gpu)
    if [ -n "$GPU_ID" ]; then
        CMD+=(-gpu-id "$GPU_ID")
    fi
fi

if [ -n "$WORKER_KEY_FILE" ]; then
    CMD+=(-worker-key-file "$WORKER_KEY_FILE")
else
    echo "WARNING: GOWE_WORKER_KEY_FILE is empty; starting without a worker key (only works against a keyless dev server)." >&2
fi

if [ "$DEBUG" = true ]; then
    CMD+=(-debug)
fi

# ---------------------------------------------------------------------------
# Launch
# ---------------------------------------------------------------------------
echo "Starting GoWe worker..."
echo "  Server:   $SERVER_URL"
echo "  Name:     $WORKER_NAME"
echo "  Runtime:  $RUNTIME"
echo "  Workdir:  $WORKDIR"
echo "  StageOut: $STAGE_OUT"
echo "  Shock:    ${SHOCK_HOST:-none}"
if [ "$GPU_ENABLED" = true ]; then
    echo "  GPU:      enabled (id=${GPU_ID:-all})"
fi
echo ""

exec "${CMD[@]}"
