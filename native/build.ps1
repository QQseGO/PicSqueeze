# Rebuilds the small oneVPL C shim embedded in PicSqueeze.
# Requires Python with the ziglang package (`pip install ziglang`).
$ErrorActionPreference = 'Stop'
Set-Location $PSScriptRoot
python -m ziglang cc -target x86_64-windows-gnu -O2 -s -shared `
  -I (Join-Path $PSScriptRoot '..\third_party\onevpl\include') `
  (Join-Path $PSScriptRoot 'psvpl.c') `
  -o (Join-Path $PSScriptRoot '..\internal\codec\psvpl.dll') -lkernel32
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
Write-Host 'Built internal/codec/psvpl.dll'
