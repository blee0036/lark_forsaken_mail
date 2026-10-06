<#
.SYNOPSIS
    Docker smoke test for lark_forsaken_mail
    (base spec task 18.11 / requirement 14.2; multi-app-support spec task 20.5 /
    requirements 16.8, 16.9).

.DESCRIPTION
    PowerShell mirror of scripts/docker-smoke-test.sh for Windows dev machines.
    Requires PowerShell 7.2 or later (pwsh); .NOTES says why Windows
    PowerShell 5.1 cannot run it to a verdict.

    Builds the image and runs it as README.md「4. 启动容器」 documents (that
    command is written for bash; this mirror passes the same port mapping and
    the same two volume mounts, spelling $(pwd) as ${PWD}, and the image is
    built locally and run from a temp dir) -- the container config path
    /app/config.json and the image's default CMD are used verbatim and are NOT
    overridden (requirements 16.8, 16.9) -- then asserts the process starts "out
    of the box":

      1. READS + parses + validates /app/config.json (the shipped
         config-simple.json, which is in the MULTI-APP format: a top-level `apps`
         array) -- i.e. it does NOT die at the config-load / "file not found" /
         "invalid JSON" / validation stage; and
      2. progresses PAST config + DB init + migration INTO the credential /
         network validation stage -- i.e. it reaches Bot_Manager.StartAll, where
         every configured App opens its own WebSocket, and then fails (bad
         placeholder credentials) or times out (no reachable network). That
         failure -- as opposed to a config error, and with the SQLite DB created
         under the mounted /data volume -- is the PASS condition; and
      3. did so PER APP: every App_ID in the config's `apps` array shows up in
         the startup log, which is what proves the whole array was consumed
         rather than just the first entry.

    The placeholder credentials are intentional; real Lark connectivity is NOT
    required. A config/DB/io error is the only FAILURE.

.EXAMPLE
    pwsh -File scripts/docker-smoke-test.ps1

    Run from the repository root with the Docker daemon running. This is the
    command README.md「4. 启动容器」→「容器 smoke test」 documents, along with
    what a pass looks like and the exit code; the bash equivalent is
    bash scripts/docker-smoke-test.sh.

.NOTES
    Why PowerShell 7.2 or later: Windows PowerShell 5.1 wraps each line a
    native command writes to a redirected stderr in an error record, and the
    $ErrorActionPreference = 'Stop' set below makes that a terminating error:
    the run aborts at the first redirected docker call that writes to stderr
    (at the latest when it reads the container logs, which the service writes
    to stderr), before any verdict. PowerShell 7.2+ no longer applies
    $ErrorActionPreference to native stderr.

    Overridable via environment variables:
      SMOKE_IMAGE_TAG      image tag to build/run   (default: lark-forsaken-mail:smoke-test)
      SMOKE_CONTAINER_NAME container name           (default: lark-forsaken-mail-smoke)
      SMOKE_HOST_PORT      host port mapped to 25   (default: 25, per README)
      SMOKE_WAIT_SECONDS   max seconds to observe   (default: 60)
      SMOKE_POLL_INTERVAL  seconds between polls    (default: 2)
      SMOKE_SKIP_BUILD     set to 1 to reuse image  (default: unset)

    Exit code: 0 on PASS, non-zero on FAIL / inconclusive.
#>

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

$ImageTag      = if ($env:SMOKE_IMAGE_TAG)      { $env:SMOKE_IMAGE_TAG }      else { 'lark-forsaken-mail:smoke-test' }
$ContainerName = if ($env:SMOKE_CONTAINER_NAME) { $env:SMOKE_CONTAINER_NAME } else { 'lark-forsaken-mail-smoke' }
$HostPort      = if ($env:SMOKE_HOST_PORT)      { $env:SMOKE_HOST_PORT }      else { '25' }
$WaitSeconds   = if ($env:SMOKE_WAIT_SECONDS)   { [int]$env:SMOKE_WAIT_SECONDS }   else { 60 }
$PollInterval  = if ($env:SMOKE_POLL_INTERVAL)  { [int]$env:SMOKE_POLL_INTERVAL }  else { 2 }

$ScriptDir = Split-Path -Parent $MyInvocation.MyCommand.Path
$RepoRoot  = (Resolve-Path (Join-Path $ScriptDir '..')).Path

function Write-Smoke([string]$msg) { Write-Host "[smoke] $msg" }
function Fail-Smoke([string]$msg) {
    Write-Host "[smoke][FAIL] $msg" -ForegroundColor Red
    exit 1
}

# --- preflight: docker binary + reachable daemon -----------------------------
if (-not (Get-Command docker -ErrorAction SilentlyContinue)) {
    Fail-Smoke 'docker not found on PATH; install Docker to run this smoke test'
}
& docker info *> $null
if ($LASTEXITCODE -ne 0) {
    Fail-Smoke 'docker daemon not reachable; start Docker and retry'
}

# --- temp workspace: config.json (copy of shipped sample) + data\ ------------
$TmpDir = Join-Path ([System.IO.Path]::GetTempPath()) ("lark-smoke-" + [System.Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $TmpDir -Force | Out-Null

$cleanup = {
    & docker rm -f $ContainerName *> $null
    if (Test-Path $TmpDir) { Remove-Item -Recurse -Force $TmpDir -ErrorAction SilentlyContinue }
}

try {
    $ConfigPath = Join-Path $TmpDir 'config.json'
    Copy-Item (Join-Path $RepoRoot 'config-simple.json') $ConfigPath -Force
    New-Item -ItemType Directory -Path (Join-Path $TmpDir 'data') -Force | Out-Null

    # --- the App_IDs the container is expected to bring up -------------------
    # Read from the very file that gets mounted, so this never drifts from
    # config-simple.json.
    $AppIds = @()
    try {
        $cfgJson = Get-Content -Raw $ConfigPath | ConvertFrom-Json
        if ($cfgJson.PSObject.Properties.Name -contains 'apps' -and $null -ne $cfgJson.apps) {
            $AppIds = @($cfgJson.apps | ForEach-Object { $_.id } | Where-Object { $_ })
        }
    } catch {
        Fail-Smoke "config-simple.json is not valid JSON: $($_.Exception.Message)"
    }
    if ($AppIds.Count -eq 0) {
        Fail-Smoke @'
config-simple.json declares no apps[] entries; this smoke test expects the
multi-App format (a top-level `apps` array with an `id` per App, requirement 16.9)
'@
    }
    Write-Smoke "config declares $($AppIds.Count) App(s): $($AppIds -join ' ')"

    # --- (a) build the image from the repo root ------------------------------
    if ($env:SMOKE_SKIP_BUILD -eq '1') {
        Write-Smoke "SMOKE_SKIP_BUILD=1: reusing existing image $ImageTag"
    } else {
        Write-Smoke "building image $ImageTag from $RepoRoot ..."
        & docker build -t $ImageTag $RepoRoot
        if ($LASTEXITCODE -ne 0) { Fail-Smoke "docker build failed" }
    }

    # Remove any stale container so --name does not clash.
    & docker rm -f $ContainerName *> $null

    # --- (b) run detached, following the README「4. 启动容器」 command (written for bash; $(pwd) is ${PWD} here)
    # No --entrypoint and no command override: the image's own CMD and the
    # /app/config.json path are part of what is under test (requirements 16.8, 16.9).
    Write-Smoke "starting container $ContainerName (host port $HostPort -> 25) ..."
    Push-Location $TmpDir
    try {
        $runErr = & docker run -d --name $ContainerName `
            -p "${HostPort}:25" `
            -v "${PWD}/config.json:/app/config.json:ro" `
            -v "${PWD}/data:/data" `
            $ImageTag 2>&1
        if ($LASTEXITCODE -ne 0) {
            Fail-Smoke "docker run failed (host port $HostPort may be privileged/in use; set SMOKE_HOST_PORT to override):`n$runErr"
        }
    } finally {
        Pop-Location
    }

    # --- (c) observe ---------------------------------------------------------
    # FAIL markers: a startup error BEFORE the first WebSocket opens, i.e. the
    # image did NOT run out of the box. These are main.run()'s wrap strings for
    # steps (1)-(9): config, DB open, migration, orphan scan, broadcast recovery,
    # io init, Bot_Manager construction, App_Registry registration.
    $configFailRe = 'fatal: (load config|open database|migrate database|scan orphan app_ids|recover interrupted broadcasts|initialize io|build lark manager|register app runtime):'

    # Positive proof that config load + DB open + migration all succeeded: step (3)
    # logs exactly one migration line -- the Migrator's "migration committed ...
    # rows_<table>=N ... duration_ms=N" (M19) or main's "migration skipped ...".
    $dbReadyRe = 'migration (committed schema_version_from=[0-9]+ schema_version_to=[0-9]+( (rows|dropped)_[a-z_]+=[0-9]+)+|skipped schema_version_from=[0-9]+ schema_version_to=[0-9]+) duration_ms=[0-9]+'

    # PASS-through markers: reached the per-App WebSocket / credential / network stage.
    #   - "fatal: start lark manager:"                 main's wrap when StartAll returns an error
    #   - "websocket not ready before startup timeout"  the per-App startup-timeout cause
    #   - "fatal websocket error"                       the Manager's fan-in log
    #   - "websocket start returned:" / "websocket error (non-fatal" / reconnecting /
    #     disconnected                                  a Bot's own WS lifecycle logs
    #   - "startup complete: apps="                     full startup (only with real creds+network;
    #                                                   still means the apps array was read)
    $wsStageRe = 'fatal: start lark manager:|websocket not ready before startup timeout|fatal websocket error|websocket start returned:|websocket error \(non-fatal|websocket (reconnecting|disconnected)|startup complete: apps='

    # The full-startup marker doubles as a "this container will keep running" signal.
    $fullStartRe = 'startup complete: apps=[0-9]+'

    # Poll until a decisive outcome. Unlike a break on the FIRST WebSocket-stage
    # line, waiting for container exit (placeholder credentials always end in a
    # non-zero exit) lets the log accumulate every App's failure, which assertion
    # (f) needs. A container that fully started never exits, hence $fullStartRe.
    $logs = ''
    $sw = [System.Diagnostics.Stopwatch]::StartNew()
    while ($sw.Elapsed.TotalSeconds -lt $WaitSeconds) {
        $logs = (& docker logs $ContainerName 2>&1 | Out-String)
        if ($logs -cmatch $configFailRe) { break }
        if ($logs -cmatch $fullStartRe)  { break }
        $status = (& docker inspect -f '{{.State.Status}}' $ContainerName 2>$null | Out-String).Trim()
        if ($status -ne 'running') { break }
        Start-Sleep -Seconds $PollInterval
    }

    # Final snapshot for assertions + diagnostics.
    $logs  = (& docker logs $ContainerName 2>&1 | Out-String)
    $state = (& docker inspect -f '{{.State.Status}} exit={{.State.ExitCode}}' $ContainerName 2>$null | Out-String).Trim()

    Write-Smoke "container state: $state"
    Write-Smoke '----- container logs -----'
    Write-Host $logs
    Write-Smoke '--------------------------'

    # --- (d) assert: NOT a pre-WebSocket startup error -----------------------
    if ($logs -cmatch $configFailRe) {
        Fail-Smoke "process died before the first WebSocket opened -- the image did not run out of the box with the multi-App config:`n$($Matches[0])"
    }

    # --- assert: config was parsed/validated and the schema migration ran ----
    if ($logs -cnotmatch $dbReadyRe) {
        Fail-Smoke "no migration report in the log: /app/config.json was not loaded past validation, or the database was never migrated; logs above are inconclusive"
    }

    # --- assert: reached the WebSocket / credential / network stage ----------
    if ($logs -cnotmatch $wsStageRe) {
        Fail-Smoke "process did not reach the WebSocket/credential stage within ${WaitSeconds}s; logs above are inconclusive"
    }

    # --- (e) assert: DB file created under the mounted /data volume ----------
    $dbPath = Join-Path (Join-Path $TmpDir 'data') 'mail.db'
    if (-not (Test-Path $dbPath)) {
        $listing = (Get-ChildItem -Force (Join-Path $TmpDir 'data') -ErrorAction SilentlyContinue | Out-String)
        Fail-Smoke "expected $dbPath to be created (DATA_DIR=/data volume wiring); it was not.`nDirectory contents:`n$listing"
    }

    # --- (f) assert: EVERY App in the apps array was brought up --------------
    # Requirement 16.9 is about the whole array being honored, not just apps[0],
    # so each App_ID must appear in the log. Accepted evidence, matched as a whole
    # field (never as a substring -- a one-byte App_ID would otherwise match
    # inside domains and other ids, requirement 15.26):
    #   - "app=<id>"                    any App-tagged line: a Bot's WS lifecycle log,
    #                                   the Manager's "additional startup failure",
    #                                   or the "app ready:" startup summary
    #   - "lark: app <id> startup failed"  Bot.startupErr, which is how the FIRST
    #                                   failing App (in App_ID order) is reported --
    #                                   it travels in the returned error, not a log
    # The boundaries are \s rather than a literal space so a line that ends in
    # `app=<id>` (an App whose `name` is empty leaves nothing after the tag) still
    # matches: docker logs arrive here through Out-String, whose CRLF endings put
    # a \r where .NET's multiline `$` would not match.
    foreach ($appId in $AppIds) {
        $idRe = [regex]::Escape($appId)
        $appEvidenceRe = "(?m)(^|\s)app=$idRe(\s|`$)|lark: app $idRe startup failed"
        if ($logs -cnotmatch $appEvidenceRe) {
            Fail-Smoke "App_ID '$appId' from the config's apps[] never appeared in the startup log: the container did not bring up every configured App (requirement 16.9)"
        }
    }

    Write-Smoke "PASS: /app/config.json (multi-App format, $($AppIds.Count) App(s)) parsed + validated; schema migrated;"
    Write-Smoke '      mail.db created on the /data volume (DATA_DIR wiring OK); every App_ID reached the'
    Write-Smoke '      WebSocket/credential stage on placeholder credentials (expected, non-config failure).'
    exit 0
}
finally {
    & $cleanup
}
