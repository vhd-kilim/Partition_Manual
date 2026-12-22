# Builds the installer into installer\Output.
param([string]$Version, [string]$Dist)
$ErrorActionPreference = 'Stop'
$iscc = "${env:ProgramFiles(x86)}\Inno Setup 6\ISCC.exe"
if (-not (Test-Path $iscc)) {
  choco install innosetup -y --no-progress | Out-Host
  if (-not (Test-Path $iscc)) { throw 'Inno Setup not found' }
}
& $iscc /Qp "/DAppVersion=$Version" "/DDist=$((Resolve-Path $Dist).Path)" "$PSScriptRoot\partition-manual.iss"
if ($LASTEXITCODE) { throw "ISCC failed: $LASTEXITCODE" }
Get-ChildItem "$PSScriptRoot\Output"
