#!/usr/bin/env bash
#
# Docker smoke test for lark_forsaken_mail
# (base spec task 18.11 / requirement 14.2; multi-app-support spec task 20.5 /
# requirements 16.8, 16.9).
#
# It builds the image and runs it as README.md「4. 启动容器」 documents (the
# same port mapping and the same two volume mounts; the image is built locally
# and run from a temp dir) -- the container config path /app/config.json and the
# image's default CMD are used verbatim and are NOT overridden (requirements
# 16.8, 16.9) -- then asserts the process starts "out of the box":
#
#   1. READS + parses + validates /app/config.json (the shipped
#      config-simple.json, which is in the MULTI-APP format: a top-level `apps`
#      array) -- i.e. it does NOT die at the config-load / "file not found" /
#      "invalid JSON" / validation stage; and
#   2. progresses PAST config + DB init + migration INTO the credential / network
#      validation stage -- i.e. it reaches Bot_Manager.StartAll, where every
#      configured App opens its own WebSocket, and then fails (bad placeholder
#      credentials) or times out (no reachable network). That failure -- as
#      opposed to a config error, and with the SQLite DB created under the mounted
#      /data volume -- is the PASS condition; and
#   3. did so PER APP: every App_ID in the config's `apps` array shows up in the
#      startup log, which is what proves the whole array was consumed rather than
#      just the first entry.
#
# The placeholder credentials in config-simple.json are intentional: real Lark
# connectivity is NOT required. The container is EXPECTED to fail at the
# WebSocket/credential stage; a config/DB/io error is the only FAILURE.
#
# A CI job (e.g. .github/workflows/docker.yml) could invoke this script, but it
# is intentionally standalone and NOT wired into any workflow here.
#
# Usage (from the repository root, with the Docker daemon running):
#   bash scripts/docker-smoke-test.sh
#
# Run it through bash: git tracks this file as mode 100644 (no executable bit),
# so invoking scripts/docker-smoke-test.sh directly needs a chmod +x first.
# README.md「4. 启动容器」→「容器 smoke test」 documents this command, what a
# pass looks like and the exit code; scripts/docker-smoke-test.ps1 is the
# PowerShell mirror (PowerShell 7.2 or later: pwsh -File ...).
#
# Overridable via environment:
#   SMOKE_IMAGE_TAG      image tag to build/run   (default: lark-forsaken-mail:smoke-test)
#   SMOKE_CONTAINER_NAME container name           (default: lark-forsaken-mail-smoke)
#   SMOKE_HOST_PORT      host port mapped to 25   (default: 25, per README)
#   SMOKE_WAIT_SECONDS   max seconds to observe   (default: 60; covers the per-App 30s WS timeout)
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
  # The image's entrypoint hands data/ to its unprivileged user (UID 10001), so
  # the host user may not be allowed to delete what the bot wrote there: empty
  # it from a throwaway root container first.
  if [[ -d "${TMP_DIR}/data" ]]; then
    docker run --rm --user 0 --entrypoint find -v "${TMP_DIR}/data:/data" "${IMAGE_TAG}" \
      /data -mindepth 1 -delete >/dev/null 2>&1 || true
  fi
  rm -rf "${TMP_DIR}" >/dev/null 2>&1 || true
}
trap cleanup EXIT

cp "${REPO_ROOT}/config-simple.json" "${TMP_DIR}/config.json"
mkdir -p "${TMP_DIR}/data"

# --- the App_IDs the container is expected to bring up -----------------------
# Read from the very file that gets mounted, so this never drifts from
# config-simple.json. `"id":` matches only the App entries' own key -- the
# credential field is `"app_id":`, whose quote placement differs. An App_ID is
# 1..64 bytes of [a-z0-9_-] (requirement 2.1), so the ids are regex-safe as-is.
APP_IDS=()
while IFS= read -r app_id; do
  [[ -n "${app_id}" ]] && APP_IDS+=("${app_id}")
done < <(grep -oE '"id"[[:space:]]*:[[:space:]]*"[^"]+"' "${TMP_DIR}/config.json" \
         | sed -E 's/^"id"[[:space:]]*:[[:space:]]*"(.*)"$/\1/')

if (( ${#APP_IDS[@]} == 0 )); then
  fail "config-simple.json declares no apps[] entries; this smoke test expects the
multi-App format (a top-level \`apps\` array with an \`id\` per App, requirement 16.9)"
fi
log "config declares ${#APP_IDS[@]} App(s): ${APP_IDS[*]}"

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
# No --entrypoint and no command override: the image's own CMD and the
# /app/config.json path are part of what is under test (requirements 16.8, 16.9).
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

# --- (c) observe -------------------------------------------------------------
# FAIL markers: a startup error BEFORE the first WebSocket opens, i.e. the image
# did NOT run out of the box. These are main.run()'s wrap strings for steps
# ①-⑨ (config, DB open, migration, orphan scan, broadcast recovery, io init,
# Bot_Manager construction, App_Registry registration).
config_fail_re='fatal: (load config|open database|migrate database|scan orphan app_ids|recover interrupted broadcasts|initialize io|build lark manager|register app runtime):'

# Positive proof that config load + DB open + migration all succeeded: step ③
# logs exactly one migration line — the Migrator's "migration committed ...
# rows_<table>=N ... duration_ms=N" (M19) or main's "migration skipped ...".
db_ready_re='migration (committed schema_version_from=[0-9]+ schema_version_to=[0-9]+( (rows|dropped)_[a-z_]+=[0-9]+)+|skipped schema_version_from=[0-9]+ schema_version_to=[0-9]+) duration_ms=[0-9]+'

# PASS-through markers: reached the per-App WebSocket / credential / network stage.
#   - "fatal: start lark manager:"                    main's wrap when StartAll returns an error
#   - "websocket not ready before startup timeout"    the per-App startup-timeout cause
#   - "fatal websocket error"                         the Manager's fan-in log
#   - "websocket start returned:" / "websocket error (non-fatal" / reconnecting /
#     disconnected                                    a Bot's own WS lifecycle logs
#   - "startup complete: apps="                       full startup (only with real creds+network;
#                                                     still means the apps array was read)
ws_stage_re='fatal: start lark manager:|websocket not ready before startup timeout|fatal websocket error|websocket start returned:|websocket error \(non-fatal|websocket (reconnecting|disconnected)|startup complete: apps='

# The full-startup marker doubles as a "this container will keep running" signal.
full_start_re='startup complete: apps=[0-9]+'

# Poll until a decisive outcome. Unlike a break on the FIRST WebSocket-stage
# line, waiting for container exit (placeholder credentials always end in a
# non-zero exit) lets the log accumulate every App's failure, which assertion (f)
# needs. A container that fully started never exits, hence the full_start_re break.
logs=""
deadline=$(( SECONDS + WAIT_SECONDS ))
while (( SECONDS < deadline )); do
  logs="$(docker logs "${CONTAINER_NAME}" 2>&1 || true)"
  if grep -Eq "${config_fail_re}" <<<"${logs}"; then break; fi
  if grep -Eq "${full_start_re}"   <<<"${logs}"; then break; fi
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

# --- (d) assert: NOT a pre-WebSocket startup error ---------------------------
if grep -Eq "${config_fail_re}" <<<"${logs}"; then
  fail "process died before the first WebSocket opened -- the image did not run out of the box
with the multi-App config:
$(grep -E "${config_fail_re}" <<<"${logs}")"
fi

# --- assert: config was parsed/validated and the schema migration ran --------
if ! grep -Eq "${db_ready_re}" <<<"${logs}"; then
  fail "no migration report in the log: /app/config.json was not loaded past validation,
or the database was never migrated; logs above are inconclusive"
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

# --- (f) assert: EVERY App in the apps array was brought up ------------------
# Requirement 16.9 is about the whole array being honored, not just apps[0], so
# each App_ID must appear in the log. Accepted evidence, matched as a whole field
# (never as a substring -- a one-byte App_ID would otherwise match inside domains
# and other ids, requirement 15.26):
#   - "app=<id>"                    any App-tagged line: a Bot's WS lifecycle log,
#                                   the Manager's "additional startup failure",
#                                   or the "app ready:" startup summary
#   - "lark: app <id> startup failed"  Bot.startupErr, which is how the FIRST
#                                   failing App (in App_ID order) is reported --
#                                   it travels in the returned error, not a log
# The boundaries are [[:space:]] rather than a literal space so a line that ends
# in `app=<id>` (an App whose `name` is empty leaves nothing after the tag) still
# matches even when the log carries CRLF line endings.
for app_id in "${APP_IDS[@]}"; do
  app_evidence_re='(^|[[:space:]])app='"${app_id}"'([[:space:]]|$)|lark: app '"${app_id}"' startup failed'
  if ! grep -Eq "${app_evidence_re}" <<<"${logs}"; then
    fail "App_ID '${app_id}' from the config's apps[] never appeared in the startup log:
the container did not bring up every configured App (requirement 16.9)"
  fi
done

log "PASS: /app/config.json (multi-App format, ${#APP_IDS[@]} App(s)) parsed + validated; schema migrated;"
log "      mail.db created on the /data volume (DATA_DIR wiring OK); every App_ID reached the"
log "      WebSocket/credential stage on placeholder credentials (expected, non-config failure)."
exit 0
