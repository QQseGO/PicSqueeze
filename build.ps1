param(
    [string]$OutDir = (Join-Path $PSScriptRoot '..\release')
)

$ErrorActionPreference = 'Stop'
Set-Location $PSScriptRoot
New-Item -ItemType Directory -Force -Path $OutDir | Out-Null

$meta = Join-Path $PSScriptRoot 'internal\codec\embedded_meta.go'
$packSources = @(
    (Join-Path $PSScriptRoot 'internal\codec\turbojpeg.dll'),
    (Join-Path $PSScriptRoot 'internal\codec\nvjpeg64_12.dll'),
    (Join-Path $PSScriptRoot 'internal\codec\cudart64_12.dll'),
    (Join-Path $PSScriptRoot 'internal\codec\psvpl.dll')
) + (Get-ChildItem (Join-Path $PSScriptRoot 'internal\codec\vplruntime') -File | ForEach-Object { $_.FullName })
$needsPack = -not (Test-Path $meta)
if (-not $needsPack) {
    $metaTime = (Get-Item $meta).LastWriteTimeUtc
    foreach ($src in $packSources) {
        if ((Get-Item $src).LastWriteTimeUtc -gt $metaTime) { $needsPack = $true; break }
    }
}
if ($needsPack) {
    python (Join-Path $PSScriptRoot 'internal\codec\pack_embedded.py')
    if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
}

$syso = Join-Path $PSScriptRoot 'rsrc_windows_amd64.syso'
$resources = Join-Path $PSScriptRoot 'winres\winres.json'
if (-not (Test-Path $syso)) {
    go run github.com/tc-hib/go-winres@latest make
    if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
}

$outExe = Join-Path $OutDir 'PicSqueeze.exe'
go build -trimpath -ldflags '-H=windowsgui -s -w' -o $outExe .
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }

$hash = (Get-FileHash $outExe -Algorithm SHA256).Hash
Write-Host "Built $outExe"
Write-Host "SHA256 $hash"
