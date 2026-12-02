$ErrorActionPreference = 'Stop'
$settingsRoot = if (Test-Path (Join-Path $PSScriptRoot 'local.env')) { $PSScriptRoot } else { 'D:\Local project artifacts\rea-anything' }
$env:WSL_UTF8 = '1'
& wsl.exe -d REA-Docker -u root --exec docker compose --project-directory '/mnt/d/Github lib/rea-anything' --env-file '/mnt/d/Local project artifacts/rea-anything/local.env' -f '/mnt/d/Local project artifacts/rea-anything/compose.local.yaml' stop
if ($LASTEXITCODE -ne 0) { throw 'Application stop failed.' }
$keepalivePath = Join-Path $settingsRoot 'wsl-keepalive.json'
if (Test-Path $keepalivePath) {
    $saved = Get-Content $keepalivePath -Raw | ConvertFrom-Json
    $keepalive = Get-Process -Id $saved.processId -ErrorAction SilentlyContinue
    if ($keepalive -and $keepalive.StartTime.ToUniversalTime().Ticks.ToString() -eq $saved.startedTicks) { Stop-Process -Id $keepalive.Id }
    Remove-Item -LiteralPath $keepalivePath
}
