param(
    [switch]$SkipWeb,
    [switch]$UseWSL,
    [switch]$SkipInstall,
    [string]$RemoteHost = $env:AGENT_BRIDGE_BUILD_HOST,
    [string]$RemoteDevEnv = $env:AGENT_BRIDGE_REMOTE_DEV_ENV
)

$ErrorActionPreference = "Stop"
$RepoRoot = Split-Path -Parent $PSScriptRoot
$PluginDest = Join-Path $env:USERPROFILE ".gemini\config\plugins\antigravity-agent-bridge"

if (-not $SkipWeb) {
    Write-Host "[1/3] Building single-file MCP App frontend..."
    Push-Location (Join-Path $RepoRoot "web")
    try {
        if (-not (Test-Path "node_modules")) {
            npm install --no-audit --no-fund
        }
        npm run build
    } finally {
        Pop-Location
    }
}

Write-Host "[2/3] Building pure-Go Windows binary (CGO_ENABLED=0)..."
$BuildDir = Join-Path $RepoRoot "build"
New-Item -ItemType Directory -Force -Path $BuildDir | Out-Null
$BinOut = Join-Path $BuildDir "agent-bridge.exe"

$built = $false

if (-not $UseWSL -and $RemoteHost) {
    ssh -o BatchMode=yes -o ConnectTimeout=5 $RemoteHost "hostname" 2>$null | Out-Null
    if ($LASTEXITCODE -eq 0) {
        Write-Host "Building on remote SSH host ($RemoteHost)..."
        $tarFile = Join-Path $BuildDir "src.tar.gz"
        Push-Location $RepoRoot
        try {
            tar -czf $tarFile --exclude=web/node_modules --exclude=build --exclude=rust-usage --exclude=.git .
        } finally {
            Pop-Location
        }
        $remoteDir = "/tmp/antigravity-agent-bridge-build"
        $prefix = if ($RemoteDevEnv) { "$RemoteDevEnv " } else { "" }
        ssh -o BatchMode=yes $RemoteHost "rm -rf $remoteDir && mkdir -p $remoteDir"
        if ($LASTEXITCODE -ne 0) { throw "ssh prepare failed" }
        scp -o BatchMode=yes $tarFile "${RemoteHost}:${remoteDir}/src.tar.gz"
        if ($LASTEXITCODE -ne 0) { throw "scp source archive failed" }
        ssh -o BatchMode=yes $RemoteHost "set -e; cd $remoteDir; tar -xzf src.tar.gz; ${prefix}go mod tidy; ${prefix}go test -race -p 4 ./...; ${prefix}env CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -p 4 -trimpath -ldflags '-s -w' -o agent-bridge.exe ./cmd/agent-bridge; sha256sum agent-bridge.exe"
        if ($LASTEXITCODE -ne 0) { throw "remote go build/test failed" }
        scp -o BatchMode=yes "${RemoteHost}:${remoteDir}/agent-bridge.exe" $BinOut
        if ($LASTEXITCODE -ne 0) { throw "scp agent-bridge.exe failed" }
        scp -o BatchMode=yes "${RemoteHost}:${remoteDir}/go.sum" (Join-Path $RepoRoot "go.sum")
        Remove-Item -Force $tarFile -ErrorAction SilentlyContinue
        $built = $true
    }
}

if (-not $built -and -not $UseWSL -and (Get-Command go -ErrorAction SilentlyContinue)) {
    Write-Host "Building with local Go toolchain..."
    Push-Location $RepoRoot
    try {
        go test ./...
        if ($LASTEXITCODE -ne 0) { throw "local go test failed" }
        $env:CGO_ENABLED = "0"
        $env:GOOS = "windows"
        $env:GOARCH = "amd64"
        go build -trimpath -ldflags "-s -w" -o $BinOut ./cmd/agent-bridge
        if ($LASTEXITCODE -ne 0) { throw "local go build failed" }
        $built = $true
    } finally {
        Pop-Location
    }
}

if (-not $built) {
    Write-Host "Building via WSL..."
    $wslPath = (wsl.exe -- wslpath -a $RepoRoot).Trim()
    wsl.exe -- bash -lc "set -e; cd '$wslPath'; go test -race ./...; CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags '-s -w' -o build/agent-bridge.exe ./cmd/agent-bridge; sha256sum build/agent-bridge.exe"
    if ($LASTEXITCODE -ne 0) { throw "WSL go build/test failed" }
}

if (-not $SkipInstall) {
    Write-Host "[3/3] Installing plugin to $PluginDest..."
    New-Item -ItemType Directory -Force -Path (Join-Path $PluginDest "bin") | Out-Null
    $lockPath = Join-Path $PluginDest ".update.lock"
    $lockStream = [System.IO.FileStream]::new($lockPath, [System.IO.FileMode]::OpenOrCreate, [System.IO.FileAccess]::ReadWrite, [System.IO.FileShare]::ReadWrite)
    $locked = $false
    try {
        $deadline = [DateTime]::UtcNow.AddSeconds(30)
        while (-not $locked) {
            try {
                $lockStream.Lock(0, 1)
                $locked = $true
            } catch {
                if ([DateTime]::UtcNow -ge $deadline) { throw "Timed out waiting for plugin .update.lock" }
                Start-Sleep -Milliseconds 40
            }
        }
        Copy-Item -Recurse -Force (Join-Path $RepoRoot "plugin\*") $PluginDest
        $destExe = Join-Path $PluginDest "bin\agent-bridge.exe"
        if (Test-Path $destExe) {
            $oldExe = "$destExe.old"
            if (Test-Path $oldExe) {
                $oldExe = "$destExe.old.$([DateTimeOffset]::UtcNow.ToUnixTimeMilliseconds())"
            }
            Move-Item -Force $destExe $oldExe
        }
        Copy-Item -Force $BinOut $destExe
        if (Test-Path $destExe) {
            Get-ChildItem -Path (Join-Path $PluginDest "bin") -File -ErrorAction SilentlyContinue |
                Where-Object { $_.Name -match '^agent-bridge\.exe\.old(\.\d+)?$' } |
                Remove-Item -Force -ErrorAction SilentlyContinue
        }
    } finally {
        if ($locked) { $lockStream.Unlock(0, 1) }
        $lockStream.Dispose()
    }
    Write-Host "Installed Antigravity Agent Bridge to $PluginDest"
}
