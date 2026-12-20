<#
.SYNOPSIS
  Builds mexporter release archives and checksums for GitHub Releases.

.DESCRIPTION
  Cross-compiles the CLI for Windows, Linux and macOS (amd64/arm64) with CGO
  disabled. Each archive contains the binary, README.md, LICENSE, CHANGELOG.md,
  CONTRIBUTING.md, a ready-to-use mexporter.json, scripts/ and empty session/
  and mail-export/ directories. SHA256SUMS.txt is written next to the archives.

.EXAMPLE
  .\scripts\package-release.ps1
  .\scripts\package-release.ps1 -Version v2.0.0
#>
param(
    [string]$Version = ''
)

$ErrorActionPreference = 'Stop'

$root = Split-Path -Parent $PSScriptRoot
if ($Version -eq '') {
    $Version = git -C $root describe --tags --always --dirty
    if (-not $Version) { $Version = 'dev' }
}

$goDir    = Join-Path $root 'go'
$dist     = Join-Path $root 'dist'
$example  = Join-Path $root 'mexporter.example.json'
$stageRoot = Join-Path ([IO.Path]::GetTempPath()) ("mexporter-stage-" + [guid]::NewGuid().ToString('N'))

$required = @('README.md', 'LICENSE', 'CHANGELOG.md', 'CONTRIBUTING.md', 'mexporter.example.json',
    'scripts/migrate_to_imap.py', 'scripts/check_commit_msg.py', 'scripts/README.md')
foreach ($rel in $required) {
    if (-not (Test-Path -LiteralPath (Join-Path $root $rel))) {
        throw "Missing required release file: $rel"
    }
}

Remove-Item $dist -Recurse -Force -ErrorAction SilentlyContinue
New-Item -ItemType Directory -Force -Path $dist | Out-Null
New-Item -ItemType Directory -Force -Path $stageRoot | Out-Null

function New-Stage([string]$name) {
    $stage = Join-Path $stageRoot $name
    New-Item -ItemType Directory -Force -Path $stage | Out-Null
    foreach ($file in @('README.md', 'LICENSE', 'CHANGELOG.md', 'CONTRIBUTING.md')) {
        Copy-Item (Join-Path $root $file) (Join-Path $stage $file)
    }
    Copy-Item $example (Join-Path $stage 'mexporter.json')
    $scriptsDir = Join-Path $stage 'scripts'
    New-Item -ItemType Directory -Force -Path $scriptsDir | Out-Null
    foreach ($file in @('migrate_to_imap.py', 'check_commit_msg.py', 'README.md')) {
        Copy-Item (Join-Path $root "scripts/$file") (Join-Path $scriptsDir $file)
    }
    foreach ($dir in @('session', 'mail-export')) {
        $path = Join-Path $stage $dir
        New-Item -ItemType Directory -Force -Path $path | Out-Null
        Set-Content -Path (Join-Path $path '.gitkeep') -Value ''
    }
    return $stage
}

function Build-Go([string]$goos, [string]$goarch, [string]$out) {
    $env:GOOS = $goos
    $env:GOARCH = $goarch
    $env:CGO_ENABLED = '0'
    Push-Location $goDir
    try {
        go build -trimpath -ldflags "-s -w -X=main.Version=$Version" -o $out ./cmd/mexporter
        if ($LASTEXITCODE -ne 0) { throw "go build failed for $goos/$goarch (exit $LASTEXITCODE)" }
    }
    finally {
        Pop-Location
        Remove-Item Env:GOOS, Env:GOARCH, Env:CGO_ENABLED -ErrorAction SilentlyContinue
    }
}

function New-Zip([string]$stage, [string]$out) {
    Compress-Archive -Path (Join-Path $stage '*') -DestinationPath $out -Force
}

function New-TarGz([string]$stage, [string]$out) {
    tar -czf $out -C $stage .
    if ($LASTEXITCODE -ne 0) { throw "tar failed for $out (exit $LASTEXITCODE)" }
}

$targets = @(
    @{ Name = 'windows-x64';  GOOS = 'windows'; GOARCH = 'amd64'; Binary = 'mexporter.exe'; Pack = 'zip' },
    @{ Name = 'linux-x64';    GOOS = 'linux';   GOARCH = 'amd64'; Binary = 'mexporter';     Pack = 'tar' },
    @{ Name = 'linux-arm64';  GOOS = 'linux';   GOARCH = 'arm64'; Binary = 'mexporter';     Pack = 'tar' },
    @{ Name = 'macos-x64';    GOOS = 'darwin';  GOARCH = 'amd64'; Binary = 'mexporter';     Pack = 'tar' },
    @{ Name = 'macos-arm64';  GOOS = 'darwin';  GOARCH = 'arm64'; Binary = 'mexporter';     Pack = 'tar' }
)

$archives = @()
try {
    foreach ($target in $targets) {
        $stage = New-Stage $target.Name
        Build-Go $target.GOOS $target.GOARCH (Join-Path $stage $target.Binary)
        if ($target.Pack -eq 'zip') {
            $archive = Join-Path $dist "mexporter-$Version-$($target.Name).zip"
            New-Zip $stage $archive
        }
        else {
            $archive = Join-Path $dist "mexporter-$Version-$($target.Name).tar.gz"
            New-TarGz $stage $archive
        }
        $archives += $archive
    }

    $lines = foreach ($archive in $archives) {
        $hash = (Get-FileHash -Algorithm SHA256 -LiteralPath $archive).Hash.ToLowerInvariant()
        "$hash  $(Split-Path -Leaf $archive)"
    }
    $checksumPath = Join-Path $dist 'SHA256SUMS.txt'
    [IO.File]::WriteAllText($checksumPath, (($lines -join "`n") + "`n"), [Text.UTF8Encoding]::new($false))
}
finally {
    Remove-Item $stageRoot -Recurse -Force -ErrorAction SilentlyContinue
}

Write-Host "Built release archives (version $Version):"
foreach ($archive in $archives) { Write-Host "  $archive" }
Write-Host "  $checksumPath"
