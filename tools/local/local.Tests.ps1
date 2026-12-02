$ErrorActionPreference = 'Stop'
$root = Join-Path ([IO.Path]::GetTempPath()) ('rea-start-test-' + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $root | Out-Null
Copy-Item -LiteralPath (Join-Path $PSScriptRoot 'Start-Local.ps1') -Destination $root
$current = Get-Process -Id $PID
@{ processId=$PID; startedTicks=$current.StartTime.ToUniversalTime().Ticks.ToString() } | ConvertTo-Json | Set-Content (Join-Path $root 'wsl-keepalive.json')
$global:ReaLocalTestCalls = [Collections.Generic.List[string]]::new()
function global:wsl.exe { $global:ReaLocalTestCalls.Add(($args -join ' ')); $global:LASTEXITCODE=0 }
function global:Invoke-WebRequest { param($Uri, [switch]$NoProxy, $TimeoutSec) [pscustomobject]@{StatusCode=200} }
try {
    foreach ($key in @('', 'local-start-test')) {
        $global:ReaLocalTestCalls.Clear()
        [IO.File]::WriteAllText((Join-Path $root 'local.env'), "DEEPSEEK_API_KEY=$key" + [Environment]::NewLine + 'REA_SITE_URL=http://127.0.0.1:3001')
        & (Join-Path $root 'Start-Local.ps1') | Out-Null
        $stop = @($global:ReaLocalTestCalls | Where-Object { $_.EndsWith('stop worker') })
        $start = @($global:ReaLocalTestCalls | Where-Object { $_.Contains(' up -d') })
        if ($start.Count -ne 1) { throw 'Expected one compose start command' }
        if ($key -eq '' -and ($stop.Count -ne 1 -or -not $start[0].EndsWith('up -d api web edge'))) { throw 'An empty key must stop the existing worker before starting the web services' }
        if ($key -ne '' -and ($stop.Count -ne 0 -or -not $start[0].EndsWith('up -d'))) { throw 'A configured key must start all services' }
    }
    function global:Invoke-WebRequest { throw 'Simulated network failure' }
    function global:Start-Sleep {}
    $refused = $false
    try { & (Join-Path $root 'Start-Local.ps1') | Out-Null }
    catch { if ($_.Exception.Message -notlike '*unreachable*') { throw }; $refused = $true }
    if (-not $refused) { throw 'An unreachable service was reported as ready' }
    Write-Output 'Local startup checks passed: configured key, cleared key and unreachable services.'
} finally {
    Remove-Item -LiteralPath Function:\wsl.exe
    Remove-Item -LiteralPath Function:\Invoke-WebRequest
    Remove-Item -LiteralPath Function:\Start-Sleep
    Remove-Variable -Name ReaLocalTestCalls -Scope Global
    $resolved = (Resolve-Path -LiteralPath $root).Path
    if (-not $resolved.StartsWith([IO.Path]::GetTempPath(), [StringComparison]::OrdinalIgnoreCase)) { throw 'Test cleanup path is outside the temporary directory' }
    Remove-Item -LiteralPath $resolved -Recurse -Force
}
