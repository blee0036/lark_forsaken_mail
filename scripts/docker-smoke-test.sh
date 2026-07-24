#!/usr/bin/env bash
#
# Docker smoke test for lark_forsaken_mail (spec task 18.11, requirement 14.2).
#
# It builds the image and runs it exactly as the README "运行（Docker）" section
# documents, then asserts the process starts "out of the box":
#
#   1. READS + parses + validates /app/config.json (the shipped config-simple.json)
#      -- i.e. it does NOT die at the config-load / "file not found" / "invalid
#      JSON" / validation stage; and
#   2. progresses PAST config + DB init INTO the credential / network validation
#      stage -- i.e. it reaches bot.Start's WebSocket connect and then fails (bad
#      placeholder credentials) or times out (no reachable network). That failure
#      -- as opposed to a config error, and with the SQLite DB created under the
#      mounted /data volume -- is the PASS condition.
#
# The placeholder credentials in config-simple.json are intentional: real Lark
# connectivity is NOT required. The container is EXPECTED to fail at the
# WebSocket/credential stage; a config/DB/io error is the only FAILURE.
#
# A CI job (e.g. .github/workflows/docker.yml) could invoke this script, but it
# is intentionally standalone and NOT wired into any workflow here.
#
# Usage:
#   scripts/docker-smoke-test.sh
#
# Overridable via environment:
#   SMOKE_IMAGE_TAG      image tag to build/run   (default: lark-forsaken-mail:smoke-test)
#   SMOKE_CONTAINER_NAME container name           (default: lark-forsaken-mail-smoke)
#   SMOKE_HOST_PORT      host port mapped to 25   (default: 25, per README)
#   SMOKE_WAIT_SECONDS   max seconds to observe   (default: 60; covers the 30s WS timeout)
#   SMOKE_POLL_INTERVAL  seconds between polls    (default: 2)
#   SMOKE_SKIP_BUILD     set to 1 to reuse an existing image (default: unset)
#
# Exit code: 0 on PASS, non-zero on FAIL / inconclusive.

set -euo pipefail

IMAGE_TAG="${SMOKE_IMAGE_TAG:-lark-forsaken-mail:smoke-test}"
CONTAINER_NAME="${SMOKE_CONTAINER_NAME:-lark-forsaken-mail-smoke}"
HOST_PORT="${SMOKE_HOST_PORT:-25}"
WAIT_SECONDS="${SMOKE_WAIT_SECONDS:-60}"
POLL_INTERVAL="${SMOKE_POLL_INTERVAL:-2}"

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"

log()  { printf '[smoke] %s\n' "$*"; }
fail() { printf '[smoke][FAIL] %s\n' "$*" >&2; exit 1; }

# --- preflight: docker binary + reachable daemon -----------------------------
if ! command -v docker >/dev/null 2>&1; then
  fail "docker not found on PATH; install Docker to run this smoke test"
fi
if ! docker info >/dev/null 2>&1; then
  fail "docker daemon not reachable; start Docker and retry"
fi

# --- temp workspace: config.json (copy of shipped sample) + data/ ------------
# mktemp keeps the repo tree clean; the README mounts $(pwd)/config.json and
# $(pwd)/data, so we cd into this dir and use $(pwd) verbatim.
TMP_DIR="$(mktemp -d 2>/dev/null || mktemp -d -t lark-smoke)"

cleanup() {
  docker rm -f "${CONTAINER_NAME}" >/dev/null 2>&1 || true
  rm -rf "${TMP_DIR}" >/dev/null 2>&1 || true
}
trap cleanup EXIT

cp "${REPO_ROOT}/config-simple.json" "${TMP_DIR}/config.json"
mkdir -p "${TMP_DIR}/data"

# --- (a) build the image from the repo root ----------------------------------
if [[ "${SMOKE_SKIP_BUILD:-}" == "1" ]]; then
  log "SMOKE_SKIP_BUILD=1: reusing existing image ${IMAGE_TAG}"
else
  log "building image ${IMAGE_TAG} from ${REPO_ROOT} ..."
  docker build -t "${IMAGE_TAG}" "${REPO_ROOT}"
fi

# Remove any stale container from a previous run so --name does not clash.
docker rm -f "${CONTAINER_NAME}" >/dev/null 2>&1 || true

# --- (b) run detached, following the README command --------------------------
log "starting container ${CONTAINER_NAME} (host port ${HOST_PORT} -> 25) ..."
cd "${TMP_DIR}"
if ! docker run -d --name "${CONTAINER_NAME}" \
      -p "${HOST_PORT}:25" \
      -v "$(pwd)/config.json:/app/config.json:ro" \
      -v "$(pwd)/data:/data" \
      "${IMAGE_TAG}" >/dev/null 2>"${TMP_DIR}/run_err.txt"; then
  fail "docker run failed (host port ${HOST_PORT} may be privileged/in use; set SMOKE_HOST_PORT to override):
$(cat "${TMP_DIR}/run_err.txt" 2>/dev/null || true)"
fi

# --- (c) observe: poll logs, stop on a decisive marker or on container exit ---
# FAIL markers: a config / DB / io startup error (image did NOT run out of the box).
config_fail_re='fatal: (load config|open database|recover interrupted broadcasts|initialize io):'
# PASS-through markers: reached the WebSocket / credential / network stage.
#   - "fatal: start lark bot"  main's wrap when bot.Start returns an error
#   - "websocket not ready before startup timeout"  the startup-timeout cause
#   - "lark: websocket"  our OnError/OnReconnecting/OnDisconnected/start-returned logs
#   - "^started:"  full startup (only with real creds+network; still means config was read)
ws_stage_re='fatal: start lark bot|websocket not ready before startup timeout|lark: websocket|^started:'

logs=""
deadline=$(( SECONDS + WAIT_SECONDS ))
while (( SECONDS < deadline )); do
  logs="$(docker logs "${CONTAINER_NAME}" 2>&1 || true)"
  if grep -Eq "${config_fail_re}" <<<"${logs}"; then break; fi
  if grep -Eq "${ws_stage_re}"     <<<"${logs}"; then break; fi
  status="$(docker inspect -f '{{.State.Status}}' "${CONTAINER_NAME}" 2>/dev/null || echo unknown)"
  if [[ "${status}" != "running" ]]; then break; fi
  sleep "${POLL_INTERVAL}"
done

# Final snapshot for both assertions and diagnostics.
logs="$(docker logs "${CONTAINER_NAME}" 2>&1 || true)"
state="$(docker inspect -f '{{.State.Status}} exit={{.State.ExitCode}}' "${CONTAINER_NAME}" 2>/dev/null || echo 'unknown')"

log "container state: ${state}"
log "----- container logs -----"
printf '%s\n' "${logs}"
log "--------------------------"

# --- (d) assert: NOT a config / DB / io stage error --------------------------
if grep -Eq "${config_fail_re}" <<<"${logs}"; then
  fail "process died at the config/DB/io stage -- the image did not run out of the box:
$(grep -E "${config_fail_re}" <<<"${logs}")"
fi

# --- assert: reached the WebSocket / credential / network stage --------------
if ! grep -Eq "${ws_stage_re}" <<<"${logs}"; then
  fail "process did not reach the WebSocket/credential stage within ${WAIT_SECONDS}s; logs above are inconclusive"
fi

# --- (e) assert: DB file created under the mounted /data volume --------------
# Proves config+DB init succeeded AND the DATA_DIR=/data volume wiring works.
if [[ ! -f "${TMP_DIR}/data/mail.db" ]]; then
  fail "expected ${TMP_DIR}/data/mail.db to be created (DATA_DIR=/data volume wiring); it was not.
Directory contents:
$(ls -la "${TMP_DIR}/data" 2>/dev/null || true)"
fi

log "PASS: /app/config.json parsed + validated; mail.db created on the /data volume (DATA_DIR wiring OK);"
log "      reached the WebSocket/credential stage on placeholder credentials (expected, non-config failure)."
exit 0
