<#
.SYNOPSIS
    Docker smoke test for lark_forsaken_mail (spec task 18.11, requirement 14.2).

.DESCRIPTION
    PowerShell mirror of scripts/docker-smoke-test.sh for Windows dev machines.

    Builds the image and runs it exactly as the README "运行（Docker）" section
    documents (PowerShell variant using ${PWD}), then asserts the process starts
    "out of the box":

      1. READS + parses + validates /app/config.json (the shipped
         config-simple.json) -- i.e. it does NOT die at the config-load /
         "file not found" / "invalid JSON" / validation stage; and
      2. progresses PAST config + DB init INTO the credential / network
         validation stage -- i.e. it reaches bot.Start's WebSocket connect and
         then fails (bad placeholder credentials) or times out (no reachable
         network). That failure -- as opposed to a config error, and with the
         SQLite DB created under the mounted /data volume -- is the PASS
         condition.

    The placeholder credentials are intentional; real Lark connectivity is NOT
    required. A config/DB/io error is the only FAILURE.

.NOTES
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
    Copy-Item (Join-Path $RepoRoot 'config-simple.json') (Join-Path $TmpDir 'config.json') -Force
    New-Item -ItemType Directory -Path (Join-Path $TmpDir 'data') -Force | Out-Null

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

    # --- (b) run detached, following the README PowerShell command -----------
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

    # --- (c) observe: poll logs, stop on a decisive marker or on exit --------
    $configFailRe = 'fatal: (load config|open database|recover interrupted broadcasts|initialize io):'
    $wsStageRe    = 'fatal: start lark bot|websocket not ready before startup timeout|lark: websocket|(?m)^started:'

    $logs = ''
    $sw = [System.Diagnostics.Stopwatch]::StartNew()
    while ($sw.Elapsed.TotalSeconds -lt $WaitSeconds) {
        $logs = (& docker logs $ContainerName 2>&1 | Out-String)
        if ($logs -match $configFailRe) { break }
        if ($logs -match $wsStageRe)    { break }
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

    # --- (d) assert: NOT a config / DB / io stage error ----------------------
    if ($logs -match $configFailRe) {
        Fail-Smoke "process died at the config/DB/io stage -- the image did not run out of the box:`n$($Matches[0])"
    }

    # --- assert: reached the WebSocket / credential / network stage ----------
    if ($logs -notmatch $wsStageRe) {
        Fail-Smoke "process did not reach the WebSocket/credential stage within ${WaitSeconds}s; logs above are inconclusive"
    }

    # --- (e) assert: DB file created under the mounted /data volume ----------
    $dbPath = Join-Path (Join-Path $TmpDir 'data') 'mail.db'
    if (-not (Test-Path $dbPath)) {
        $listing = (Get-ChildItem -Force (Join-Path $TmpDir 'data') -ErrorAction SilentlyContinue | Out-String)
        Fail-Smoke "expected $dbPath to be created (DATA_DIR=/data volume wiring); it was not.`nDirectory contents:`n$listing"
    }

    Write-Smoke 'PASS: /app/config.json parsed + validated; mail.db created on the /data volume (DATA_DIR wiring OK);'
    Write-Smoke '      reached the WebSocket/credential stage on placeholder credentials (expected, non-config failure).'
    exit 0
}
finally {
    & $cleanup
}
