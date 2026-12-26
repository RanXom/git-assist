#Requires -Version 5.1
<#
.SYNOPSIS
  Copy-paste installer for git-assist on Windows.

.DESCRIPTION
  1. Ensures git and Go 1.27+ are available (installs them with winget when missing).
  2. Builds update-assistant.exe from this repository (CGO disabled).
  3. Installs it to %LOCALAPPDATA%\git-assist\bin\update-assistant.exe and adds
     that directory to your user PATH (no admin rights needed).
  4. Runs `update-assistant llm setup`, which downloads the pinned llama.cpp
     engine and the Qwen2.5-Coder-1.5B GGUF model into %LOCALAPPDATA%\git-assist
     ({bin,models}) and verifies their SHA-256 checksums.
  5. Adds the llama.cpp directory to your user PATH as well.

  After the script finishes, open a NEW terminal so the updated PATH is active,
  then run `update-assistant --help` from anywhere.

.PARAMETER SkipLLM
  Only build and install the binary (skip the ~1.1 GB engine/model download).

.PARAMETER NoPath
  Do not modify your user PATH (the binary is still installed).

.EXAMPLE
  powershell -ExecutionPolicy Bypass -File .\scripts\install.ps1
#>
[CmdletBinding()]
param(
    [switch]$SkipLLM,
    [switch]$NoPath
)

$ErrorActionPreference = "Stop"
Set-StrictMode -Version Latest

function Write-Step([string]$Message) { Write-Host "==> $Message" -ForegroundColor Cyan }
function Write-Info([string]$Message) { Write-Host "    $Message" -ForegroundColor DarkGray }

function Update-SessionPath {
    $machine = [Environment]::GetEnvironmentVariable("Path", "Machine")
    $user = [Environment]::GetEnvironmentVariable("Path", "User")
    $parts = @()
    if ($machine) { $parts += $machine }
    if ($user) { $parts += $user }
    $env:Path = ($parts -join ";")
}

function Add-UserPath([string]$Dir) {
    if (-not (Test-Path -LiteralPath $Dir)) { return }
    $wanted = $Dir.TrimEnd("\").ToLowerInvariant()
    $current = [Environment]::GetEnvironmentVariable("Path", "User")
    $entries = @()
    if ($current) { $entries = @($current.Split(";") | Where-Object { $_ -and $_.Trim() -ne "" }) }
    $already = $false
    foreach ($entry in $entries) {
        if ($entry.Trim().TrimEnd("\").ToLowerInvariant() -eq $wanted) { $already = $true; break }
    }
    if (-not $already) {
        $entries += $Dir
        [Environment]::SetEnvironmentVariable("Path", ($entries -join ";"), "User")
        Write-Step "Added to user PATH: $Dir"
    } else {
        Write-Info "Already on user PATH: $Dir"
    }
    $sessionEntries = @($env:Path.Split(";") | Where-Object { $_ -and $_.Trim() -ne "" })
    $onSessionPath = $false
    foreach ($entry in $sessionEntries) {
        if ($entry.Trim().TrimEnd("\").ToLowerInvariant() -eq $wanted) { $onSessionPath = $true; break }
    }
    if (-not $onSessionPath) { $env:Path = "$Dir;$env:Path" }
}

function Get-CommandPath([string]$Name) {
    $cmd = Get-Command $Name -ErrorAction SilentlyContinue
    if ($cmd) { return $cmd.Source }
    return $null
}

# --- 0. Locate the repository ------------------------------------------------
$RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot "..")).Path
if (-not (Test-Path -LiteralPath (Join-Path $RepoRoot "go.mod"))) {
    throw "go.mod was not found in $RepoRoot. Run this script from inside the git-assist repository (scripts\install.ps1)."
}
Write-Step "Repository: $RepoRoot"

# --- 1. git ------------------------------------------------------------------
if (-not (Get-CommandPath "git")) {
    Write-Step "git not found - installing Git for Windows with winget"
    if (-not (Get-CommandPath "winget")) {
        throw "git is missing and winget is not available. Install Git for Windows from https://git-scm.com/download/win, open a new terminal, then re-run this script."
    }
    & winget install --id Git.Git -e --source winget --accept-source-agreements --accept-package-agreements
    Update-SessionPath
    if (-not (Get-CommandPath "git")) {
        throw "git was installed but is not on PATH yet. Open a new terminal and re-run this script."
    }
}
Write-Info (& git --version)

# --- 2. Go -------------------------------------------------------------------
if (-not (Get-CommandPath "go")) {
    Write-Step "Go not found - installing Go with winget"
    if (-not (Get-CommandPath "winget")) {
        throw "Go is missing and winget is not available. Install Go 1.27+ from https://go.dev/dl/, open a new terminal, then re-run this script."
    }
    & winget install --id GoLang.Go -e --source winget --accept-source-agreements --accept-package-agreements
    Update-SessionPath
    if (-not (Get-CommandPath "go")) {
        throw "Go was installed but is not on PATH yet. Open a new terminal and re-run this script."
    }
}
Write-Info (& go version)

# --- 3. Build ----------------------------------------------------------------
Write-Step "Building update-assistant.exe (CGO disabled, caches inside the repo)"
$env:CGO_ENABLED = "0"
$env:GOCACHE = Join-Path $RepoRoot ".cache\go-build"
$env:GOPATH = Join-Path $RepoRoot ".cache\go"
New-Item -ItemType Directory -Force -Path $env:GOCACHE, $env:GOPATH, (Join-Path $RepoRoot "bin") | Out-Null
Push-Location $RepoRoot
try {
    & go build -o (Join-Path $RepoRoot "bin\update-assistant.exe") ./cmd/update-assistant
    if ($LASTEXITCODE -ne 0) { throw "go build failed with exit code $LASTEXITCODE" }
} finally {
    Pop-Location
}

# --- 4. Install binary + PATH ------------------------------------------------
$DataDir = Join-Path $env:LOCALAPPDATA "git-assist"
$InstallDir = Join-Path $DataDir "bin"
New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
$Exe = Join-Path $InstallDir "update-assistant.exe"
Copy-Item -LiteralPath (Join-Path $RepoRoot "bin\update-assistant.exe") -Destination $Exe -Force
Write-Step "Installed $Exe"
if (-not $NoPath) { Add-UserPath $InstallDir }

# --- 5. Local engine + model -------------------------------------------------
$LlamaExe = $null
$ModelFile = Join-Path $DataDir "models\qwen2.5-coder-1.5b-instruct-q4_k_m.gguf"
if (-not $SkipLLM) {
    Write-Step "Downloading pinned llama.cpp engine + Qwen2.5-Coder-1.5B model (~1.1 GB, SHA-256 verified)"
    Write-Info "data dir: $DataDir"
    $env:APP_DATA_DIR = $DataDir
    & $Exe llm setup
    if ($LASTEXITCODE -ne 0) { throw "update-assistant llm setup failed with exit code $LASTEXITCODE" }
    $found = Get-ChildItem -Path (Join-Path $DataDir "bin") -Recurse -Filter "llama-server.exe" -ErrorAction SilentlyContinue | Select-Object -First 1
    if ($found) {
        $LlamaExe = $found.FullName
        if (-not $NoPath) { Add-UserPath $found.DirectoryName }
    }
}

# --- 6. Summary --------------------------------------------------------------
Write-Host ""
Write-Host "git-assist is installed." -ForegroundColor Green
Write-Host "  binary     : $Exe"
if ($LlamaExe) { Write-Host "  llama.cpp  : $LlamaExe" }
if (Test-Path -LiteralPath $ModelFile) { Write-Host "  model      : $ModelFile" }
Write-Host "  data dir   : $DataDir"
Write-Host ""
Write-Host "Open a NEW terminal (so PATH refreshes), then try from any repository:" -ForegroundColor Yellow
Write-Host "  update-assistant --help"
Write-Host "  update-assistant autopilot status --repo ."
Write-Host "  update-assistant prepare --repo . --check `"go test ./...`""
Write-Host "  update-assistant serve --watch-repo . --push"
