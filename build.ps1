<#
.SYNOPSIS
    Cross-compiles Tasch for every supported platform.

.DESCRIPTION
    The Windows counterpart to build.sh. It exists because the release artifacts a Windows node
    runs have previously only ever been built on Linux, so a Windows-only regression in a
    build-tagged file reached users before anyone could produce a binary to test the fix with.

    It uses the same flags as build.sh and the Makefile (CGO_ENABLED=0, -trimpath, -s -w and the
    same -X ldflags), so an artifact built here matches one built on Linux.

.PARAMETER Only
    Restricts the build to one target, e.g. -Only windows/amd64.

.PARAMETER SkipTests
    Skips the test run that normally precedes the build.

.EXAMPLE
    .\build.ps1
    .\build.ps1 -Only windows/amd64
    .\build.ps1 -SkipTests
#>
[CmdletBinding()]
param(
    [string]$Only,
    [switch]$SkipTests
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$Module = 'github.com/deziss/tasch'
$OutputDir = Join-Path 'dist' 'bin'

# The same six targets as build.sh and the CI matrix. Windows on arm64 is included because
# Windows 11 ARM devices are increasingly used as workstations that take jobs.
$Platforms = @(
    'linux/amd64',
    'linux/arm64',
    'windows/amd64',
    'windows/arm64',
    'darwin/amd64',
    'darwin/arm64'
)

if (-not (Get-Command go -ErrorAction SilentlyContinue)) {
    throw 'go is not on PATH. Install Go, or run this from a developer prompt that has it.'
}

Push-Location $PSScriptRoot
try {
    $version = (Get-Content 'VERSION' -Raw).Trim()
    $commit = (& git rev-parse --short HEAD 2>$null)
    if (-not $commit) { $commit = 'unknown' }
    $buildDate = (Get-Date).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')

    $targets = if ($Only) { @($Only) } else { $Platforms }

    # Reject a typo before building anything: `-Only windows/amd32` would otherwise produce an
    # empty dist and still exit 0, and the operator would only notice when the install failed.
    foreach ($t in $targets) {
        if ($Platforms -notcontains $t) {
            throw "Unknown target '$t'. Known targets: $($Platforms -join ', ')"
        }
    }

    Write-Host "Tasch $version ($commit) built $buildDate"
    Write-Host "Targets: $($targets -join ', ')"
    Write-Host ''

    if (-not $SkipTests) {
        Write-Host '==> Test' -ForegroundColor Cyan
        go test ./...
        # A native command does not throw on a non-zero exit, so the status has to be checked by
        # hand; without this a failed test run prints its error and the script reports success.
        if ($LASTEXITCODE -ne 0) { throw "go test failed with exit code $LASTEXITCODE" }
    }

    if (-not (Test-Path $OutputDir)) {
        New-Item -ItemType Directory -Path $OutputDir -Force | Out-Null
    }

    $ldflags = "-s -w -X '$Module/internal/version.Version=$version' " +
        "-X '$Module/internal/version.Commit=$commit' " +
        "-X '$Module/internal/version.BuildDate=$buildDate'"

    $built = @()

    foreach ($platform in $targets) {
        $goos, $goarch = $platform -split '/'

        $name = "tasch-$goos-$goarch"
        if ($goos -eq 'windows') { $name += '.exe' }
        $outPath = Join-Path $OutputDir $name

        Write-Host "  building $goos/$goarch -> $outPath"

        # Set the environment for this process only and restore it afterwards, so a partial
        # GOOS left behind cannot silently poison the next command in the same shell.
        $prevOS = $env:GOOS
        $prevArch = $env:GOARCH
        $prevCgo = $env:CGO_ENABLED
        try {
            $env:GOOS = $goos
            $env:GOARCH = $goarch
            $env:CGO_ENABLED = '0'

            go build -trimpath -ldflags $ldflags -o $outPath ./cmd/tasch
            if ($LASTEXITCODE -ne 0) { throw "go build for $platform failed with exit code $LASTEXITCODE" }
        }
        finally {
            $env:GOOS = $prevOS
            $env:GOARCH = $prevArch
            $env:CGO_ENABLED = $prevCgo
        }

        $built += $outPath
    }

    Write-Host ''
    Write-Host '==> Checksums' -ForegroundColor Cyan

    # sha256sum is not on a stock Windows box, so the digests are computed natively. Windows line
    # endings would make `sha256sum -c` reject the file on Linux, hence the explicit "`n".
    $sums = foreach ($f in $built) {
        $hash = (Get-FileHash -Algorithm SHA256 -Path $f).Hash.ToLowerInvariant()
        "$hash  $(Split-Path -Leaf $f)"
    }

    $sumPath = Join-Path $OutputDir 'SHA256SUMS'
    [IO.File]::WriteAllText((Join-Path (Get-Location) $sumPath), ($sums -join "`n") + "`n")

    Write-Host "Wrote $sumPath"
    Write-Host ''
    Write-Host 'Build complete:' -ForegroundColor Green
    foreach ($f in $built) {
        $size = [math]::Round((Get-Item $f).Length / 1MB, 1)
        Write-Host ("  {0,-32} {1,7} MB" -f (Split-Path -Leaf $f), $size)
    }
}
finally {
    Pop-Location
}
